package telemetry

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCollectors(t *testing.T) {
	if e, err := Start(nil); e != nil || err != nil {
		t.Fatal("disabled exporter started")
	}
	received := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !json.Valid(body) || strings.ContainsAny(string(body), "@?") || strings.Contains(string(body), "user") ||
			r.URL.Path == "/v1/metrics" && !strings.Contains(string(body), "llmgw_tokens_total") ||
			r.URL.Path == "/v1/traces" && !strings.Contains(string(body), "traceId") {
			t.Error("invalid telemetry payload")
		}
		received <- r.URL.Path
	}))
	defer server.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	exporter, err := Start(&Policy{OTLP: server.URL, Prometheus: addr, TracePercent: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	exporter.Observe(time.Now(), 17)
	for _, want := range []string{"/v1/metrics", "/v1/traces"} {
		select {
		case path := <-received:
			if path != want {
				t.Error(path)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no telemetry")
		}
	}
	reply, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(reply.Body)
	if err != nil || !strings.Contains(string(body), "llmgw_tokens_total 17\n") {
		t.Fatal("unexpected counter")
	}
}

func TestCollectorBackpressure(t *testing.T) {
	block := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer server.Close()
	defer close(block)
	e, err := Start(&Policy{OTLP: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	start := time.Now()
	for range 1000 {
		e.Observe(start, 1)
	}
	if time.Since(start) > time.Second || e.dropped.Load() == 0 {
		t.Fatal("collector blocked inference")
	}
}
