package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestRecentFailures(t *testing.T) {
	handler := &Handler{router: &router{workers: newPool(DefaultConfig())}}
	stats := handler.router.workers.stats
	record := func(ctx context.Context, number uint64, status int) {
		stats.begin()
		activity := requestLog{
			ResponseWriter: httptest.NewRecorder(), start: time.Now(), stats: stats,
			stage: "input", id: number, api: ChatAPI, status: status,
		}
		activity.finish(ctx)
	}
	const last = recentFailureLimit + 3
	for i := range last {
		record(t.Context(), uint64(i+1), http.StatusBadRequest)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	record(canceled, last+1, http.StatusBadGateway)
	record(t.Context(), last+2, http.StatusOK)
	history := handler.AdminFailures()
	if len(history) != recentFailureLimit || history[0].Number != last || history[len(history)-1].Number != 4 {
		t.Fatal("failed requests were not bounded, newest first, and separate from cancellations")
	}

	history[0].Number = 0
	if handler.AdminFailures()[0].Number != last {
		t.Fatal("snapshot aliases retained history")
	}

	restarted := &Handler{router: &router{workers: newPool(DefaultConfig())}}
	if len(restarted.AdminFailures()) != 0 {
		t.Fatal("retained failures after restart")
	}
}

func TestUpstreamRequestFailure(t *testing.T) {
	worker := Endpoint{Name: "planner"}
	for _, test := range []struct {
		cause error
		want  string
	}{
		{fmt.Errorf("%w private", errMissingUpstreamKey), "missing_api_key"},
		{errUpstreamRedirect, "redirect_rejected"},
		{errWatchStream, "invalid_stream"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{&net.OpError{Op: "dial", Err: &net.DNSError{Name: "private.invalid"}}, "dns"},
		{&tls.CertificateVerificationError{Err: errors.New("private")}, "tls_certificate"},
		{&net.OpError{Op: "dial", Err: errors.New("private")}, "dial"},
		{&net.OpError{Op: "private", Err: errors.New("private")}, "network"},
		{&url.Error{Op: "Post", URL: "https://private.invalid", Err: io.EOF}, "connection_closed"},
		{&url.Error{Op: "Post", URL: "https://private.invalid", Err: errors.New("private")}, "http_client"},
		{errors.New("private detail"), "unknown"},
	} {
		err := worker.upstreamFailure(ResponsesAPI, nil, test.cause)
		var failure *routeFailure
		if !errors.As(err, &failure) || !errors.Is(err, test.cause) {
			t.Fatalf("lost original failure: %v", err)
		}

		if want := `model "planner" responses request failed cause=` + test.want; failure.reason != want {
			t.Errorf("got %q, want %q", failure.reason, want)
		}
	}
}

func TestRequestStreamUsage(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{`{"stream":true}`, `{"include_usage":true}`},
		{`{"stream":true,"stream_options":{"other":123}}`, `{"include_usage":true,"other":123}`},
		{`{"stream":true,"stream_options":{"include_usage":false}}`, `{"include_usage":false}`},
		{`{"stream":true,"stream_options":null}`, `null`},
		{`{"stream":false}`, ""},
		{`{}`, ""},
	} {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(test.input), &body); err != nil {
			t.Fatal(err)
		}

		requestStreamUsage(body)
		if got := string(body["stream_options"]); got != test.want {
			t.Errorf("%s: got %q, want %q",
				test.input,
				got,
				test.want)
		}
	}
}

func TestBillableTokens(t *testing.T) {
	for _, test := range []struct {
		data string
		want costTokens
	}{
		{`{"usage":{"prompt_tokens":100,"completion_tokens":14,"prompt_tokens_details":{"cached_tokens":75,"cache_write_tokens":10,"cache_write_tokens_12h":5}}}`, costTokens{input: 10, cached: 75, writes: 10, writes12h: 5, output: 14}},
		{`{"type":"response.completed","response":{"usage":{"input_tokens":120,"output_tokens":30,"input_tokens_details":{"cached_tokens":40},"output_tokens_details":{"reasoning_tokens":20}}}}`, costTokens{input: 80, cached: 40, output: 30}},
		{`{"usage":{"input_tokens":120,"output_tokens":30}}`, costTokens{input: 120, output: 30}},
		{`{"usage":{"prompt_tokens":10,"completion_tokens":2,"cached_tokens":4}}`, costTokens{input: 6, cached: 4, output: 2}},
		{`{"usage":{"prompt_tokens":10,"cached_tokens":4,"prompt_tokens_details":{"cached_tokens":3}}}`, costTokens{input: 7, cached: 3}},
		{`{"usage":{"prompt_tokens":10,"cached_tokens":4,"prompt_tokens_details":{"cache_write_tokens":1}}}`, costTokens{input: 5, cached: 4, writes: 1}},
		{`{"usage":{"prompt_tokens":10,"cached_tokens":11}}`, costTokens{}},
		{`{"usage":{"prompt_tokens":10,"cached_tokens":-1}}`, costTokens{}},
		{`{"usage":{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_cache_miss_tokens":6,"prompt_tokens_details":{"cached_tokens":4}}}`, costTokens{input: 6, cached: 4}},
		{`{"usage":{"prompt_tokens":10,"prompt_cache_hit_tokens":11}}`, costTokens{}},
		{`{"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":9,"cache_write_tokens":2}}}`, costTokens{}},
		{`{"usage":{"input_tokens":10,"output_tokens":-1}}`, costTokens{}},
		{`{}`, costTokens{}},
	} {
		var activity requestLog
		activity.observe([]byte(test.data), nil)
		if got, ok := activity.usage.billableTokens(); got != test.want || ok != (test.want != (costTokens{})) {
			t.Errorf("%s: got %+v, usable=%t", test.data, got, ok)
		}
	}
}

