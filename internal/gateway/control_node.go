package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

const NodeFileLimit = 2 << 20

type NodeCall struct {
	ID      string          `json:"id,omitempty"`
	Device  string          `json:"device"`
	Command string          `json:"command,omitempty"`
	Name    string          `json:"name,omitempty"`
	Text    string          `json:"text,omitempty"`
	Data    []byte          `json:"data,omitempty"`
	Service string          `json:"service,omitempty"`
	Request json.RawMessage `json:"request,omitempty"`
}

type NodeResult struct {
	ID       string          `json:"id"`
	OK       bool            `json:"ok"`
	Data     []byte          `json:"data,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
}

func nodeScope(cmd string) string {
	switch cmd {
	case "notify":
		return scopeNodeNotify
	case "file.put", "file.get":
		return scopeNodeFiles
	case "chat", "embed":
		return scopeNodeModels
	}
	return ""
}

func (n NodeCall) Valid() bool {
	if !validDeviceID(n.Device) {
		return false
	}
	switch n.Command {
	case "notify":
		return n.Text != "" && len(n.Text) <= 1024 && strings.IndexFunc(n.Text, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 && n.Data == nil && n.Request == nil && n.Service == "" && n.Name == ""
	case "file.get", "file.put":
		return validAttachmentName(n.Name) && filepath.IsLocal(n.Name) && !strings.HasPrefix(n.Name, ".") && !strings.HasSuffix(n.Name, ".") &&
			(n.Command == "file.put") == (len(n.Data) > 0) && len(n.Data) <= NodeFileLimit && n.Request == nil && n.Text == "" && n.Service == ""
	case "chat", "embed":
		if !routeName.MatchString(n.Service) || len(n.Request) > NodeFileLimit || n.Data != nil || n.Text != "" || n.Name != "" {
			return false
		}
		if n.Command == "embed" {
			var in struct {
				Input string `json:"input"`
			}
			return codec.Decode(n.Request, &in) == nil && in.Input != ""
		}
		var in struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Model       string   `json:"model,omitempty"`
			Stream      bool     `json:"stream,omitempty"`
			Store       bool     `json:"store,omitempty"`
			MaxTokens   int      `json:"max_tokens,omitempty"`
			Completion  int      `json:"max_completion_tokens,omitempty"`
			Temperature *float64 `json:"temperature,omitempty"`
			TopP        *float64 `json:"top_p,omitempty"`
			Effort      string   `json:"reasoning_effort,omitempty"`
		}
		if codec.Decode(n.Request, &in) != nil || in.Store || in.Stream || len(in.Messages) == 0 {
			return false
		}
		for _, m := range in.Messages {
			if !slices.Contains([]string{"user", "system", "assistant", "developer"}, m.Role) || m.Content == "" {
				return false
			}
		}
		return true
	}
	return false
}

func (c Config) validateNodeModels(p *ControlPolicy) error {
	for name, route := range p.NodeModels {
		m := c.Model(name)
		if c.ListenerAccess == nil || !c.AllowRemote || !slices.Contains(p.NodeCommands, "chat") || m == nil || !m.Remote || m.BaseURL != "https://node.invalid" ||
			m.Protocol != "" || m.KeyEnv != "" || m.Account != "" || m.Vision || !m.DisableChatTools || !slices.Equal(m.APIs, []string{ChatAPI}) ||
			!validDeviceID(route.Device) || !routeName.MatchString(route.Service) || len(route.Users) == 0 {
			return errors.New("invalid paired text model registration")
		}
		for _, user := range route.Users {
			scopes := c.ListenerAccess.effectiveScopes(user)
			if !slices.Contains(scopes, scopeNodeModels) || !slices.Contains(scopes, scopeChat) {
				return errors.New("node users require nodes:models and chat")
			}
		}
		count := 0
		for _, group := range c.Pools {
			for _, member := range group.Members {
				if member.Model != name {
					continue
				}
				if len(group.Members) != 1 || group.Name == classifierPool || group.Name == plannerPool || group.Name == exceptionalPool {
					return errors.New("node model requires a dedicated ordinary text pool")
				}
				count++
			}
		}
		if count != 1 {
			return errors.New("node model requires exactly one dedicated pool")
		}
	}
	return nil
}

func (p *controlPeer) nodeMessage(r ControlRequest) bool {
	hub := p.hub
	hub.mu.Lock()
	defer hub.mu.Unlock()
	switch r.Method {
	case "node.permissions":
		var update struct {
			Commands []string `json:"commands"`
		}
		if codec.Decode(r.Params, &update) != nil {
			return false
		}
		for i, c := range update.Commands {
			if !slices.Contains(p.commands, c) || slices.Contains(update.Commands[:i], c) {
				return false
			}
		}
		p.commands = update.Commands
		for id, ch := range p.pending {
			delete(p.pending, id)
			close(ch)
		}
	case "node.result":
		var result NodeResult
		if codec.Decode(r.Params, &result) != nil || result.ID != r.ID {
			return false
		}
		if ch := p.pending[r.ID]; ch != nil {
			delete(p.pending, r.ID)
			ch <- result
		}
	default:
		return false
	}
	return true
}

func (hub *controlHub) invoke(ctx context.Context, entry apikey.Entry, input NodeCall, routed bool) (NodeResult, error) {
	var empty NodeResult
	scope := nodeScope(input.Command)
	if scope == "" || !input.Valid() || !hub.handler.router.permissions.allows(entry.Username, scope) {
		return empty, errDevice
	}
	if scope == scopeNodeModels && !routed && hub.handler.router.permissions[entry.Username].admit(time.Now()) > 0 {
		return empty, errors.New("model request limit reached")
	}
	hub.mu.Lock()
	peer := hub.peers[input.Device]
	hub.mu.Unlock()
	if peer == nil || peer.device.Role != "node" || peer.check("") != nil {
		return empty, errDevice
	}
	if !routed {
		err := hub.handler.router.options.Keys.WithOwner(entry, func(owner string) error {
			if owner != peer.device.Owner || entry.Username != peer.device.Key.Username {
				return errDevice
			}
			return nil
		})
		if err != nil {
			return empty, errDevice
		}
	}
	input.ID = rand.Text()
	hub.mu.Lock()
	if !slices.Contains(peer.commands, input.Command) || len(peer.pending) >= 4 || peer.ctx.Err() != nil {
		hub.mu.Unlock()
		return empty, errDevice
	}
	ch := make(chan NodeResult, 1)
	peer.pending[input.ID] = ch
	hub.mu.Unlock()
	defer func() {
		hub.mu.Lock()
		delete(peer.pending, input.ID)
		hub.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(hub.handler.Runtime().RequestTimeout))
	defer cancel()
	if ctx.Err() != nil || !peer.event("node.invoke", input) {
		return empty, errDevice
	}
	select {
	case result, ok := <-ch:
		if !ok || !result.OK || ctx.Err() != nil || peer.check("") != nil || len(result.Data) > NodeFileLimit || len(result.Response) > NodeFileLimit {
			return empty, errDevice
		}
		if input.Command != "file.get" && result.Data != nil || scope != scopeNodeModels && result.Response != nil {
			return empty, errDevice
		}
		if scope == scopeNodeModels {
			if err := validateNodeResult(input.Command, result.Response); err != nil {
				return empty, err
			}
		}
		return result, nil
	case <-peer.ctx.Done():
		return empty, errDevice
	case <-ctx.Done():
		peer.event("node.cancel", map[string]string{"id": input.ID})
		return empty, ctx.Err()
	}
}

func validateNodeResult(command string, data []byte) error {
	if command == "chat" {
		if _, status := sessionChatAnswer(data, 200); status != 200 {
			return errors.New("invalid node reply")
		}
	} else {
		var reply struct {
			Data []struct{ Embedding []float64 }
		}
		if json.Unmarshal(data, &reply) != nil || len(reply.Data) != 1 || len(reply.Data[0].Embedding) == 0 {
			return errors.New("invalid embedding")
		}
	}
	return nil
}

func (target Endpoint) nodeChat(ctx context.Context, api string, data []byte) (*http.Response, error) {
	if device, ok := ctx.Value(pairedKey{}).(pairedDevice); ok && !device.allows(scopeNodeModels) {
		return nil, errDevice
	}
	entry, _ := ctx.Value(identityKey{}).(apikey.Entry)
	route := target.node.policy.NodeModels[target.Name]
	if api != ChatAPI || !slices.Contains(route.Users, entry.Username) {
		return nil, errDevice
	}
	if err := target.beginRequest(); err != nil {
		return nil, err
	}
	reply, err := target.node.invoke(ctx, entry, NodeCall{Device: route.Device, Service: route.Service, Command: "chat", Request: data}, true)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, ContentLength: int64(len(reply.Response)), Body: io.NopCloser(bytes.NewReader(reply.Response))}, nil
}
