package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
)

type mediaProvider struct {
	pool     MediaPool
	endpoint string
	key      string
	limit    int64
}

type mediaAnswer struct {
	Text string `json:"text,omitempty"`
	Type string `json:"type,omitempty"`
	Data []byte `json:"data,omitempty"`
}

func (p MediaPool) client(endpoint string, limit int64) (mediaProvider, error) {
	key := os.Getenv(p.KeyEnv)
	if p.KeyEnv != "" && key == "" {
		return mediaProvider{}, errMediaDenied
	}
	return mediaProvider{pool: p, endpoint: endpoint, key: key, limit: limit}, nil
}

func mediaTransport() *http.Transport {
	return &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 64 << 10}
}

func (m mediaProvider) exchange(ctx context.Context, method, address, kind string, data []byte, authorized bool) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(data))
	if err != nil {
		return nil, "", errMediaProvider
	}
	if authorized && m.key != "" {
		req.Header.Set("Authorization", "Bearer "+m.key)
	}
	if kind != "" {
		req.Header.Set("Content-Type", kind)
	}
	transport := mediaTransport()
	var response *http.Response
	if net.ParseIP(req.URL.Hostname()).IsLoopback() {
		response, err = transport.RoundTrip(req)
	} else {
		transport.DialContext = (&net.Dialer{Control: researchGuard.Safe}).DialContext
		f := researchFetcher{transport: transport, lookup: net.DefaultResolver.LookupNetIP}
		response, err = f.publicRequest(ctx, req)
	}
	if err != nil {
		return nil, "", errMediaProvider
	}
	defer response.Body.Close()
	content, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || response.StatusCode < 200 || response.StatusCode >= 300 || response.Header.Get("Content-Encoding") != "" {
		return nil, "", errMediaProvider
	}

	limit := m.limit
	if content == "application/json" {
		limit = limit*2 + 65536
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, "", errMediaProvider
	}
	return body, content, nil
}

func (m mediaProvider) submit(ctx context.Context, in MediaRequest, file *storedMedia) (mediaAnswer, error) {
	p := m.pool
	voice := p.Voices[in.Persona]
	kind := "application/json"
	var data []byte
	switch p.Protocol {
	case "worker":
		payload := map[string]any{"operation": p.Operation, "model": p.Model, "prompt": in.Prompt}
		if file != nil {
			payload["type"], payload["data"] = file.Info.Type, file.Data
		}
		if voice.Voice != "" {
			payload["voice"], payload["instructions"] = voice.Voice, voice.Instructions
		}
		data = planJSON(payload)
	case "replicate":
		return m.predict(ctx, in.Prompt)
	case "openai":
		switch p.Operation {
		case "speech":
			payload := map[string]string{"model": p.Model, "input": in.Prompt, "voice": voice.Voice, "response_format": "pcm"}
			if voice.Instructions != "" {
				payload["instructions"] = voice.Instructions
			}

			data = planJSON(payload)
		case "vision":
			part := map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:" + file.Info.Type + ";base64," + base64.StdEncoding.EncodeToString(file.Data)}}
			data = planJSON(map[string]any{"model": p.Model, "messages": []any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "text", "text": in.Prompt}, part}}}})
		case "image":
			data = planJSON(map[string]any{"model": p.Model, "prompt": in.Prompt, "n": 1})
		case "edit", "transcribe":
			var form bytes.Buffer
			w := multipart.NewWriter(&form)
			field := "image"
			if p.Operation == "transcribe" {
				field = "file"
			}
			ext := map[string]string{mediaPNG: ".png", mediaJPEG: ".jpg", mediaWAV: ".wav", "audio/mpeg": ".mp3", "audio/ogg": ".ogg"}
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
				"name": field, "filename": "input" + ext[file.Info.Type],
			}))
			header.Set("Content-Type", file.Info.Type)
			part, err := w.CreatePart(header)
			if err != nil {
				return mediaAnswer{}, errMediaProvider
			}
			if _, err = part.Write(file.Data); err != nil || w.WriteField("model", p.Model) != nil || in.Prompt != "" && w.WriteField("prompt", in.Prompt) != nil || w.Close() != nil {
				return mediaAnswer{}, errMediaProvider
			}
			kind, data = w.FormDataContentType(), form.Bytes()
		default:
			return mediaAnswer{}, errMediaType
		}
	}
	defer clear(data)
	body, content, err := m.exchange(ctx, "POST", m.endpoint, kind, data, true)
	if err != nil {
		return mediaAnswer{}, err
	}
	if p.Protocol == "openai" && p.Operation == "speech" && (content == "audio/pcm" || content == "application/octet-stream") {
		return mediaAnswer{Type: mediaWAV, Data: MediaWAV(body)}, nil
	}
	defer clear(body)
	if content != "application/json" || !utf8.Valid(body) {
		return mediaAnswer{}, errMediaProvider
	}
	var answer mediaAnswer
	if p.Protocol == "worker" {
		if json.Unmarshal(body, &answer) != nil {
			return mediaAnswer{}, errMediaProvider
		}
		return answer, nil
	}
	var wire struct {
		Text string
		Data []struct {
			Image []byte `json:"b64_json"`
		}
		Choices []struct{ Message struct{ Content string } }
	}
	if json.Unmarshal(body, &wire) != nil {
		return mediaAnswer{}, errMediaProvider
	}
	switch {
	case p.Operation == "vision" && len(wire.Choices) == 1:
		answer.Text = wire.Choices[0].Message.Content
	case p.Operation == "transcribe":
		answer.Text = wire.Text
	case (p.Operation == "image" || p.Operation == "edit") && len(wire.Data) == 1:
		answer.Type, answer.Data = mediaPNG, wire.Data[0].Image
	default:
		return mediaAnswer{}, errMediaProvider
	}
	return answer, nil
}

