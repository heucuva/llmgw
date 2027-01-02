package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var mcpToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

const appReviewTTL = time.Minute

func (g *mcpLease) appOperation(ctx context.Context, peer MCPConnection, action string, in mcpInput) (any, error) {
	if action == "app" {
		return g.app(ctx, peer)
	}

	name, ok := strings.CutPrefix(in.Name, g.selection.Connection+"__")
	if !ok || !slices.Contains(g.selection.Tools, name) || len(in.Arguments) == 0 || in.Arguments[0] != '{' {
		return nil, errWorkDenied
	}

	digest := workDigest([]any{in.Name, in.Arguments})
	g.mu.Lock()
	if !g.appReady || g.ctx.Err() != nil {
		g.mu.Unlock()
		return nil, errWorkDenied
	}

	now := time.Now()
	if action == "app-review" {
		until := now.Add(appReviewTTL)
		if g.expires.Before(until) {
			until = g.expires
		}

		token := rand.Text()
		g.pending = appCallReview{token: token, digest: digest, expires: until}
		g.mu.Unlock()
		return map[string]any{"name": in.Name, "arguments": in.Arguments, "review": token, "expires_at": until}, nil
	}

	pending := g.pending
	if action != "call" || !in.Approved || pending.token == "" || pending.token != in.Review ||
		pending.digest != digest || !now.Before(pending.expires) {
		g.mu.Unlock()
		return nil, errWorkDenied
	}

	// Consume before dispatch: even an interrupted tool result cannot be retried on this approval.
	g.pending = appCallReview{}
	g.mu.Unlock()
	return g.operate(ctx, action, in)
}

func (g *mcpLease) app(ctx context.Context, peer MCPConnection) (any, error) {
	uri := g.selection.App
	if uri == "" || peer.Apps[uri] == "" {
		return nil, errWorkDenied
	}

	data, err := g.session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil || len(data.Contents) != 1 || data.Contents[0] == nil {
		return nil, errWorkDenied
	}
	part := data.Contents[0]
	hash := sha256.Sum256([]byte(part.Text))
	if part.URI != uri || strings.Split(part.MIMEType, ";")[0] != "text/html" || peer.Apps[uri] != hex.EncodeToString(hash[:]) {
		return nil, errWorkDenied
	}

	g.mu.Lock()
	g.appReady = true
	g.pending = appCallReview{}
	g.mu.Unlock()
	return map[string]string{"html": part.Text}, nil
}

// Adapt the response, not the server's registered handlers. Peer schemas are
// untrusted data and must not configure SDK dispatch or HTTP parameter headers.
func (g *mcpLease) relayDiscovery(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if err != nil || method != "tools/list" {
			return result, err
		}

		page, ok := result.(*mcp.ListToolsResult)
		if !ok {
			return nil, errWorkInput
		}

		remaining := mcpDiscoveryBudget(g.maxBytes)
		tools, err := g.peerTools(ctx, &remaining)
		if err != nil {
			return nil, errWorkDenied
		}

		visible := make([]*mcp.Tool, 0, len(page.Tools))
		for _, local := range page.Tools {
			if peer := tools[local.Name]; peer != nil {
				var schema struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(planJSON(peer.InputSchema), &schema) != nil || schema.Type != "object" {
					return nil, errWorkInput
				}

				visible = append(visible, &mcp.Tool{Name: local.Name, Description: peer.Description, InputSchema: peer.InputSchema})
			}
		}

		page.Tools = visible
		return page, nil
	}
}

func (handler *Handler) mcpTranscript(entry apikey.Entry, id string, shared bool) (string, error) {
	var turns []sessionTurn
	var err error
	if shared {
		_, turns, err = handler.snapshotTurns(entry, id)
	} else {
		err = handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
			s := index.Sessions[id]
			if s == nil || s.Owner != owner || s.Username != entry.Username {
				return false, errSessionMissing
			}
			turns = s.Conversation.Turns
			return false, nil
		})
	}
	if err != nil {
		return "", errSessionMissing
	}
	text := make([]map[string]string, 0, len(turns))
	for _, turn := range turns {
		text = append(text, map[string]string{"user": turn.User, "assistant": turn.Assistant})
	}
	data := planJSON(text)
	if len(data) > int(handler.config.MCP.MaxBytes) {
		return "", errManagedSize
	}
	return string(data), nil
}

