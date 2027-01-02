package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type codingProcess struct {
	in       io.WriteCloser
	lines    chan []byte
	done     chan struct{}
	stop     context.CancelFunc
	timer    *time.Timer
	limit    int
	sequence int
	acp      bool
}

func (hub *codingHub) drop(id string) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if proc := hub.idle[id]; proc != nil {
		delete(hub.idle, id)
		proc.timer.Stop()
		proc.stop()
	}
}

func (hub *codingHub) park(id string, proc *codingProcess, ttl time.Duration) {
	select {
	case <-proc.done:
		return
	default:
	}

	hub.idle[id] = proc
	var timer *time.Timer
	timer = time.AfterFunc(ttl, func() {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		if hub.idle[id] == proc && proc.timer == timer {
			delete(hub.idle, id)
			proc.stop()
		}
	})
	proc.timer = timer
}

func (run *codingRun) cwd() string {
	return run.runtime.Workspaces[run.session.Workspace]
}

func (run *codingRun) command(ctx context.Context, extra ...string) (*exec.Cmd, string, error) {
	r := run.runtime
	if err := verifyRuntimeFile(run.ctx, r.Executable, r.SHA256, false); err != nil {
		return nil, "", errCodingProtocol
	}
	for _, dir := range []string{r.Home, run.cwd()} {
		if _, err := runtimePath(dir, true); err != nil {
			return nil, "", errWorkspace
		}
	}

	cmd, err := isolatedCommand(ctx, r.Executable, append(slices.Clone(r.Args), extra...))
	if err != nil {
		return nil, "", errCodingProtocol
	}

	temp := cmd.Dir
	cmd.Dir = run.cwd()
	cmd.Env = append(cmd.Env, "HOME="+r.Home, "USERPROFILE="+r.Home, "APPDATA="+r.Home, "LOCALAPPDATA="+r.Home,
		"XDG_CONFIG_HOME="+filepath.Join(r.Home, ".config"), "CODEX_HOME="+filepath.Join(r.Home, ".codex"),
		"CLAUDE_CONFIG_DIR="+filepath.Join(r.Home, ".claude"))
	return cmd, temp, nil
}

func (run *codingRun) launch(extra ...string) (func() bool, error) {
	if run.proc != nil {
		return context.AfterFunc(run.ctx, run.proc.stop), nil
	}

	ctx, stop := context.WithCancel(context.Background())
	cmd, temp, err := run.command(ctx, extra...)
	if err != nil {
		stop()
		return nil, err
	}

	in, err := cmd.StdinPipe()
	if err != nil {
		stop()
		os.RemoveAll(temp)
		return nil, errCodingProtocol
	}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		stop()
		in.Close()
		os.RemoveAll(temp)
		return nil, errCodingProtocol
	}

	proc := &codingProcess{in: in, lines: make(chan []byte), stop: stop, done: make(chan struct{}),
		limit: int(run.policy.MaxBytes), acp: run.runtime.Adapter == codingACP}
	run.proc = proc
	hub := &run.handler.coding
	id := run.session.ID
	hub.jobs.Add(1)
	go func() {
		defer hub.jobs.Done()
		defer os.RemoveAll(temp)
		defer close(proc.lines)
		context.AfterFunc(ctx, func() { out.Close(); in.Close() })
		scanner := bufio.NewScanner(out)
		scanner.Buffer(nil, proc.limit)
		for scanner.Scan() {
			select {
			case proc.lines <- slices.Clone(scanner.Bytes()):
			case <-ctx.Done():
			}
			if ctx.Err() != nil {
				break
			}
		}
		stop()
		cmd.Wait()
		hub.mu.Lock()
		close(proc.done)
		if hub.idle[id] == proc {
			proc.timer.Stop()
			delete(hub.idle, id)
		}
		hub.mu.Unlock()
	}()
	return context.AfterFunc(run.ctx, stop), nil
}

func (p *codingProcess) send(value any) error {
	line, err := json.Marshal(value)
	if err != nil || len(line) > p.limit {
		return errCodingProtocol
	}

	if _, err := p.in.Write(append(line, '\n')); err != nil {
		return errCodingLost
	}
	return nil
}