func (m mediaProvider) predict(ctx context.Context, prompt string) (mediaAnswer, error) {
	type prediction struct {
		ID     string          `json:"id"`
		Status string          `json:"status"`
		Output json.RawMessage `json:"output"`
	}
	var job prediction
	data := planJSON(map[string]any{"version": m.pool.Model, "input": map[string]string{"prompt": prompt}})
	body, kind, err := m.exchange(ctx, "POST", m.endpoint, "application/json", data, true)
	if err != nil || kind != "application/json" || json.Unmarshal(body, &job) != nil || !apikey.ValidName(job.ID) {
		return mediaAnswer{}, errMediaProvider
	}
	id := job.ID
	path := strings.TrimSuffix(m.endpoint, "/") + "/" + id
	for job.Status == "starting" || job.Status == "processing" {
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
			body, kind, err = m.exchange(ctx, "GET", path, "", nil, true)
		}
		if ctx.Err() != nil {
			stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _, cancelErr := m.exchange(stop, "POST", path+"/cancel", "application/json", []byte("{}"), true)
			if cancelErr != nil {
				return mediaAnswer{}, errMediaProvider
			}
			return mediaAnswer{}, ctx.Err()
		}
		job = prediction{}
		if err != nil || kind != "application/json" || json.Unmarshal(body, &job) != nil || job.ID != id {
			return mediaAnswer{}, errMediaProvider
		}
	}
	if job.Status != "succeeded" {
		return mediaAnswer{}, errMediaProvider
	}
	var output string
	if json.Unmarshal(job.Output, &output) != nil {
		var list []string
		if json.Unmarshal(job.Output, &list) != nil || len(list) != 1 {
			return mediaAnswer{}, errMediaProvider
		}
		output = list[0]
	}
	// Never forward the predictions credential to a file server.
	base := oauthURL(m.endpoint, "")
	u, err := url.Parse(output)
	local := net.ParseIP(base.Hostname()).IsLoopback()
	if err != nil || u.User != nil || u.Fragment != "" || local && (u.Scheme != base.Scheme || u.Host != base.Host) ||
		!local && !(ResearchGrant{Hosts: m.pool.OutputHosts}).Allows(output) {
		return mediaAnswer{}, errMediaProvider
	}
	data, kind, err = m.exchange(ctx, "GET", output, "", nil, false)
	if kind == "application/octet-stream" {
		kind = http.DetectContentType(data)
	}
	if kind == "audio/x-wav" || kind == "audio/wave" {
		kind = mediaWAV
	}

	return mediaAnswer{Data: data, Type: kind}, err
}

func (p MediaPool) charge(name, prompt string, duration float64) *MediaCharge {
	c := &MediaCharge{Pool: name, Model: p.Model, Unit: p.Unit, Quantity: 1}
	switch p.Unit {
	case "second":
		c.Quantity = duration
	case "character":
		c.Quantity = float64(utf8.RuneCountInString(prompt))
	}
	if p.USD != nil {
		c.EstimatedUSD = new(*p.USD * c.Quantity)
	}
	return c
}