func (handler *Handler) scopedMCP(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}
	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	ids := req.Header.Values("X-LLMGW-MCP-Grant")
	if len(ids) != 1 || !directNativeRequest(req, handler.config.Listen) || len(req.Header.Values("Mcp-Session-Id")) > 0 || len(req.Header.Values("Last-Event-ID")) > 0 {
		writeError(out, 403, "stateless native MCP grant required")
		return
	}

	g := handler.mcp.lookup(req, entry, ids[0])
	if g == nil || g.session != nil && !g.selection.Relay {
		writeError(out, 403, "MCP grant unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(handler.config.MCP.Timeout))
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()
	server := mcp.NewServer(&mcp.Implementation{Name: "llmgw", Version: "1"}, &mcp.ServerOptions{
		SetCacheable: func(_ context.Context, _ mcp.Request, cache *mcp.Cacheable) {
			*cache = mcp.Cacheable{CacheScope: "private"}
		},
	})
	s := g.selection
	if s.Relay {
		server.AddReceivingMiddleware(g.relayDiscovery)
	}

	for _, shared := range []bool{false, true} {
		kind, items := "sessions", s.Sessions
		if shared {
			kind, items = "snapshots", s.Snapshots
		}
		for _, id := range items {
			if _, err := handler.mcpTranscript(entry, id, shared); err != nil {
				continue
			}
			uri := "llmgw://" + kind + "/" + id
			server.AddResource(&mcp.Resource{Name: id, URI: uri, MIMEType: "application/json"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				text, err := handler.mcpTranscript(entry, id, shared)
				if err != nil {
					return nil, errSessionMissing
				}
				return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: text}}}, nil
			})
		}
	}

	for _, name := range s.Tools {
		if s.Relay {
			full := s.Connection + "__" + name
			server.AddTool(&mcp.Tool{Name: full, InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				result, err := g.operate(ctx, "call", mcpInput{Name: full, Arguments: r.Params.Arguments})
				if err != nil || len(planJSON(result)) > int(handler.config.MCP.MaxBytes) {
					return nil, errWorkDenied
				}
				return result.(*mcp.CallToolResult), nil
			})
			continue
		}

		tool := handler.tools.policy.Tools[name]
		schema := map[string]any{"type": "object", "required": []string{"args"}, "additionalProperties": false,
			"properties": map[string]any{"args": tool.schema(handler.tools.policy), "review": map[string]string{"type": "boolean"}, "approval": map[string]string{"type": "string"}}}
		server.AddTool(&mcp.Tool{Name: name, Description: tool.Description, InputSchema: schema}, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var in struct {
				Args     map[string]string `json:"args"`
				Review   bool              `json:"review,omitempty"`
				Approval string            `json:"approval,omitempty"`
			}
			if jsonv2.Unmarshal(r.Params.Arguments, &in, jsonv2.RejectUnknownMembers(true)) != nil {
				return nil, errWorkInput
			}
			call := managedCall{Tool: name, Args: in.Args, Agent: s.Agent, AgentRevision: handler.mcpRevision(s.Agent), Review: in.Review, Approval: in.Approval}
			result, err := handler.invokeManaged(ctx, entry, call, nil)
			if err != nil {
				return nil, errWorkDenied
			}
			data, _ := json.Marshal(result)
			if result.Ticket != nil {
				data = planJSON(result.Ticket)
			}
			if len(data) > int(handler.config.MCP.MaxBytes) {
				return nil, errManagedSize
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil
		})
	}

	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, MaxRequestBodyBytes: min(int64(handler.Runtime().RequestBytes), int64(handler.config.MCP.MaxBytes)),
	})
	transport.ServeHTTP(mcpResponse{out}, req.WithContext(ctx))
}
