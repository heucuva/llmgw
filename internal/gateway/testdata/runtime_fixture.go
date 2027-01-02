package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
)

func main() {
	if os.Getenv("LLMGW_TEST_PARENT") != "" {
		os.Exit(1)
	}

	address := os.Getenv("OLLAMA_HOST")
	if address == "" {
		if len(os.Args) != 9 || os.Args[1] != "--host" || os.Args[3] != "--port" || os.Args[5] != "--model" || os.Args[7] != "--alias" {
			os.Exit(2)
		}

		address = os.Args[2] + ":" + os.Args[4]
	} else if len(os.Args) != 2 || os.Args[1] != "serve" || os.Getenv("OLLAMA_MODELS") == "" || os.Getenv("OLLAMA_NO_CLOUD") != "1" {
		os.Exit(3)
	}

	var pulled, loaded atomic.Bool
	list := `{"models":[{"name":"fixture:1","digest":"` + strings.Repeat("a", 64) + `"}]}`
	http.ListenAndServe(address, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/health":
			io.WriteString(out, `{"status":"ok"}`)
		case "/api/version":
			io.WriteString(out, `{"version":"fixture"}`)
		case "/api/tags", "/api/ps":
			if req.URL.Path == "/api/tags" && pulled.Load() || req.URL.Path == "/api/ps" && loaded.Load() {
				io.WriteString(out, list)
			} else {
				io.WriteString(out, `{"models":[]}`)
			}
		case "/api/pull", "/api/generate":
			var input struct {
				Model string
				Keep  int `json:"keep_alive"`
			}
			if json.NewDecoder(req.Body).Decode(&input) != nil || input.Model != "fixture:1" {
				http.Error(out, "bad request", 400)
				return
			}

			if req.URL.Path == "/api/pull" {
				pulled.Store(true)
				io.WriteString(out, `{"status":"success"}`)
			} else {
				loaded.Store(input.Keep != 0)
				io.WriteString(out, `{"done":true}`)
			}
		case "/api/chat":
			io.WriteString(out, `{"message":{"role":"assistant","content":"fixture-answer"},"done":true,"done_reason":"stop","prompt_eval_count":2,"eval_count":1}`)
		default:
			http.NotFound(out, req)
		}
	}))
}