func TestGenerationMetrics(t *testing.T) {
	var logs strings.Builder
	activity := requestLog{logger: log.New(&logs, "", 0)}
	usage := &tokenUsage{InputTokens: 100, OutputTokens: 32}
	selected := reservation{worker: Endpoint{Name: "coordinator"}}
	activity.generation(selected, http.StatusOK, 2*time.Second, usage, nil)
	if !strings.Contains(logs.String(), "elapsed=2s in=100 out=32 avg_out=16.0tok/s") {
		t.Fatalf("wrong per-generation rate: %s", logs.String())
	}

	selected.compacting = true
	activity.generation(selected, http.StatusOK, time.Second, usage, nil)
	if !strings.Contains(logs.String(), "generation role=compactor") {
		t.Fatal("missing specialist summary role")
	}

	if strings.Contains(modelRates(usage, nil, 0), "tok/s") {
		t.Fatal("zero elapsed time produced an invented throughput")
	}
}

func TestActivityMetrics(t *testing.T) {
	for _, test := range []struct {
		name      string
		streaming bool
		data      string
		want      []string
	}{
		{
			name:      "chat",
			streaming: true,
			data: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\r\n\r\n" +
				`data: {"choices":[{"delta":{"reasoning":"private"}}]}` + "\n\n" +
				`data: {"usage":{"prompt_tokens":35,"completion_tokens":18},"timings":{"prompt_per_second":200.25,"predicted_per_second":41.8}}` + "\n\ndata: [DONE]\n\n",
			want: []string{"first_output=", "in=35 out=18 avg_out=", "prefill=200.2tok/s decode=41.8tok/s"},
		},
		{
			name:      "groq final usage",
			streaming: true,
			data: `data: {"choices":[{"delta":{"content":"private"}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":null,"x_groq":{"id":"private","usage":{"prompt_tokens":17,"completion_tokens":4}}}` + "\n\ndata: [DONE]\n\n",
			want: []string{"first_output=", "in=17 out=4 avg_out="},
		},
		{
			name:      "groq interrupted after output",
			streaming: true,
			data: `data: {"choices":[{"delta":{"content":"private"}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"x_groq":{"error":"private"}}` + "\n\ndata: [DONE]\n\n",
			want: []string{"failed", "stage=stream_error"},
		},
		{
			name:      "standard usage before groq metadata",
			streaming: true,
			data: `data: {"usage":{"prompt_tokens":9,"completion_tokens":2}}` + "\n\n" +
				`data: {"x_groq":{"usage":{"prompt_tokens":17,"completion_tokens":4}}}` + "\n\ndata: [DONE]\n\n",
			want: []string{"in=9 out=2 avg_out="},
		},
		{
			name:      "responses",
			streaming: true,
			data: `data: {"type":"response.output_text.delta","delta":"private"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":22,"output_tokens":8}}}` + "\n\n",
			want: []string{"first_output=", "in=22 out=8 avg_out="},
		},
		{
			name:      "truncated chat",
			streaming: true,
			data:      `data: {"choices":[{"delta":{"content":"private"}}]}` + "\n\n",
			want:      []string{"failed", "stage=interrupted"},
		},
		{
			name:      "truncated responses",
			streaming: true,
			data:      `data: {"type":"response.created"}` + "\n\n",
			want:      []string{"failed", "stage=interrupted"},
		},
		{
			name:      "failed response after output",
			streaming: true,
			data: `data: {"type":"response.output_text.delta","delta":"private"}` + "\n\n" +
				`data: {"type":"response.failed","response":{"error":{"message":"private"}}}` + "\n\n",
			want: []string{"failed", "stage=stream_error"},
		},
		{
			name: "non-streaming",
			data: `{"content":"private","usage":{"prompt_tokens":77,"completion_tokens":11}}`,
			want: []string{"first_byte=", "in=77 out=11 avg_out="},
		},
		{
			name: "no usage",
			data: `{"content":"private"}`,
			want: []string{"first_byte=", "bytes="},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs strings.Builder
			out := httptest.NewRecorder()
			activity := requestLog{ResponseWriter: out, logger: log.New(&logs, "", 0), start: time.Now().Add(-time.Second)}
			activity.WriteHeader(http.StatusOK)
			if err := activity.relay(&activity, iotest.OneByteReader(strings.NewReader(test.data)), test.streaming); err != nil {
				t.Fatal(err)
			}

			activity.finish(t.Context())
			if out.Body.String() != test.data || strings.Contains(logs.String(), "private") {
				t.Fatal("response changed or contents leaked into logs")
			}

			for _, want := range test.want {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("missing %q from %s",
						want,
						logs.String())
				}
			}

			if !strings.Contains(test.data, "usage") && strings.Contains(logs.String(), "tok/s") {
				t.Error("unexpected throughput estimate without usage")
			}
		})
	}
}

func TestOversizedMetrics(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		data := "data: " + strings.Repeat("x", maxMetricSize+4096) + "\n\ndata: [DONE]\n\n"
		out := httptest.NewRecorder()
		activity := requestLog{ResponseWriter: out, logger: log.Default(), start: time.Now()}
		activity.WriteHeader(http.StatusOK)
		if err := activity.relay(&activity, strings.NewReader(data), streaming); err != nil || out.Body.String() != data {
			t.Fatalf("streaming=%t: lost response bytes: %v",
				streaming,
				err)
		}
	}
}
