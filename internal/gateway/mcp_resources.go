package gateway

import (
	"context"
	"net/http"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func resourceMethods(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case "initialize", "notifications/initialized", "server/discover", "ping", "resources/list", "resources/templates/list", "resources/read":
			return next(ctx, method, req)
		default:
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found"}
		}
	}
}

func (tools *managedRuntime) resourceServer(username string) *mcp.Server {
	const mime = "text/plain"
	server := mcp.NewServer(&mcp.Implementation{Name: "llmgw-wasi-catalog", Version: "1"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Resources: &mcp.ResourceCapabilities{}},
		SetCacheable: func(_ context.Context, _ mcp.Request, cache *mcp.Cacheable) {
			*cache = mcp.Cacheable{CacheScope: "private"}
		},
	})
	server.AddReceivingMiddleware(resourceMethods)
	for _, name := range tools.visibleNames(username) {
		uri := "llmgw://tools/" + name
		description := tools.policy.Tools[name].Description
		resource := &mcp.Resource{URI: uri, Name: name, Description: description, MIMEType: mime}
		server.AddResource(resource, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: mime, Text: description}}}, nil
		})
	}

	return server
}

type mcpResponse struct {
	http.ResponseWriter
}

func (out mcpResponse) Unwrap() http.ResponseWriter {
	return out.ResponseWriter
}

func (out mcpResponse) WriteHeader(status int) {
	out.Header().Set("Cache-Control", "no-store")
	out.ResponseWriter.WriteHeader(status)
}

func (out mcpResponse) Write(data []byte) (int, error) {
	out.Header().Set("Cache-Control", "no-store")
	return out.ResponseWriter.Write(data)
}

func (handler *Handler) serveMCPResources(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directNativeRequest(req, listen) || len(req.Header.Values("Mcp-Session-Id")) > 0 || len(req.Header.Values("Last-Event-ID")) > 0 {
		writeError(out, http.StatusForbidden, "stateless native loopback MCP required")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return handler.tools.resourceServer(entry.Username)
	}, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true,
		MaxRequestBodyBytes: int64(handler.Runtime().RequestBytes),
	})
	transport.ServeHTTP(mcpResponse{out}, req)
}
