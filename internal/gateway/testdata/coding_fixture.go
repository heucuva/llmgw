// Disposable stdio peer for coding runtime and IDE interoperability tests.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type object = map[string]any

func main() {
	if os.Getenv("LLMGW_CODING_PRIVATE") != "" || os.Getenv("HOME") != os.Args[2] {
		os.Exit(11)
	}
	mode := os.Args[1]
	unexpected := func() {
		if err := os.WriteFile(filepath.Join(os.Args[2], "unexpected-start"), []byte(mode), 0600); err != nil {
			os.Exit(23)
		}
		os.Exit(24)
	}

	cwd, _ := os.Getwd()
	if cwd != os.Args[3] {
		os.Exit(12)
	}
	out := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	native := "native-secret-" + rand.Text()
	reply := func(id any, result any) {
		out.Encode(object{"jsonrpc": "2.0", "id": id, "result": result})
	}
	event := func(method string, params object) {
		out.Encode(object{"jsonrpc": "2.0", "method": method, "params": params})
	}
	update := func(text string) {
		event("session/update", object{"sessionId": native, "update": object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": text}}})
	}
	end := func(answer string) {
		event("item/completed", object{"threadId": native, "turnId": "turn", "item": object{"type": "agentMessage", "text": answer}})
		event("turn/completed", object{"threadId": native, "turn": object{"id": "turn", "status": "completed"}})
	}
	if mode == "claude" || mode == "console" {
		if os.Args[4] == "auth" && os.Args[5] == "status" {
			method := "claude.ai"
			if mode == "console" {
				method = "api_key"
			}
			out.Encode(object{"loggedIn": true, "authMethod": method, "configDirectory": os.Getenv("CLAUDE_CONFIG_DIR")})
			return
		}
		if mode == "console" {
			unexpected()
		}

		n := slices.Index(os.Args, "--session-id")
		if n < 0 {
			n = slices.Index(os.Args, "--resume")
		}
		native = os.Args[n+1]
	}
	if mode == "codex" && os.Args[4] != "app-server" {
		os.Exit(13)
	}
	turns := 0
	for scanner.Scan() {
		var msg object
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			os.Exit(14)
		}
		id := msg["id"]
		params, _ := msg["params"].(object)
		if mode == "claude" {
			switch msg["type"] {
			case "control_request":
				out.Encode(object{"type": "control_response", "response": object{"request_id": msg["request_id"], "subtype": "success"}})
			case "user":
				if msg["session_id"] != native {
					os.Exit(15)
				}
				out.Encode(object{"type": "control_request", "request_id": "r", "request": object{"subtype": "can_use_tool", "tool_name": "Unknown", "input": object{}}})
			case "control_response":
				if !strings.Contains(scanner.Text(), `"behavior":"deny"`) {
					os.Exit(16)
				}
				result := "claude new"
				if slices.Contains(os.Args, "--resume") {
					result = "claude resumed"
				}
				out.Encode(object{"type": "result", "subtype": "success", "session_id": native, "result": result, "usage": object{"input_tokens": 7, "output_tokens": 4}, "total_cost_usd": 0.03})
			}
			continue
		}
		switch msg["method"] {
		case "initialize":
			if mode == "codex" || mode == "paid" {
				if msg["jsonrpc"] != nil {
					os.Exit(17)
				}
				reply(id, object{})
			} else {
				reply(id, object{"protocolVersion": 1, "agentCapabilities": object{"loadSession": mode != "warm", "sessionCapabilities": object{"list": object{}}}})
			}
		case "initialized":
		case "account/read":
			account := "chatgpt"
			if mode == "paid" {
				account = "apiKey"
			}
			reply(id, object{"account": object{"type": account}})
		case "thread/start", "thread/resume", "thread/read":
			if mode == "paid" {
				unexpected()
			}

			if params["threadId"] != nil {
				native = params["threadId"].(string)
			}
			reply(id, object{"thread": object{"id": native, "cwd": cwd, "turns": []any{object{"items": []any{object{"type": "agentMessage", "text": "snapshot"}}}}}})
		case "thread/list":
			reply(id, object{"data": []any{object{"id": "native-secret-import", "cwd": cwd, "preview": "preview"}}})
		case "turn/start":
			reply(id, object{"turn": object{"id": "turn"}})
			event("item/agentMessage/delta", object{"threadId": native, "turnId": "turn", "delta": "working"})
			if !strings.Contains(scanner.Text(), "steer") {
				end("codex result")
			}
		case "turn/steer":
			if params["expectedTurnId"] != "turn" {
				os.Exit(18)
			}
			reply(id, object{"turnId": "turn"})
			end("steered")
		case "session/list":
			reply(id, object{"sessions": []any{object{"sessionId": "native-secret-import", "cwd": cwd, "title": "review me"}, object{"sessionId": "foreign", "cwd": "other", "title": "not visible"}}})
		case "session/new":
			reply(id, object{"sessionId": native})
		case "session/load":
			native = params["sessionId"].(string)
			update("snapshot")
			reply(id, object{})
			turns = 1
		case "session/prompt":
			if params["sessionId"] != native {
				os.Exit(19)
			}
			text := params["prompt"].([]any)[0].(object)["text"].(string)
			switch text {
			case "exit":
				os.Exit(20)
			case "wait":
				update("waiting")
				time.Sleep(time.Minute)
			case "permission", "denied", "permanent":
				kind := "allow_once"
				if text == "permanent" {
					kind = "allow_always"
				}
				out.Encode(object{"jsonrpc": "2.0", "method": "session/request_permission", "id": "ask", "params": object{
					"sessionId": native, "toolCall": object{"kind": "read", "toolCallId": "t", "title": "read sample"},
					"options": []any{object{"kind": kind, "optionId": "yes", "name": "permission"}},
				}})
				if !scanner.Scan() {
					os.Exit(21)
				}
				if strings.Contains(scanner.Text(), `"optionId":"yes"`) {
					update("allowed")
				} else {
					update("denied")
				}
			case "proposal":
				update(`{"llmgw_delegate":{"runtime":"codex","workspace":"project","prompt":"check"}}`)
			default:
				if turns == 0 {
					update("fresh: " + text)
				} else {
					update("resumed: " + text)
				}
			}
			turns++
			reply(id, object{"stopReason": "end_turn", "usage": object{"inputTokens": 4, "outputTokens": 2}})
		default:
			os.Exit(22)
		}
	}
}
