package gateway

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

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

func TestGenerationMetrics(t *testing.T) {
	var logs strings.Builder
	activity := requestLog{logger: log.New(&logs, "", 0)}
	usage := &tokenUsage{InputTokens: 100, OutputTokens: 32}
	activity.generation(Endpoint{Name: "coordinator"}, http.StatusOK, 2*time.Second, usage, nil)
	if !strings.Contains(logs.String(), "elapsed=2s in=100 out=32 avg_out=16.0tok/s") {
		t.Fatalf("wrong per-generation rate: %s", logs.String())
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
