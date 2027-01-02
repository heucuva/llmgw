package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const a2aVersion = "1.0"

type a2aPart struct {
	Text      string `json:"text"`
	MediaType string `json:"mediaType,omitempty"`
}

type a2aMessage struct {
	ID      string    `json:"messageId"`
	Context string    `json:"contextId,omitempty"`
	Task    string    `json:"taskId,omitempty"`
	Role    string    `json:"role"`
	Parts   []a2aPart `json:"parts"`
}

type a2aSend struct {
	Message a2aMessage `json:"message"`
	Config  struct {
		Immediate bool     `json:"returnImmediately,omitempty"`
		Modes     []string `json:"acceptedOutputModes,omitempty"`
		History   *int     `json:"historyLength,omitempty"`
	} `json:"configuration"`
}

type a2aArtifact struct {
	ID    string    `json:"artifactId"`
	Parts []a2aPart `json:"parts"`
}

type a2aTask struct {
	ID      string `json:"id"`
	Context string `json:"contextId"`
	Status  struct {
		State   string      `json:"state"`
		Updated time.Time   `json:"timestamp"`
		Message *a2aMessage `json:"message,omitempty"`
	} `json:"status"`
	Artifacts []a2aArtifact `json:"artifacts,omitempty"`
	History   []a2aMessage  `json:"history,omitempty"`
}

func a2aText(parts []a2aPart) (string, error) {
	var text strings.Builder
	for _, p := range parts {
		if p.Text == "" || p.MediaType != "" && p.MediaType != "text/plain" {
			return "", errCodingUnsupported
		}
		text.WriteString(p.Text)
	}
	if text.Len() == 0 {
		return "", errWorkInput
	}
	return text.String(), nil
}

func a2aCard(listen string) any {
	modes := []string{"text/plain"}
	return map[string]any{
		"name": "llmgw", "description": "Assigned local coding agent", "version": "1",
		"supportedInterfaces": []any{map[string]string{"url": "http://" + listen + "/a2a", "protocolBinding": "HTTP+JSON", "protocolVersion": a2aVersion}},
		"defaultInputModes":   modes, "defaultOutputModes": modes, "capabilities": struct{}{},
		"securitySchemes":      map[string]any{"listener": map[string]any{"httpAuthSecurityScheme": map[string]string{"scheme": "Bearer"}}},
		"securityRequirements": []any{map[string]any{"schemes": map[string]any{"listener": map[string]any{"list": []string{}}}}},
		"skills":               []any{map[string]any{"id": "code", "name": "Coding", "description": "Send a text task to the assigned local workspace", "tags": []string{"coding"}}},
	}
}

func a2aProject(id string, task CodingTask, history int, artifacts bool) a2aTask {
	result := a2aTask{ID: task.ID, Context: id}
	result.Status.Updated = task.Updated
	switch task.State {
	case codingRunning:
		result.Status.State = "TASK_STATE_WORKING"
	case codingCompleted:
		result.Status.State = "TASK_STATE_COMPLETED"
		if artifacts && task.Answer != "" {
			result.Artifacts = []a2aArtifact{{ID: task.ID, Parts: []a2aPart{{Text: task.Answer}}}}
		}
	case codingCanceled:
		result.Status.State = "TASK_STATE_CANCELED"
	default:
		result.Status.State = "TASK_STATE_FAILED"
	}
	if history > 0 {
		result.History = []a2aMessage{{ID: task.MessageID, Task: task.ID, Context: id, Role: "ROLE_USER", Parts: []a2aPart{{Text: task.Prompt}}}}
	}
	return result
}

