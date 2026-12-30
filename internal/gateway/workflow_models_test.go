package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorkflowModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Error(err)
		}

		switch req.URL.Path {
		case "/v1/responses":
			if request["input"] != "hello" || request["store"] != false {
				t.Error("unexpected responses input or storage policy")
			}

			io.WriteString(out, `{"status":"completed","output":[{"content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":9,"output_tokens":2}}`)
		case "/v1/chat/completions":
			io.WriteString(out, `{"choices":[{"message":{"content":"answer"}}],"usage":{"prompt_tokens":9}}`)
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
		}
	}))
	defer server.Close()
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		config := DefaultConfig()
		model := config.Model(DefaultName)
		model.BaseURL = server.URL + "/v1"
		model.APIs, model.PlanningAPI = []string{api}, ResponsesAPI
		models := config.WorkflowModels()
		if len(models) == 0 {
			t.Fatal("no ordinary model available")
		}

		reply, err := models[0].Query(t.Context(), "hello")
		if err != nil || reply.Text != "answer" || reply.Usage != (api == ResponsesAPI) || reply.Usage && (reply.Input != 9 || reply.Output != 2) {
			t.Fatalf("%s: %+v %v", api, reply, err)
		}
	}
}
