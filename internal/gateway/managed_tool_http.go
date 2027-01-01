package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

func (tools *managedRuntime) visibleNames(username string) []string {
	var names []string
	for name, tool := range tools.policy.Tools {
		if slices.Contains(tool.Users, username) && tools.access.permitsTarget(username, actionTool, name) {
			names = append(names, name)
		}
	}

	slices.Sort(names)
	return names
}

func (handler *Handler) serveManagedTool(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directNativeRequest(req, listen) || req.Method != http.MethodPost && req.ContentLength != 0 {
		writeError(out, http.StatusForbidden, "direct local tool access required")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var query string
	if req.Method == http.MethodPost {
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "tool request too large")
			return
		}

		if !utf8.Valid(data) {
			writeError(out, http.StatusBadRequest, "expected UTF-8")
			return
		}

		if req.Pattern == "POST /tools/invoke" {
			handler.callManagedTool(out, req, entry, data)
			return
		}

		var search struct {
			Query string `json:"query"`
		}
		if codec.Decode(data, &search) != nil || strings.TrimSpace(search.Query) == "" {
			writeError(out, http.StatusBadRequest, "expected tool search query")
			return
		}

		query = strings.ToLower(strings.TrimSpace(search.Query))
	}

	policy := handler.tools.policy
	selected := req.PathValue("name")
	items := make([]map[string]any, 0)
	for _, name := range handler.tools.visibleNames(entry.Username) {
		tool := policy.Tools[name]
		if selected != "" && name != selected ||
			query != "" && !strings.Contains(strings.ToLower(name+" "+tool.Description), query) {
			continue
		}

		items = append(items, map[string]any{
			"name": name, "description": tool.Description, "input_bytes": policy.InputBytes, "output_bytes": policy.OutputBytes,
			"can_invoke": handler.router.permissions.allows(entry.Username, scopeToolsInvoke),
			"input_schema": map[string]any{
				"type": "object", "properties": map[string]any{"text": map[string]string{"type": "string"}},
				"required": []string{"text"}, "additionalProperties": false,
			},
		})
	}

	out.Header().Set("Content-Type", "application/json")
	if selected != "" {
		if len(items) == 0 {
			writeError(out, http.StatusNotFound, errToolMissing.Error())
			return
		}

		json.NewEncoder(out).Encode(items[0])
		return
	}

	json.NewEncoder(out).Encode(map[string]any{"data": items})
}

func (handler *Handler) callManagedTool(out http.ResponseWriter, req *http.Request, entry apikey.Entry, data []byte) {
	tools := handler.tools
	var input struct {
		Agent         string `json:"agent"`
		AgentRevision string `json:"agent_revision"`
		Review        bool   `json:"review"`
		Approval      string `json:"approval"`
		Tool          string `json:"tool"`
		Args          struct {
			Text *string `json:"text"`
		} `json:"args"`
	}
	if codec.Decode(data, &input) != nil || input.Tool == "" || input.Args.Text == nil {
		writeError(out, http.StatusBadRequest, "expected tool and args.text")
		return
	}

	if int64(len(*input.Args.Text)) > int64(tools.policy.InputBytes) {
		writeError(out, http.StatusRequestEntityTooLarge, "tool input too large")
		return
	}

	if !slices.Contains(tools.policy.Tools[input.Tool].Users, entry.Username) {
		writeError(out, http.StatusNotFound, errToolMissing.Error())
		return
	}

	if !tools.access.permitsTarget(entry.Username, actionTool, input.Tool) {
		if err := handler.recordDenial(entry, actionTool, input.Tool); err != nil {
			sessionError(out, err)
			return
		}

		writeError(out, http.StatusNotFound, errToolMissing.Error())
		return
	}

	if input.Agent != "" || input.AgentRevision != "" {
		agent := handler.router.agents[input.Agent]
		if !agent.allows(entry.Username) || agent.revision() != input.AgentRevision || agent.Tools == nil ||
			!slices.Contains(agent.Tools.Allow, input.Tool) || !handler.router.permissions.allows(entry.Username, scopeChat) {
			if err := handler.recordDenial(entry, actionTool, input.Tool); err != nil {
				sessionError(out, err)
				return
			}

			writeError(out, http.StatusForbidden, "agent tool invocation denied")
			return
		}
	}

	action := reviewedAction{Action: actionTool, Target: input.Tool, Agent: input.Agent, AgentRevision: input.AgentRevision, Input: *input.Args.Text}
	ticket, err := handler.checkAction(entry, action, input.Review, input.Approval, nil, false)
	if err != nil {
		workError(out, err)
		return
	}

	if input.Review {
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(http.StatusAccepted)
		json.NewEncoder(out).Encode(ticket)
		return
	}

	if input.Agent != "" {
		if err := handler.router.admitAgent("tools:"+input.Agent, entry.Username); err != nil {
			err.write(out)
			return
		}
	}

	ctx := req.Context()
	if !entry.Expires.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, entry.Expires)
		defer cancel()
	}

	result, truncated, err := tools.invoke(ctx, input.Tool, entry.Username, *input.Args.Text)
	switch {
	case errors.Is(err, errToolMissing):
		writeError(out, http.StatusNotFound, errToolMissing.Error())
	case errors.Is(err, errToolBusy):
		writeError(out, http.StatusTooManyRequests, errToolBusy.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		writeError(out, http.StatusRequestTimeout, "managed tool stopped")
	case err != nil:
		writeError(out, http.StatusBadGateway, errToolFailed.Error())
	default:
		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(map[string]any{"result": result, "truncated": truncated})
	}
}
