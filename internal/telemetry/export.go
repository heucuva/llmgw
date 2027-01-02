// Package telemetry exports only aggregate counters and anonymous timing spans.
package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type sample struct {
	start, end time.Time
	number     uint64
}

type Exporter struct {
	cancel                           context.CancelFunc
	server                           *http.Server
	group                            sync.WaitGroup
	queue                            chan sample
	calls, tokens, failures, dropped atomic.Uint64
}

func Start(policy *Policy) (*Exporter, error) {
	if policy == nil || *policy == (Policy{}) {
		return nil, nil
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Exporter{cancel: cancel}
	if policy.Prometheus != "" {
		ln, err := net.Listen("tcp", policy.Prometheus)
		if err != nil {
			cancel()
			return nil, err
		}
		e.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/metrics" || r.Method != "GET" || r.Host != policy.Prometheus || r.Header.Get("Origin") != "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			w.Header().Set("Cache-Control", "no-store")
			for name, value := range e.counters() {
				fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", name, name, value)
			}
		})}
		e.group.Go(func() {
			if err := e.server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				e.failures.Add(1)
			}
		})
	}
	if policy.OTLP != "" {
		e.queue = make(chan sample, 64)
		e.group.Go(func() { e.export(ctx, *policy) })
	}
	return e, nil
}

func (e *Exporter) Close() error {
	if e == nil {
		return nil
	}
	e.cancel()
	var err error
	if e.server != nil {
		err = e.server.Close()
	}
	e.group.Wait()
	return err
}

func (e *Exporter) counters() map[string]uint64 {
	return map[string]uint64{"llmgw_attempts_total": e.calls.Load(), "llmgw_tokens_total": e.tokens.Load(),
		"llmgw_export_errors_total": e.failures.Load(), "llmgw_export_dropped_total": e.dropped.Load()}
}

func (e *Exporter) Observe(start time.Time, tokens int64) {
	if e == nil {
		return
	}
	n := e.calls.Add(1)
	e.tokens.Add(uint64(max(0, tokens)))
	if e.queue != nil {
		select {
		case e.queue <- sample{start, time.Now(), n}:
		default:
			e.dropped.Add(1)
		}
	}
}

func randomID(size int) string {
	id := make([]byte, size)
	rand.Read(id)
	return hex.EncodeToString(id)
}

func (e *Exporter) export(ctx context.Context, p Policy) {
	transport := &http.Transport{MaxIdleConns: 1, IdleConnTimeout: 15 * time.Second}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(kind string, payload any) {
		body, err := json.Marshal(payload)
		if err != nil {
			e.failures.Add(1)
			return
		}
		req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(p.OTLP, "/")+"/v1/"+kind, bytes.NewReader(body))
		if err != nil {
			e.failures.Add(1)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		reply, err := client.Do(req)
		if err != nil {
			e.failures.Add(1)
			return
		}
		reply.Body.Close()
		if reply.StatusCode < 200 || reply.StatusCode >= 300 {
			e.failures.Add(1)
		}
	}
	type object = map[string]any
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-e.queue:
			end := strconv.FormatInt(event.end.UnixNano(), 10)
			var metrics []object
			for name, n := range e.counters() {
				point := object{"timeUnixNano": end, "asInt": strconv.FormatUint(n, 10)}
				metrics = append(metrics, object{"name": name, "sum": object{"aggregationTemporality": 2, "isMonotonic": true, "dataPoints": []object{point}}})
			}
			send("metrics", object{"resourceMetrics": []object{{"scopeMetrics": []object{{"metrics": metrics}}}}})
			if int(event.number%100) < p.TracePercent {
				span := object{"traceId": randomID(16), "spanId": randomID(8), "name": "llmgw.attempt", "kind": 1, "startTimeUnixNano": strconv.FormatInt(event.start.UnixNano(), 10), "endTimeUnixNano": end}
				send("traces", object{"resourceSpans": []object{{"scopeSpans": []object{{"spans": []object{span}}}}}})
			}
		}
	}
}
