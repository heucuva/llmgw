package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/codec"
)

var errEmbeddingReply = errors.New("invalid or oversized embedding response")

type embeddingRequest struct {
	Model      string          `json:"model"`
	Input      json.RawMessage `json:"input"`
	Encoding   string          `json:"encoding_format"`
	Dimensions *int            `json:"dimensions,omitempty"`
	count      int
}

func embeddingTokens(data json.RawMessage) bool {
	var tokens []uint32
	return !bytes.Contains(data, []byte("null")) && json.Unmarshal(data, &tokens) == nil && len(tokens) > 0
}

func (request *embeddingRequest) validate(space EmbeddingSpace) error {
	if request.Dimensions != nil && *request.Dimensions != space.Dimensions {
		return errors.New("dimensions must match the selected embedding space")
	}

	if request.Encoding != "float" && request.Encoding != "base64" {
		return errors.New("encoding_format must be float or base64")
	}

	invalid := errors.New("input must contain nonempty text or token sequences of one kind")
	if len(request.Input) == 0 {
		return invalid
	}

	request.count = 1
	if request.Input[0] == '"' && len(request.Input) > 2 {
		return nil
	}

	var items []json.RawMessage
	if request.Input[0] != '[' || json.Unmarshal(request.Input, &items) != nil || len(items) == 0 {
		return invalid
	}

	kind := items[0][0]
	if kind >= '0' && kind <= '9' {
		if !embeddingTokens(request.Input) {
			return invalid
		}

		return nil
	}

	if len(items) > space.MaxBatch {
		return errors.New("input exceeds the embedding space batch limit")
	}

	for _, item := range items {
		if item[0] != kind || !(kind == '"' && len(item) > 2 || kind == '[' && embeddingTokens(item)) {
			return invalid
		}
	}

	request.count = len(items)
	return nil
}

type embeddingItem struct {
	Object    string `json:"object"`
	Index     int    `json:"index"`
	Embedding any    `json:"embedding"`
}

type embeddingUsage struct {
	Prompt *int `json:"prompt_tokens"`
	Total  *int `json:"total_tokens"`
}

type embeddingReply struct {
	Object string          `json:"object"`
	Model  string          `json:"model"`
	Data   []embeddingItem `json:"data"`
	Usage  embeddingUsage  `json:"usage"`
}

func (request embeddingRequest) decode(data []byte, dimensions int) (*embeddingReply, error) {
	var native struct {
		Error json.RawMessage
		Data  []struct {
			Index     *int
			Embedding json.RawMessage
		}
		Usage embeddingUsage
	}
	if json.Unmarshal(data, &native) != nil || len(native.Error) != 0 || len(native.Data) != request.count ||
		native.Usage.Prompt == nil || native.Usage.Total == nil || *native.Usage.Prompt < 0 || *native.Usage.Total != *native.Usage.Prompt {
		return nil, errEmbeddingReply
	}

	reply := &embeddingReply{Object: "list", Model: request.Model, Data: make([]embeddingItem, request.count), Usage: native.Usage}
	for _, item := range native.Data {
		if item.Index == nil || *item.Index < 0 || *item.Index >= len(reply.Data) || reply.Data[*item.Index].Embedding != nil {
			return nil, errEmbeddingReply
		}

		var vector []float32
		if bytes.Contains(item.Embedding, []byte("null")) || json.Unmarshal(item.Embedding, &vector) != nil || len(vector) != dimensions {
			return nil, errEmbeddingReply
		}

		output := embeddingItem{Object: "embedding", Index: *item.Index, Embedding: vector}
		if request.Encoding == "base64" {
			encoded := make([]byte, 0, len(vector)*4)
			for _, value := range vector {
				encoded = binary.LittleEndian.AppendUint32(encoded, math.Float32bits(value))
			}

			output.Embedding = encoded
		}

		reply.Data[*item.Index] = output
	}

	return reply, nil
}

func (workers *pool) embed(ctx context.Context, worker Endpoint, request embeddingRequest, dimensions int) (*embeddingReply, error) {
	start := time.Now()
	var usage *tokenUsage
	attempt, err := workers.stats.reserveAttempt(ctx, worker, "")
	if err != nil {
		return nil, err
	}
	defer func() { workers.stats.finishAttempt(attempt, worker, start, usage) }()
	payload := embeddingRequest{Model: worker.Model, Input: request.Input, Encoding: "float", Dimensions: request.Dimensions}
	response, err := worker.post(ctx, EmbeddingsAPI, payload)
	if err != nil {
		return nil, worker.upstreamFailure(EmbeddingsAPI, nil, err)
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, worker.upstreamFailure(EmbeddingsAPI, response, errEmbeddingReply)
	}

	limit := int64(workers.runtime.ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errEmbeddingReply
	}

	reply, err := request.decode(data, dimensions)
	if err != nil {
		return nil, err
	}

	usage = &tokenUsage{InputTokens: *reply.Usage.Prompt}
	return reply, nil
}

func (gateway *router) serveEmbeddings(out *requestLog, req *http.Request, data []byte) {
	var input struct {
		embeddingRequest
		User string `json:"user"`
	}
	input.Encoding = "float"
	if codec.Decode(data, &input) != nil || input.Model == "" {
		writeError(out, http.StatusBadRequest, "expected an embedding model and input")
		return
	}

	workers := gateway.workers
	space, known := workers.embeddings[input.Model]
	if !known || !space.visible(out.username) {
		writeError(out, http.StatusNotFound, "unknown model")
		return
	}

	if err := input.validate(space.EmbeddingSpace); err != nil {
		writeError(out, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(workers.runtime.RequestTimeout))
	defer cancel()
	needs := requirements{username: out.username, quotaRetry: &quotaRetry{rejected: make(map[string]bool)}}
	for {
		out.stage = "routing"
		worker, release, err := workers.acquireEmbedding(ctx, space, needs)
		if err != nil {
			gateway.writeRouteError(out, http.StatusServiceUnavailable, err)
			return
		}

		out.stage = "upstream"
		if out.logger != nil {
			out.selected(EmbeddingsAPI, "", worker, needs, 0, nil)
		}

		reply, err := workers.embed(ctx, worker, input.embeddingRequest, space.Dimensions)
		if errors.Is(err, errInsufficientQuota) {
			workers.coolQuota(worker.Name)
			needs.quotaRetry.rejected[worker.Name] = true
			release()
			continue
		}

		release()
		if errors.Is(err, accounting.ErrBudget) || errors.Is(err, errLedgerUnavailable) {
			writeError(out, operationStatus(err), err.Error())
			return
		}
		if err != nil {
			writeError(out, http.StatusBadGateway, "embedding provider request failed")
			return
		}

		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(reply)
		return
	}
}