func (h *Handler) serveA2A(out http.ResponseWriter, req *http.Request) {
	if !h.beginRequest(out, req) {
		return
	}
	defer h.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	p := h.config.Sessions.Coding
	target, ok := p.Inbound[entry.Username]
	check := req.Clone(req.Context())
	check.URL.RawQuery = ""
	if !ok || !h.nativeSession(check) || !h.router.permissions.allows(entry.Username, scopeCodingRun) {
		codingError(out, errWorkDenied)
		return
	}
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("A2A-Version", a2aVersion)
	version := req.Header.Get("A2A-Version")
	if version != "" && version != a2aVersion {
		codingError(out, errCodingUnsupported)
		return
	}

	var response any
	var err error
	switch {
	case req.URL.Path == "/.well-known/agent-card.json":
		response = a2aCard(h.config.Listen)
	case req.URL.Path == "/a2a/message:send":
		var send a2aSend
		if !readNativeSession(out, req, &send, int64(h.Runtime().RequestBytes)) {
			return
		}
		response, err = h.receiveA2A(req.Context(), entry, target, send)
	default:
		response, err = h.tasksA2A(req, entry)
	}
	if err != nil {
		codingError(out, err)
		return
	}
	json.NewEncoder(out).Encode(response)
}

func (h *Handler) receiveA2A(ctx context.Context, entry apikey.Entry, target CodingTarget, send a2aSend) (any, error) {
	msg := send.Message
	if msg.Role != "ROLE_USER" || msg.Task != "" || send.Config.History != nil && *send.Config.History < 0 ||
		len(send.Config.Modes) > 0 && !slices.Contains(send.Config.Modes, "text/plain") {
		return nil, errCodingUnsupported
	}
	text, err := a2aText(msg.Parts)
	if err != nil {
		return nil, err
	}
	in := CodingRequest{CodingTarget: target, ID: msg.Context, MessageID: msg.ID, Prompt: text}
	view, _, err := h.startCoding(entry, in, "send", true)
	if err != nil {
		return nil, err
	}
	history := 1
	if send.Config.History != nil {
		history = *send.Config.History
	}
	for {
		for _, task := range view.Tasks {
			if task.MessageID == msg.ID && (send.Config.Immediate || task.State != codingRunning) {
				return map[string]any{"task": a2aProject(view.ID, task, history, true)}, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		view, err = h.codingGet(entry, CodingRequest{ID: view.ID}, true)
		if err != nil {
			return nil, err
		}
	}
}

func (h *Handler) tasksA2A(req *http.Request, entry apikey.Entry) (any, error) {
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return nil, errWorkInput
	}
	id := req.PathValue("task")
	cancel := req.Method == http.MethodPost
	if cancel {
		var ok bool
		id, ok = strings.CutSuffix(req.PathValue("action"), ":cancel")
		var empty struct{}
		data, err := io.ReadAll(io.LimitReader(req.Body, 1025))
		if !ok || id == "" || err != nil || len(data) > 1024 || len(data) > 0 && jsonv2.Unmarshal(data, &empty, jsonv2.RejectUnknownMembers(true)) != nil {
			return nil, errWorkInput
		}
	}
	history, limit, offset := 0, 50, 0
	include := id != ""
	var after time.Time
	for key, values := range query {
		if len(values) != 1 || id != "" && key != "historyLength" {
			return nil, errWorkInput
		}
		switch key {
		case "historyLength":
			history, err = strconv.Atoi(values[0])
		case "pageSize":
			limit, err = strconv.Atoi(values[0])
		case "pageToken":
			if values[0] != "" {
				offset, err = strconv.Atoi(values[0])
			}
		case "statusTimestampAfter":
			after, err = time.Parse(time.RFC3339Nano, values[0])
		case "includeArtifacts":
			include, err = strconv.ParseBool(values[0])
		case "contextId", "status":
		default:
			return nil, errWorkInput
		}
		if err != nil || history < 0 || limit < 1 || limit > 100 || offset < 0 {
			return nil, errWorkInput
		}
	}
	views, err := h.codingList(entry, true)
	if err != nil {
		return nil, err
	}
	list := make([]a2aTask, 0)
	for _, view := range views {
		if contextID := query.Get("contextId"); contextID != "" && view.ID != contextID {
			continue
		}
		for _, task := range view.Tasks {
			if id != "" && id != task.ID {
				continue
			}
			if cancel {
				in := CodingRequest{ID: view.ID, Task: id}
				if err := h.codingControl(req.Context(), entry, "cancel", in, true); err != nil {
					return nil, err
				}
				current, err := h.codingGet(entry, in, true)
				if err != nil {
					return nil, err
				}
				for _, item := range current.Tasks {
					if item.ID == id {
						return a2aProject(view.ID, item, history, true), nil
					}
				}
				return nil, errSessionMissing
			}
			result := a2aProject(view.ID, task, history, include)
			if id != "" {
				return result, nil
			}
			if status := query.Get("status"); (status == "" || status == result.Status.State) && !task.Updated.Before(after) {
				list = append(list, result)
			}
		}
	}
	if id != "" || offset > len(list) {
		return nil, errSessionMissing
	}
	slices.SortStableFunc(list, func(a, b a2aTask) int { return b.Status.Updated.Compare(a.Status.Updated) })
	end := min(offset+limit, len(list))
	next := ""
	if end < len(list) {
		next = strconv.Itoa(end)
	}
	return map[string]any{"tasks": list[offset:end], "totalSize": len(list), "nextPageToken": next, "pageSize": limit}, nil
}

func (run *codingRun) hosted() (string, error) {
	r := run.runtime
	token := os.Getenv(r.BearerEnv)
	if token == "" {
		return "", errWorkDenied
	}
	limit := int64(run.policy.MaxBytes)
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: limit},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	exchange := func(ctx context.Context, method, path string, body []byte, result any) error {
		req, err := http.NewRequestWithContext(ctx, method, r.URL+path, bytes.NewReader(body))
		if err != nil {
			return errCodingProtocol
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("A2A-Version", a2aVersion)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return errCodingLost
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err != nil || int64(len(data)) > limit || res.StatusCode != 200 || jsonv2.Unmarshal(data, result) != nil {
			return errCodingProtocol
		}
		return nil
	}
	send := a2aSend{Message: a2aMessage{ID: run.session.last().ID, Context: run.session.Native, Role: "ROLE_USER", Parts: []a2aPart{{Text: run.session.last().Prompt}}}}
	send.Config.Immediate = true
	send.Config.Modes = []string{"text/plain"}
	var response struct {
		Task    *a2aTask    `json:"task"`
		Message *a2aMessage `json:"message"`
	}
	if err := exchange(run.ctx, "POST", "/message:send", planJSON(send), &response); err != nil {
		return "", err
	}
	if msg := response.Message; msg != nil {
		if response.Task != nil || msg.Role != "ROLE_AGENT" || msg.ID == "" || run.bind(msg.Context, false) != nil {
			return "", errCodingProtocol
		}
		return a2aText(msg.Parts)
	}
	task := response.Task
	if task == nil || !apikey.ValidName(task.ID) || task.ID == "." || task.ID == ".." || run.bind(task.Context, false) != nil {
		return "", errCodingProtocol
	}
	id := task.ID
	path := "/tasks/" + url.PathEscape(id)
	for {
		if task.ID != id || task.Context != run.session.Native {
			return "", errCodingProtocol
		}
		switch task.Status.State {
		case "TASK_STATE_COMPLETED":
			var parts []a2aPart
			for _, artifact := range task.Artifacts {
				parts = append(parts, artifact.Parts...)
			}
			if len(parts) == 0 && task.Status.Message != nil {
				parts = task.Status.Message.Parts
			}
			return a2aText(parts)
		case "TASK_STATE_WORKING", "TASK_STATE_SUBMITTED":
			if m := task.Status.Message; m != nil {
				text, err := a2aText(m.Parts)
				if err != nil {
					return "", err
				}
				run.mu.Lock()
				run.progress = text
				run.mu.Unlock()
			}
		default:
			return "", errCodingProtocol
		}
		select {
		case <-run.ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
		task = &a2aTask{}
		err := exchange(run.ctx, "GET", path, nil, task)
		if run.ctx.Err() != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var confirmed a2aTask
			if exchange(ctx, "POST", path+":cancel", []byte("{}"), &confirmed) != nil || confirmed.ID != id || confirmed.Context != run.session.Native || confirmed.Status.State != "TASK_STATE_CANCELED" {
				return "", errCodingLost
			}
			return "", context.Canceled
		}
		if err != nil {
			return "", err
		}
	}
}
