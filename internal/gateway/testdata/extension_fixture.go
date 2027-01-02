package main

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var edition = "first"

func main() {
	if os.Getenv("LLMGW_TEST_PRIVATE") != "" {
		os.Exit(9)
	}
	if os.Args[1] == "mcp" {
		server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
		server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if string(req.Params.Arguments) == `{"exit":true}` {
				os.Exit(0)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "stdio"}}}, nil
		})
		if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			os.Exit(3)
		}
		return
	}

	err := extension.Serve(os.Stdin, os.Stdout, 1<<20, func(req extension.Request) (json.RawMessage, error) {
		switch req.Operation {
		case "health":
			if os.Args[1] == "unhealthy" {
				return json.RawMessage("false"), nil
			}

			return json.RawMessage("true"), nil
		case "chat":
			return json.RawMessage(`{"choices":[{"message":{"role":"assistant","content":"fixture answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":2,"total_tokens":4}}`), nil
		}
		switch string(req.Input) {
		case `"version"`:
			return json.Marshal(edition + ":" + os.Args[1])
		case `"crash"`:
			os.Exit(7)
		case `"slow"`:
			time.Sleep(200 * time.Millisecond)
		}
		return req.Input, nil
	})
	if err != nil {
		os.Exit(1)
	}
}
