package npu

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	loopback       = "127.0.0.1"
	startupLimit   = 10 * time.Minute
	probePeriod    = 200 * time.Millisecond
	maxProbeBytes  = 1 << 20
	chatPath       = "/v1/chat/completions"
	completionPath = "/v1/completions"
)

func newLocalClient(config Config) *http.Client {
	return &http.Client{
		Transport:     &http.Transport{IdleConnTimeout: time.Duration(config.IdleTimeout)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var localClient = newLocalClient(Config{}.WithDefaults())

type metadata struct {
	Context int   `json:"n_ctx"`
	Params  int64 `json:"n_params"`
	Type    any   `json:"ftype"`
}

type worker struct {
	config Config
	client *http.Client
	url    string
	key    string
	meta   metadata
	done   chan struct{}
	stop   func()
}

func (launch launcher) start(lifetime, startup context.Context, diagnostics io.Writer) (*worker, error) {
	listener, err := net.Listen("tcp4", loopback+":0")
	if err != nil {
		return nil, err
	}

	address := listener.Addr().String()
	listener.Close()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	var trace string
	if launch.backend == XDNA1 {
		dir, err := os.MkdirTemp("", "llmgw-xdna1-*")
		if err != nil {
			return nil, err
		}

		trace = filepath.Join(dir, "dispatch.log")
	}

	child := &worker{url: "http://" + address, key: rand.Text(), done: make(chan struct{})}
	child.config = launch.config.WithDefaults()
	child.client = newLocalClient(child.config)
	args := append(slices.Clip(launch.args), "--host", loopback, "--port", port, "--alias", launch.name, "--no-ui")
	if launch.backend == XDNA2 {
		args = append(args, "--api-key", child.key)
	}

	ctx, cancel := context.WithCancel(lifetime)
	cmd := launch.command(ctx, args...)
	cmd.Env = append(cmd.Env, "LLAMA_API_KEY="+child.key)
	if trace != "" {
		cmd.Env = append(cmd.Env, "PHOENIX_XDNA_TRACE="+trace)
	}

	cleanup := func() {
		if trace != "" {
			os.RemoveAll(filepath.Dir(trace))
		}
	}

	pid, wait, err := startServer(ctx, cmd)
	if err != nil {
		cancel()
		cleanup()
		return nil, fmt.Errorf("start %s NPU server: %w", launch.backend, err)
	}

	go func() {
		wait()
		child.client.CloseIdleConnections()
		cleanup()
		close(child.done)
	}()
	child.stop = func() {
		cancel()
		<-child.done
	}

	if err := child.waitReady(startup, trace, pid); err != nil {
		child.stop()
		return nil, err
	}

	if trace != "" {
		fmt.Fprintln(diagnostics, "XDNA1: NPU dispatch verified.")
	}

	return child, nil
}

func (child *worker) request(ctx context.Context, path string, data []byte) (*http.Response, error) {
	select {
	case <-child.done:
		return nil, errors.New("NPU worker exited")
	default:
	}

	method := http.MethodGet
	if data != nil {
		method = http.MethodPost
	}

	req, err := http.NewRequestWithContext(ctx, method, child.url+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+child.key)
	client := child.client
	if client == nil {
		client = localClient
	}

	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		response.Body.Close()
		return nil, errors.New("NPU worker redirect rejected")
	}

	return response, nil
}

func (child *worker) probe(ctx context.Context, path string, data []byte, result any) error {
	response, err := child.request(ctx, path, data)
	if err != nil {
		return err
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("NPU %s returned HTTP %d", path, response.StatusCode)
	}

	return json.NewDecoder(io.LimitReader(response.Body, int64(child.config.WithDefaults().ProbeBytes))).Decode(result)
}

func (child *worker) waitReady(ctx context.Context, trace string, pid int) error {
	settings := child.config.WithDefaults()
	ticker := time.NewTicker(time.Duration(settings.ProbeInterval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("NPU startup: %w", ctx.Err())

		case <-child.done:
			return errors.New("NPU server exited during startup; check the selected backend, driver and GGUF")

		case <-ticker.C:
			if child.probe(ctx, "/health", nil, new(json.RawMessage)) != nil {
				continue
			}
		}

		break
	}

	if trace != "" {
		data, _ := json.Marshal(map[string]any{"prompt": settings.DispatchPrompt, "max_tokens": int(settings.DispatchTokens), "temperature": 0})
		if err := child.probe(ctx, completionPath, data, new(json.RawMessage)); err != nil {
			return err
		}

		log, err := os.ReadFile(trace)
		if err != nil || !bytes.Contains(log, fmt.Appendf(nil, "[Phoenix XDNA1] dispatch pid=%d ", pid)) {
			return errors.New("no completed XDNA1 dispatch during NPU startup")
		}
	}

	var models struct{ Data []struct{ Meta metadata } }
	if err := child.probe(ctx, "/v1/models", nil, &models); err != nil {
		return err
	}

	if len(models.Data) == 0 {
		return errors.New("NPU worker reported no loaded models")
	}

	child.meta = models.Data[0].Meta
	return nil
}
