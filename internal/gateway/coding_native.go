package gateway

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (run *codingRun) initCodex() error {
	client := map[string]string{"name": "llmgw", "version": "1"}
	if err := run.rpc("initialize", map[string]any{"clientInfo": client}, nil, nil); err != nil {
		return err
	}

	if err := run.proc.sendRPC(codingRPC{Method: "initialized"}); err != nil {
		return err
	}

	var auth struct {
		Account struct {
			Type string `json:"type"`
		} `json:"account"`
	}
	if err := run.rpc("account/read", map[string]bool{"refreshToken": false}, &auth, nil); err != nil {
		return err
	}
	if auth.Account.Type != "chatgpt" {
		return errWorkDenied
	}
	return nil
}

func codexInput(text string) []map[string]string {
	return []map[string]string{{"type": "text", "text": text}}
}

func (run *codingRun) codex() (string, CodingUsage, error) {
	var usage CodingUsage
	detach, err := run.launch("app-server")
	if err != nil {
		return "", usage, err
	}
	defer detach()
	if err := run.initCodex(); err != nil {
		return "", usage, err
	}

	method := "thread/start"
	params := map[string]any{"cwd": run.cwd(), "approvalPolicy": "on-request", "sandbox": "read-only"}
	if run.session.Native != "" {
		method = "thread/resume"
		params["threadId"] = run.session.Native
	}
	var result struct {
		Thread codexThread `json:"thread"`
	}
	if err := run.rpc(method, params, &result, nil); err != nil {
		return "", usage, err
	}
	if result.Thread.CWD != run.cwd() {
		return "", usage, errCodingProtocol
	}
	if err := run.bind(result.Thread.ID, false); err != nil {
		return "", usage, err
	}

	var start struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := run.rpc("turn/start", map[string]any{"threadId": run.session.Native, "input": codexInput(run.session.last().Prompt)}, &start, nil); err != nil {
		return "", usage, err
	}
	if start.Turn.ID == "" {
		return "", usage, errCodingProtocol
	}
	run.nativeTurn = start.Turn.ID
	var pending *codingSteer
	var awaiting string
	var answer string
	for {
		select {
		case <-run.ctx.Done():
			return "", usage, errCodingLost
		case steer := <-run.steer:
			if pending != nil {
				steer.ack <- errTurnConflict
				continue
			}
			awaiting, err = run.proc.call("turn/steer", map[string]any{"threadId": run.session.Native, "expectedTurnId": run.nativeTurn, "input": codexInput(steer.text)})
			if err != nil {
				steer.ack <- err
				return "", usage, err
			}
			pending = &steer
		case line, ok := <-run.proc.lines:
			if !ok {
				return "", usage, errCodingLost
			}
			var msg codingRPC
			if jsonv2.Unmarshal(line, &msg) != nil {
				return "", usage, errCodingProtocol
			}
			if msg.Method == "" {
				if pending == nil || string(msg.ID) != awaiting {
					return "", usage, errCodingProtocol
				}
				var result struct {
					ID string `json:"turnId"`
				}
				if jsonv2.Unmarshal(msg.Result, &result) != nil || result.ID != run.nativeTurn {
					pending.ack <- errCodingUnsupported
				} else {
					pending.ack <- run.saveSteer(pending.text)
				}
				pending = nil
				continue
			}
			if len(msg.ID) != 0 {
				if err := run.respond(msg, true); err != nil {
					return "", usage, err
				}
				continue
			}

			var event struct {
				Thread string `json:"threadId"`
				TurnID string `json:"turnId"`
				Delta  string `json:"delta"`
				Turn   struct {
					ID     string `json:"id"`
					Status string `json:"status"`
				} `json:"turn"`
				Item struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"item"`
				Tokens struct {
					Last struct {
						Input  *int64 `json:"inputTokens"`
						Output *int64 `json:"outputTokens"`
					} `json:"last"`
				} `json:"tokenUsage"`
			}
			if jsonv2.Unmarshal(msg.Params, &event) != nil || event.Thread != run.session.Native {
				continue
			}
			if msg.Method == "turn/completed" && event.Turn.ID == run.nativeTurn {
				if event.Turn.Status != "completed" {
					return "", usage, errCodingProtocol
				}
				if answer == "" {
					answer = run.progress
				}
				return answer, usage, nil
			}
			if event.TurnID != run.nativeTurn {
				continue
			}
			switch msg.Method {
			case "item/agentMessage/delta":
				if err := run.progressText(event.Delta); err != nil {
					return "", usage, err
				}
			case "item/completed":
				if event.Item.Type == "agentMessage" {
					answer = event.Item.Text
				}
			case "thread/tokenUsage/updated":
				usage.Input, usage.Output = event.Tokens.Last.Input, event.Tokens.Last.Output
			}
		}
	}
}

func (run *codingRun) saveSteer(text string) error {
	return run.handler.codingAccess(run.entry, func(index sessionIndex, owner string, _ time.Time) (bool, error) {
		s := index.Coding[run.session.ID]
		if s == nil || s.Owner != owner || !s.running() || s.last().ID != run.session.last().ID {
			return false, errSessionChanged
		}
		s.last().Steering = append(s.last().Steering, text)
		return true, nil
	})
}

func claudeSessionID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&15|64, b[8]&63|128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type claudeEvent struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	Session   string          `json:"session_id"`
	KeySource string          `json:"apiKeySource"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Response  struct {
		ID      string `json:"request_id"`
		Subtype string `json:"subtype"`
	} `json:"response"`
	Stream struct {
		Delta struct {
			Text string `json:"text"`
		} `json:"delta"`
	} `json:"event"`
	Usage struct {
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
	} `json:"usage"`
	Cost   *float64 `json:"total_cost_usd"`
	Failed bool     `json:"is_error"`
	Result string   `json:"result"`
}

func (run *codingRun) claudeAccount() error {
	cmd, temp, err := run.command(run.ctx, "auth", "status")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	out := &toolOutput{limit: int(run.policy.MaxBytes)}
	cmd.Stdout = out
	var status struct {
		LoggedIn  bool   `json:"loggedIn"`
		Method    string `json:"authMethod"`
		Directory string `json:"configDirectory"`
	}
	if cmd.Run() != nil || out.truncated || jsonv2.Unmarshal(out.buffer.Bytes(), &status) != nil ||
		!status.LoggedIn || status.Method != "claude.ai" || status.Directory != filepath.Join(run.runtime.Home, ".claude") {
		return errWorkDenied
	}
	return nil
}

func (run *codingRun) claude() (string, CodingUsage, error) {
	var usage CodingUsage
	if err := run.claudeAccount(); err != nil {
		return "", usage, err
	}

	args := []string{"--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json",
		"--permission-prompt-tool", "stdio", "--include-partial-messages", "--setting-sources", "user"}
	if run.session.Native == "" {
		if err := run.bind(claudeSessionID(), false); err != nil {
			return "", usage, err
		}
		args = append(args, "--session-id", run.session.Native)
	} else {
		args = append(args, "--resume", run.session.Native)
	}
	detach, err := run.launch(args...)
	if err != nil {
		return "", usage, err
	}
	defer detach()
	id := rand.Text()
	if err := run.proc.send(map[string]any{"type": "control_request", "request_id": id, "request": map[string]string{"subtype": "initialize"}}); err != nil {
		return "", usage, err
	}
	ready := false
	for {
		select {
		case <-run.ctx.Done():
			return "", usage, errCodingLost
		case line, ok := <-run.proc.lines:
			if !ok {
				return "", usage, errCodingLost
			}
			var msg claudeEvent
			if jsonv2.Unmarshal(line, &msg) != nil || msg.Session != "" && msg.Session != run.session.Native {
				return "", usage, errCodingProtocol
			}
			switch msg.Type {
			case "control_response":
				if ready || msg.Response.ID != id || msg.Response.Subtype != "success" {
					return "", usage, errCodingProtocol
				}
				ready = true
				message := map[string]string{"role": "user", "content": run.session.last().Prompt}
				if err := run.proc.send(map[string]any{"type": "user", "session_id": run.session.Native, "message": message, "parent_tool_use_id": nil}); err != nil {
					return "", usage, err
				}
			case "system":
				if msg.Subtype == "init" && msg.KeySource != "" && msg.KeySource != "none" {
					return "", usage, errWorkDenied
				}
			case "control_request":
				if err := run.claudePermission(msg, ready); err != nil {
					return "", usage, err
				}
			case "stream_event":
				if err := run.progressText(msg.Stream.Delta.Text); err != nil {
					return "", usage, err
				}
			case "result":
				if !ready || msg.Session != run.session.Native || msg.Failed || msg.Subtype != "success" {
					return "", usage, errCodingProtocol
				}
				usage.Input, usage.Output, usage.USD = msg.Usage.Input, msg.Usage.Output, msg.Cost
				return msg.Result, usage, nil
			}
		}
	}
}

func (run *codingRun) claudePermission(msg claudeEvent, ready bool) error {
	var p struct {
		Subtype string          `json:"subtype"`
		Tool    string          `json:"tool_name"`
		Input   json.RawMessage `json:"input"`
	}
	if msg.RequestID == "" || jsonv2.Unmarshal(msg.Request, &p) != nil {
		return errCodingProtocol
	}

	response := map[string]any{"subtype": "error", "request_id": msg.RequestID, "error": "unsupported request"}
	if p.Subtype == "can_use_tool" {
		kind := map[string]string{"Read": "read", "Edit": "edit", "Write": "edit", "Bash": "execute"}[p.Tool]
		decision := map[string]any{"behavior": "deny", "message": "Permission denied"}
		if ready && kind != "" && strings.HasPrefix(string(p.Input), "{") && run.approve(kind, msg.Request) {
			decision = map[string]any{"behavior": "allow", "updatedInput": p.Input}
		}
		response = map[string]any{"subtype": "success", "request_id": msg.RequestID, "response": decision}
	}
	return run.proc.send(map[string]any{"type": "control_response", "response": response})
}
