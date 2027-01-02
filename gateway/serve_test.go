package gateway

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	engine "github.com/heucuva/llmgw/internal/gateway"
)

func TestEmbeddedService(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		t.Errorf("unexpected model request: %s %s", req.Method, req.URL.Path)
		out.WriteHeader(http.StatusBadRequest)
	}))
	defer provider.Close()

	config := engine.DefaultConfig()
	for i := range config.Models {
		config.Models[i].BaseURL = provider.URL + "/v1"
	}

	config.Listen = listener.Addr().String()
	listener.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- Serve(ctx, path, nil, func() { close(ready) }) }()
	select {
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("not ready")
	case <-ready:
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+config.Listen+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(path); err != nil || string(before) != string(after) {
		t.Fatal("profile modified")
	}
}
