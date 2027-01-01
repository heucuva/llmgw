package gateway

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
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
	if id := req.PathValue("id"); id != "" {
		handler.tools.processStatus(out, entry, id, req.Method == http.MethodDelete)
		return
	}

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

		descriptor := map[string]any{
			"name": name, "description": tool.Description, "input_bytes": policy.InputBytes, "output_bytes": policy.OutputBytes,
			"can_invoke":   handler.router.permissions.allows(entry.Username, scopeToolsInvoke),
			"input_schema": tool.schema(policy), "kind": tool.kind(), "background": tool.Command != nil && tool.Command.Background,
			"requires_approval": handler.identity.reviewer(actionTool, name) != "",
		}
		if tool.Kind == toolProgram {
			descriptor["max_steps"] = policy.MaxProgramSteps
			descriptor["step_schema"] = map[string]any{
				"type": "object", "required": []string{"name", "tool", "args"}, "additionalProperties": false,
				"properties": map[string]any{
					"name": map[string]string{"type": "string"},
					"tool": map[string]any{"type": "string", "enum": slices.DeleteFunc(handler.tools.visibleNames(entry.Username), func(name string) bool { return policy.Tools[name].Kind == toolProgram })},
					"args": map[string]any{"type": "object", "additionalProperties": map[string]string{"type": "string"}},
					"when": map[string]any{"type": "object", "required": []string{"ref", "equals"}, "additionalProperties": false,
						"properties": map[string]any{"ref": map[string]string{"type": "string"}, "equals": map[string]string{"type": "string"}}},
					"approval": map[string]string{"type": "string"},
				},
			}
		}

		items = append(items, descriptor)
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
	var input managedCall
	if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(jsonv2.UnmarshalFunc(func(raw []byte, dest *string) error {
		if len(raw) == 0 || raw[0] != '"' {
			return errWorkInput
		}

		return json.Unmarshal(raw, dest)
	}))) != nil || input.Tool == "" || input.Args == nil {
		writeError(out, http.StatusBadRequest, "expected registered tool and typed args")
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(tools.policy.Timeout))
	defer cancel()
	if !entry.Expires.IsZero() {
		var expire context.CancelFunc
		ctx, expire = context.WithDeadline(ctx, entry.Expires)
		defer expire()
	}

	result, err := handler.invokeManaged(ctx, entry, input, nil)
	if err != nil {
		managedError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	if result.Ticket != nil {
		out.WriteHeader(http.StatusAccepted)
		json.NewEncoder(out).Encode(result.Ticket)
		return
	}

	if result.Process != "" {
		out.Header().Set("Location", "/v1/tools/processes/"+result.Process)
		out.WriteHeader(http.StatusAccepted)
	}

	json.NewEncoder(out).Encode(result)
}

func managedError(out http.ResponseWriter, err error) {
	var limited *agentLimitError
	switch {
	case errors.Is(err, errWorkInput):
		writeError(out, http.StatusBadRequest, "invalid managed call, step or typed input")
	case errors.Is(err, errWorkState):
		writeError(out, http.StatusConflict, "workflow is not in the required state")
	case errors.Is(err, errWorkChanged):
		writeError(out, http.StatusPreconditionFailed, "expected current workflow ETag")
	case errors.Is(err, errWorkMissing):
		writeError(out, http.StatusNotFound, "workflow or gate unavailable")
	case errors.Is(err, errWorkDenied):
		writeError(out, http.StatusForbidden, "managed action not authorized")
	case errors.Is(err, errWorkFull):
		writeError(out, http.StatusInsufficientStorage, "managed resource limit reached")
	case errors.As(err, &limited):
		limited.write(out)
	case errors.Is(err, errManagedSize):
		writeError(out, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, errManagedLoop), errors.Is(err, errManagedConflict):
		writeError(out, http.StatusConflict, err.Error())
	case errors.Is(err, errToolMissing):
		writeError(out, http.StatusNotFound, errToolMissing.Error())
	case errors.Is(err, errToolBusy):
		writeError(out, http.StatusTooManyRequests, errToolBusy.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		writeError(out, http.StatusRequestTimeout, "managed tool stopped")
	case errors.Is(err, errToolFailed), errors.Is(err, errManagedRollback), errors.Is(err, errManagedVerify):
		writeError(out, http.StatusBadGateway, err.Error())
	default:
		workError(out, err)
	}
}