type codingRPC struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	Method  string          `json:"method,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func (p *codingProcess) sendRPC(msg codingRPC) error {
	if p.acp {
		msg.JSONRPC = "2.0"
	}

	return p.send(msg)
}

func (p *codingProcess) call(method string, params any) (string, error) {
	p.sequence++
	id := planJSON(p.sequence)
	return string(id), p.sendRPC(codingRPC{ID: id, Method: method, Params: planJSON(params)})
}

func (run *codingRun) rpc(method string, params, result any, update func(codingRPC) error) error {
	id, err := run.proc.call(method, params)
	if err != nil {
		return err
	}

	for {
		select {
		case <-run.ctx.Done():
			return errCodingLost
		case line, ok := <-run.proc.lines:
			if !ok {
				return errCodingLost
			}

			var msg codingRPC
			if jsonv2.Unmarshal(line, &msg) != nil || run.proc.acp && msg.JSONRPC != "2.0" {
				return errCodingProtocol
			}
			if msg.Method != "" {
				if len(msg.ID) != 0 {
					if err := run.respond(msg, method == "session/prompt" || method == "turn/start"); err != nil {
						return err
					}
				} else if update != nil {
					if err := update(msg); err != nil {
						return err
					}
				}
				continue
			}

			if string(msg.ID) != id || len(msg.Error) != 0 || len(msg.Result) == 0 || result != nil && jsonv2.Unmarshal(msg.Result, result) != nil {
				return errCodingProtocol
			}
			return nil
		}
	}
}

func (run *codingRun) progressText(text string) error {
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.progress)+len(text) > int(run.policy.MaxBytes) {
		return errCodingProtocol
	}

	run.progress += text
	return nil
}

func (run *codingRun) approve(kind string, details json.RawMessage) bool {
	if run.session.Inbound || !slices.Contains(run.runtime.Permissions, kind) ||
		!run.handler.router.permissions.allows(run.entry.Username, scopeCodingApprove) {
		return false
	}

	var fields map[string]json.RawMessage
	if jsonv2.Unmarshal(details, &fields) != nil {
		return false
	}
	for _, key := range []string{"sessionId", "threadId", "turnId", "session_id"} {
		delete(fields, key)
	}

	ch := make(chan bool, 1)
	run.mu.Lock()
	run.permission = &CodingPermission{Review: rand.Text(), Kind: kind, Details: planJSON(fields)}
	run.decision = ch
	run.mu.Unlock()
	select {
	case <-run.proc.done:
		return false
	case <-run.ctx.Done():
		return false
	case approved := <-ch:
		return approved && run.ctx.Err() == nil
	}
}

func (run *codingRun) respond(msg codingRPC, interactive bool) error {
	reply := codingRPC{ID: msg.ID}
	switch {
	case run.proc.acp && msg.Method == "session/request_permission":
		var p struct {
			Session string `json:"sessionId"`
			Tool    struct {
				Kind string `json:"kind"`
				ID   string `json:"toolCallId"`
			} `json:"toolCall"`
			Options []struct {
				ID   string `json:"optionId"`
				Kind string `json:"kind"`
			} `json:"options"`
		}
		outcome := map[string]string{"outcome": "cancelled"}
		if interactive && jsonv2.Unmarshal(msg.Params, &p) == nil && p.Session == run.session.Native && p.Tool.ID != "" {
			seen := make(map[string]bool)
			var once string
			for _, option := range p.Options {
				if option.ID == "" || seen[option.ID] {
					once = ""
					break
				}
				seen[option.ID] = true
				if option.Kind == "allow_once" {
					once = option.ID
				}
			}
			if once != "" && run.approve(p.Tool.Kind, msg.Params) {
				outcome = map[string]string{"outcome": "selected", "optionId": once}
			}
		}
		reply.Result = planJSON(map[string]any{"outcome": outcome})
	case !run.proc.acp && (msg.Method == "item/commandExecution/requestApproval" || msg.Method == "item/fileChange/requestApproval"):
		var p struct {
			Thread  string `json:"threadId"`
			Turn    string `json:"turnId"`
			Item    string `json:"itemId"`
			Command string `json:"command"`
		}
		kind := "edit"
		if strings.Contains(msg.Method, "commandExecution") {
			kind = "execute"
		}
		decision := "decline"
		if interactive && jsonv2.Unmarshal(msg.Params, &p) == nil && p.Thread == run.session.Native && p.Item != "" &&
			p.Turn == run.nativeTurn && p.Turn != "" && (kind != "execute" || p.Command != "") && run.approve(kind, msg.Params) {
			decision = "accept"
		}
		reply.Result = planJSON(map[string]string{"decision": decision})
	default:
		reply.Error = planJSON(map[string]any{"code": -32601, "message": "Capability not granted"})
	}
	return run.proc.sendRPC(reply)
}

type acpCapabilities struct {
	Version int `json:"protocolVersion"`
	Agent   struct {
		Load     bool `json:"loadSession"`
		Sessions struct {
			List   *struct{} `json:"list"`
			Resume *struct{} `json:"resume"`
		} `json:"sessionCapabilities"`
	} `json:"agentCapabilities"`
}

func (run *codingRun) initACP() (acpCapabilities, error) {
	var caps acpCapabilities
	err := run.rpc("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": struct{}{}}, &caps, nil)
	if err == nil && caps.Version != 1 {
		err = errCodingProtocol
	}
	return caps, err
}

func (run *codingRun) acp() (string, CodingUsage, error) {
	var usage CodingUsage
	detach, err := run.launch()
	if err != nil {
		return "", usage, err
	}
	defer detach()

	if !run.session.Warm {
		caps, err := run.initACP()
		if err != nil {
			return "", usage, err
		}
		params := map[string]any{"cwd": run.cwd(), "mcpServers": []any{}}
		if run.session.Native == "" {
			var session struct {
				ID string `json:"sessionId"`
			}
			if err := run.rpc("session/new", params, &session, nil); err != nil {
				return "", usage, err
			}
			if err := run.bind(session.ID, !caps.Agent.Load && caps.Agent.Sessions.Resume == nil); err != nil {
				return "", usage, err
			}
		} else {
			method := "session/load"
			if caps.Agent.Sessions.Resume != nil {
				method = "session/resume"
			} else if !caps.Agent.Load {
				return "", usage, errCodingLost
			}
			params["sessionId"] = run.session.Native
			if err := run.rpc(method, params, nil, nil); err != nil {
				return "", usage, err
			}
		}
	}

	var response struct {
		Stop  string `json:"stopReason"`
		Usage struct {
			Input  *int64 `json:"inputTokens"`
			Output *int64 `json:"outputTokens"`
		} `json:"usage"`
	}
	params := map[string]any{"sessionId": run.session.Native, "prompt": []any{map[string]string{"type": "text", "text": run.session.last().Prompt}}}
	err = run.rpc("session/prompt", params, &response, func(msg codingRPC) error {
		if msg.Method != "session/update" {
			return nil
		}
		update, err := readACPUpdate(msg.Params, run.session.Native)
		if err != nil {
			return err
		}
		if update.Role == "assistant" {
			return run.progressText(update.Text)
		}
		return nil
	})
	usage.Input, usage.Output = response.Usage.Input, response.Usage.Output
	if err == nil && response.Stop != "end_turn" {
		err = errCodingProtocol
	}
	return run.progress, usage, err
}

func readACPUpdate(data json.RawMessage, session string) (codingText, error) {
	var p struct {
		ID     string `json:"sessionId"`
		Update struct {
			Kind    string          `json:"sessionUpdate"`
			Content json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if jsonv2.Unmarshal(data, &p) != nil || p.ID != session {
		return codingText{}, errCodingProtocol
	}
	if p.Update.Kind != "agent_message_chunk" && p.Update.Kind != "user_message_chunk" {
		return codingText{}, nil
	}
	var content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if jsonv2.Unmarshal(p.Update.Content, &content) != nil {
		return codingText{}, errCodingProtocol
	}
	if content.Type == "text" {
		if p.Update.Kind == "agent_message_chunk" {
			return codingText{"assistant", content.Text}, nil
		}
		return codingText{"user", content.Text}, nil
	}
	return codingText{}, nil
}
