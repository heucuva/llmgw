package npu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	probeLimit       = 10 * time.Second
	replacementLimit = 20 * time.Second
	recoveryInterval = time.Minute
	scoreCount       = 5
)

type Service struct {
	launch       launcher
	log          io.Writer
	gate         chan struct{}
	current      *worker
	meta         metadata
	start        func(context.Context) (*worker, error)
	cancel       context.CancelFunc
	done         chan struct{}
	recoverAfter time.Time
}

func (config Config) Start(ctx context.Context, model string, diagnostics io.Writer) (*Service, error) {
	launch, err := newLauncher(config, model, true)
	if err != nil {
		return nil, err
	}

	startup, finish := context.WithTimeout(ctx, time.Duration(launch.config.StartupTimeout))
	defer finish()
	if err := launch.checkDevice(startup); err != nil {
		return nil, err
	}

	lifetime, cancel := context.WithCancel(ctx)
	service := &Service{launch: launch, log: diagnostics, gate: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	service.start = func(ready context.Context) (*worker, error) {
		return launch.start(lifetime, ready, diagnostics)
	}
	child, err := service.start(startup)
	if err != nil {
		cancel()
		return nil, err
	}

	service.current, service.meta = child, child.meta
	go service.monitor(child)
	return service, nil
}

func (service *Service) monitor(child *worker) {
	defer close(service.done)
	for {
		<-child.done
		service.gate <- struct{}{}
		next := service.current
		<-service.gate
		if next == child {
			return
		}

		child = next
	}
}

func (service *Service) Name() string { return service.launch.name }

func (service *Service) Done() <-chan struct{} { return service.done }

func (service *Service) Close() {
	service.cancel()
	<-service.done
}

func (service *Service) Chat(ctx context.Context, data []byte) (*http.Response, error) {
	return service.post(ctx, chatPath, data)
}

func IsGrammarStackError(message string) bool {
	return strings.Contains(message, "Unexpected empty grammar stack after accepting piece:")
}

func (service *Service) RecoverStreamGrammar(ctx context.Context) {
	if service.launch.backend != XDNA1 || service.launch.config.DisableRecovery || ctx.Err() != nil {
		return
	}

	select {
	case <-ctx.Done():
		return

	case service.gate <- struct{}{}:
	}
	defer func() { <-service.gate }()
	if ctx.Err() == nil && !time.Now().Before(service.recoverAfter) {
		service.recoverWorker(ctx)
	}
}

func (service *Service) post(ctx context.Context, path string, data []byte) (*http.Response, error) {
	if service.launch.backend != XDNA1 || service.launch.config.DisableRecovery {
		return service.current.request(ctx, path, data)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case service.gate <- struct{}{}:
	}
	defer func() { <-service.gate }()
	response, err := service.current.request(ctx, path, data)
	if err != nil || response.StatusCode != http.StatusInternalServerError {
		return response, err
	}

	var request struct {
		Format *struct{ Type string } `json:"response_format"`
	}
	if json.Unmarshal(data, &request) != nil || request.Format == nil ||
		(request.Format.Type != "json_schema" && request.Format.Type != "json_object") || time.Now().Before(service.recoverAfter) {
		return response, nil
	}

	limit := int64(service.launch.config.WithDefaults().ProbeBytes)
	contents, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		response.Body.Close()
		return nil, err
	}

	if int64(len(contents)) > limit {
		response.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(contents), response.Body), response.Body}
		return response, nil
	}

	response.Body.Close()
	var failure struct{ Error struct{ Message string } }
	if json.Unmarshal(contents, &failure) != nil || !IsGrammarStackError(failure.Error.Message) || !service.recoverWorker(ctx) {
		response.Body = io.NopCloser(bytes.NewReader(contents))
		return response, nil
	}

	return service.current.request(ctx, path, data)
}

func (service *Service) recoverWorker(ctx context.Context) bool {
	if service.current.scores(ctx, service.Name()) != invalidScores || ctx.Err() != nil {
		return false
	}

	settings := service.launch.config.WithDefaults()
	service.recoverAfter = time.Now().Add(time.Duration(settings.RecoveryInterval))
	fmt.Fprintln(service.log, "XDNA1: non-finite scores confirmed; checking replacement")
	startup, cancel := context.WithTimeout(ctx, time.Duration(settings.ReplacementTimeout))
	defer cancel()
	next, err := service.start(startup)
	if err != nil {
		fmt.Fprintln(service.log, "XDNA1: replacement startup failed")
		return false
	}

	if next.scores(ctx, service.Name()) != validScores || ctx.Err() != nil {
		next.stop()
		fmt.Fprintln(service.log, "XDNA1: replacement score check failed")
		return false
	}

	previous := service.current
	service.current = next
	previous.stop()
	fmt.Fprintln(service.log, "XDNA1: worker recovered; retrying once")
	return true
}

type scoreState int

const (
	unknownScores scoreState = iota
	validScores
	invalidScores
)

func (child *worker) scores(ctx context.Context, name string) scoreState {
	settings := child.config.WithDefaults()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.ProbeTimeout))
	defer cancel()
	data, _ := json.Marshal(map[string]any{
		"model": name, "temperature": 0, "max_tokens": 1, "cache_prompt": false,
		"messages": []map[string]string{{"role": "user", "content": settings.ScorePrompt}},
		"logprobs": true, "top_logprobs": settings.ScoreCount, "post_sampling_probs": false,
	})
	var result struct {
		Choices []struct {
			Logprobs struct {
				Content []struct {
					Top []struct{ Logprob json.RawMessage } `json:"top_logprobs"`
				}
			}
		}
	}
	if child.probe(ctx, chatPath, data, &result) != nil || len(result.Choices) != 1 || len(result.Choices[0].Logprobs.Content) != 1 {
		return unknownScores
	}

	scores := result.Choices[0].Logprobs.Content[0].Top
	if len(scores) != settings.ScoreCount {
		return unknownScores
	}

	var invalid int
	for _, score := range scores {
		if string(score.Logprob) == "null" {
			invalid++
		} else if json.Unmarshal(score.Logprob, new(float64)) != nil {
			return unknownScores
		}
	}

	switch invalid {
	case 0:
		return validScores
	case settings.ScoreCount:
		return invalidScores
	default:
		return unknownScores
	}
}
