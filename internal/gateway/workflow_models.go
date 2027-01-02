package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

type WorkflowModel struct {
	Name    string `json:"name"`
	Model   string `json:"model"`
	Pool    string `json:"pool"`
	Remote  bool   `json:"remote"`
	KeyEnv  string `json:"-"`
	api     string
	group   *workerGroup
	pool    *pool
	offline *Config
}

func (model WorkflowModel) MissingCredential() bool {
	if model.KeyEnv == "" {
		return false
	}

	var policy *providerAccounts
	if model.pool != nil {
		policy = model.pool.accounts
	}

	return policy.environment(model.KeyEnv) == ""
}

func (config Config) WorkflowModels() []WorkflowModel {
	models := newPool(config).workflowModels()
	if config.Operations != nil {
		for i := range models {
			models[i].offline = &config
		}
	}
	return models
}

func (handler *Handler) WithWorkflow(run func(Config, []WorkflowModel) error) error {
	handler.mu.Lock()
	if handler.drained != nil {
		handler.mu.Unlock()
		return errors.New("gateway is draining for a profile reload")
	}

	handler.active++
	config, workers := handler.config, handler.router.workers
	handler.mu.Unlock()
	defer handler.finishRequest()
	return run(config, workers.workflowModels())
}

func (workers *pool) workflowModels() []WorkflowModel {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	var models []WorkflowModel
	for _, group := range workers.ordinary {
		for _, entry := range group.slots {
			worker := entry.worker
			if !worker.accountAllowed("") {
				continue
			}

			api := worker.planningAPI
			if !slices.Contains(worker.APIs, api) {
				if len(worker.APIs) == 0 {
					continue
				}

				api = worker.APIs[0]
			}

			models = append(models, WorkflowModel{
				Name: worker.Name, Model: worker.Model, Pool: group.Name, Remote: worker.Remote,
				KeyEnv: worker.KeyEnv, api: api, group: group, pool: workers,
			})
		}
	}

	return models
}

func (model WorkflowModel) Query(ctx context.Context, prompt string) (WorkflowReply, error) {
	var reply WorkflowReply
	workers := model.pool
	stats := workers.stats
	if c := model.offline; c != nil {
		ledger, err := c.Operations.Open(c.BillingCurrency())
		if err != nil {
			return reply, err
		}
		costs, err := newCostLedger(c.WithPools())
		if err != nil {
			return reply, err
		}
		stats = &statistics{operations: &operations{ledger: ledger, currency: c.BillingCurrency()}, costs: costs}
		stats.configure(workers.runtime)
	}
	if len(prompt) > int(workers.runtime.RequestBytes) {
		return reply, errors.New("workflow prompt exceeds runtime.request_bytes")
	}

	workers.accounts.refresh()
	facts := requestFacts{API: model.api}
	worker, release, err := workers.waitForSlot(ctx, facts, reservationMode{}, func(now time.Time) (*workerGroup, int, error) {
		index, err := model.group.selectWorker(model.api, requirements{}, now, "", map[string]bool{model.Name: true})
		return model.group, index, err
	})
	if err != nil {
		return reply, err
	}

	defer release()
	body := make(map[string]json.RawMessage)
	if model.api == ResponsesAPI {
		body["input"], _ = json.Marshal(prompt)
		body["store"] = json.RawMessage("false")
	} else {
		body["messages"], _ = json.Marshal([]map[string]string{{"role": "user", "content": prompt}})
	}

	if err := worker.prepare(model.api, body, ""); err != nil {
		return reply, err
	}

	if _, err := worker.limitTokens(ctx, model.api, body); err != nil {
		if errors.Is(err, errInsufficientQuota) {
			workers.coolQuota(worker.Name)
		}

		return reply, err
	}

	var result struct {
		Usage struct {
			Prompt          *int          `json:"prompt_tokens"`
			Completion      *int          `json:"completion_tokens"`
			CachedTokens    int64         `json:"cached_tokens"`
			PromptCacheHits int64         `json:"prompt_cache_hit_tokens"`
			Input           *int          `json:"input_tokens"`
			Output          *int          `json:"output_tokens"`
			PromptDetails   *inputDetails `json:"prompt_tokens_details"`
			InputDetails    *inputDetails `json:"input_tokens_details"`
		}
		Status  string
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct{ Content string }
		}
		Output []struct {
			Content []struct{ Type, Text string }
		}
	}
	start := time.Now()
	var usage *tokenUsage
	attempt, err := stats.reserveAttempt(ctx, worker, "")
	if err != nil {
		return reply, err
	}
	defer func() { stats.finishAttempt(attempt, worker, start, usage) }()
	response, err := worker.post(ctx, model.api, body)
	if err != nil {
		return reply, err
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		err := worker.upstreamFailure(model.api, response, fmt.Errorf("worker returned HTTP %d", response.StatusCode))
		if errors.Is(err, errInsufficientQuota) {
			workers.coolQuota(worker.Name)
		}

		return reply, err
	}

	limit := int64(workers.runtime.ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, &result) != nil {
		return reply, errors.New("invalid or oversized workflow response")
	}

	input, output := result.Usage.Prompt, result.Usage.Completion
	if model.api == ResponsesAPI {
		input, output = result.Usage.Input, result.Usage.Output
	}

	if input != nil && output != nil && *input >= 0 && *output >= 0 {
		reply.Input, reply.Output, reply.Usage = *input, *output, true
		usage = &tokenUsage{
			InputTokens:     *input,
			OutputTokens:    *output,
			CachedTokens:    result.Usage.CachedTokens,
			PromptCacheHits: result.Usage.PromptCacheHits,
			InputDetails:    cmp.Or(result.Usage.PromptDetails, result.Usage.InputDetails),
		}
	}

	if model.api == ResponsesAPI && result.Status == "completed" {
		var output strings.Builder
		for _, message := range result.Output {
			for _, part := range message.Content {
				if part.Type == "output_text" {
					output.WriteString(part.Text)
				}
			}
		}

		reply.Text = output.String()
	} else if model.api == ChatAPI && len(result.Choices) == 1 && cmp.Or(result.Choices[0].Finish, "stop") == "stop" {
		reply.Text = result.Choices[0].Message.Content
	}

	if strings.TrimSpace(reply.Text) == "" {
		return reply, errors.New("worker returned empty or incomplete text")
	}

	return reply, nil
}
