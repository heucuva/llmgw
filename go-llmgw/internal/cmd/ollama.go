package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/go-llmgw/internal/gateway"
)

func ollamaHost(settings gateway.Runtime) string {
	return fmt.Sprintf("127.0.0.1:%d", settings.WithDefaults().OllamaPort)
}

func ollamaModels(config gateway.Config) []string {
	config = config.WithPools()
	active := make(map[string]bool)
	for _, group := range config.Pools {
		if group.Disabled {
			continue
		}

		for _, member := range group.Members {
			if !member.Disabled {
				active[member.Model] = true
			}
		}
	}

	var models []string
	baseURL := "http://" + ollamaHost(config.Runtime) + "/v1"
	for _, worker := range config.Models {
		if active[worker.Name] && !worker.Remote && !worker.Disabled && strings.TrimRight(worker.BaseURL, "/") == baseURL && !slices.Contains(models, worker.Model) {
			models = append(models, worker.Model)
		}
	}

	return models
}

func ollamaCommand(ctx context.Context, settings gateway.Runtime, args ...string) *exec.Cmd {
	binary := "ollama"
	if dir := os.Getenv("LOCALAPPDATA"); runtime.GOOS == "windows" && dir != "" {
		portable := filepath.Join(dir, "llmgw", "ollama", "ollama.exe")
		if _, err := os.Stat(portable); err == nil {
			binary = portable
		}
	}

	if settings.OllamaBinary != "" {
		binary = settings.OllamaBinary
	}

	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "OLLAMA_HOST="+ollamaHost(settings), "OLLAMA_NO_CLOUD=1", "OLLAMA_NOPRUNE=1")
	return cmd
}

func (application *app) startOllama(ctx context.Context, config gateway.Config) (func(), error) {
	if len(ollamaModels(config)) == 0 {
		return func() {}, nil
	}

	settings := config.Runtime.WithDefaults()
	startup, finish := context.WithTimeoutCause(ctx, time.Duration(settings.OllamaStartup), errors.New("timed out starting local Ollama"))
	defer finish()

	client := &http.Client{
		Timeout: time.Duration(settings.OllamaTimeout),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	probe, err := http.NewRequestWithContext(startup, http.MethodGet, "http://"+ollamaHost(settings)+"/api/version", nil)
	if err != nil {
		return nil, err
	}

	ready := func() bool {
		response, err := client.Do(probe.Clone(startup))
		if err != nil {
			return false
		}

		response.Body.Close()
		return response.StatusCode == http.StatusOK
	}
	if ready() {
		return func() {}, nil
	}

	if err := context.Cause(startup); err != nil {
		return nil, err
	}

	if application.reuseOllamaOnly {
		return nil, errors.New("start Ollama separately before running /setup --pull in an in-memory session")
	}

	child, cancel := context.WithCancel(ctx)
	server := ollamaCommand(child, settings, "serve")
	if err := server.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start local Ollama (install it or change the configured URLs): %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	stop := func() {
		cancel()
		<-done
	}
	ticker := time.NewTicker(time.Duration(settings.OllamaInterval))
	defer ticker.Stop()

	for {
		select {
		case <-startup.Done():
			stop()
			return nil, context.Cause(startup)

		case err := <-done:
			cancel()
			return nil, fmt.Errorf("Ollama exited during startup: %v", err)

		case <-ticker.C:
			if ready() {
				return stop, nil
			}
		}
	}
}

func (application *app) pullModels(ctx context.Context, config gateway.Config, out io.Writer) error {
	stop, err := application.startOllama(ctx, config)
	if err != nil {
		return err
	}

	defer stop()
	for _, model := range ollamaModels(config) {
		fmt.Fprintln(out, "Pulling", model)
		cmd := ollamaCommand(ctx, config.Runtime, "pull", "--", model)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("pull %s: %w",
				model,
				err)
		}
	}

	return nil
}
