package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type MCPPolicy struct {
	TTL            units.Duration           `json:"ttl"`
	Timeout        units.Duration           `json:"timeout"`
	MaxGrants      int                      `json:"max_grants"`
	MaxBytes       units.ByteSize           `json:"max_bytes"`
	Connections    map[string]MCPConnection `json:"connections,omitempty"`
	ExportTools    []string                 `json:"export_tools,omitempty"`
	ExportSessions bool                     `json:"export_sessions,omitempty"`
}

type MCPConnection struct {
	URL         string            `json:"url,omitempty"`
	BearerEnv   string            `json:"bearer_env,omitempty"`
	Account     string            `json:"account,omitempty"`
	Executable  string            `json:"executable,omitempty"`
	SHA256      string            `json:"sha256,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Users       []string          `json:"users"`
	Agents      []string          `json:"agents,omitempty"`
	Tools       []string          `json:"tools,omitempty"`
	Resources   []string          `json:"resources,omitempty"`
	Prompts     []string          `json:"prompts,omitempty"`
	Apps        map[string]string `json:"apps,omitempty"`
	Relay       bool              `json:"relay,omitempty"`
	EventSource string            `json:"event_source,omitempty"`
}

func (c Config) validateMCP() error {
	p := c.MCP
	if p == nil {
		return nil
	}

	if c.APIKeys == nil || c.ListenerAccess == nil || p.MaxBytes < 1 || p.MaxBytes > maxRequestSize ||
		p.MaxGrants < 1 || p.TTL <= 0 || p.TTL > units.Duration(time.Hour) || p.Timeout <= 0 || p.Timeout > p.TTL || p.ExportSessions && c.Sessions == nil {
		return errors.New("mcp requires authenticated access, positive limits, timeout <= ttl <= 1h and sessions for conversation export")
	}

	for _, name := range p.ExportTools {
		if c.ManagedTools == nil || c.ManagedTools.Tools[name].Module == "" || c.ManagedTools.Tools[name].Project != "" {
			return errors.New("mcp.export_tools requires registered standalone WASI tools")
		}
	}

	_, port, _ := net.SplitHostPort(c.Listen)
	for name, peer := range p.Connections {
		if !routeName.MatchString(name) || len(peer.Users) == 0 || strings.Contains(name, "__") {
			return errors.New("mcp requires named connections with explicit users")
		}

		if peer.URL == "" {
			if validatePinnedFile(peer.Executable, peer.SHA256) != nil || peer.Account != "" || peer.BearerEnv != "" {
				return errors.New("mcp stdio requires a pinned executable without HTTP credentials")
			}
		} else {
			u := oauthURL(peer.URL, port)
			if u == nil || !oauthLoopback(u) && !c.AllowRemote || peer.Executable != "" || peer.SHA256 != "" || peer.Args != nil ||
				peer.BearerEnv != "" && (!providerKeyName.MatchString(peer.BearerEnv) || peer.Account != "") {
				return errors.New("mcp HTTP requires an approved HTTPS or loopback endpoint and one credential source")
			}

			if peer.Account != "" {
				a := c.ProviderAccounts[peer.Account]
				if a.OAuth == nil || a.Protocol != "" || a.BaseURL != peer.URL {
					return errors.New("MCP OAuth requires a device account bound to the exact endpoint")
				}
			}
		}

		for _, agent := range peer.Agents {
			if _, ok := c.Agents[agent]; !ok {
				return errors.New("unknown MCP agent")
			}
		}

		for _, user := range peer.Users {
			if !apikey.ValidName(user) {
				return errors.New("invalid MCP principal")
			}
		}
		for _, tool := range peer.Tools {
			if len(name)+2+len(tool) > 128 || !mcpToolName.MatchString(tool) {
				return errors.New("invalid namespaced MCP tool")
			}
		}

		for uri, pin := range peer.Apps {
			if !strings.HasPrefix(uri, "ui://") || !runtimeDigest.MatchString(pin) || !slices.Contains(peer.Resources, uri) {
				return errors.New("MCP Apps require pinned, listed ui:// resources")
			}
		}

		if peer.EventSource != "" && (c.Sessions == nil || c.Sessions.Work == nil || c.Sessions.Work.Sources[peer.EventSource].Kind != "mcp") {
			return errors.New("MCP notification delivery requires a registered MCP event source")
		}

		for _, names := range [][]string{peer.Tools, peer.Resources, peer.Prompts, peer.Users, peer.Agents} {
			for i, n := range names {
				if strings.TrimSpace(n) == "" || slices.Contains(names[:i], n) {
					return errors.New("empty or duplicate MCP name")
				}
			}
		}
	}

	return nil
}

type mcpHub struct {
	jobs   sync.WaitGroup
	mu     sync.Mutex
	closed bool
	grants map[string]*mcpLease
}

type mcpLease struct {
	workdir   string
	id, key   string
	selection mcpSelection
	ctx       context.Context
	cancel    context.CancelFunc
	expires   time.Time
	maxBytes  int
	web       context.Context
	session   *mcp.ClientSession
	mu        sync.Mutex
	events    []string
	appReady  bool
	pending   appCallReview
}

type appCallReview struct {
	token   string
	digest  string
	expires time.Time
}

type mcpSelection struct {
	Connection string   `json:"connection,omitempty"`
	Agent      string   `json:"agent,omitempty"`
	Tools      []string `json:"tools,omitempty"`
	Resources  []string `json:"resources,omitempty"`
	Prompts    []string `json:"prompts,omitempty"`
	Sessions   []string `json:"sessions,omitempty"`
	Snapshots  []string `json:"snapshots,omitempty"`
	Relay      bool     `json:"relay,omitempty"`
	Job        string   `json:"job,omitempty"`
	App        string   `json:"app,omitempty"`
}

type mcpInput struct {
	mcpSelection
	Review    string          `json:"review,omitempty"`
	Grant     string          `json:"grant,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Approved  bool            `json:"approved,omitempty"`
}

func (hub *mcpHub) close() {
	hub.mu.Lock()
	hub.closed = true
	for _, g := range hub.grants {
		g.cancel()
	}
	hub.mu.Unlock()
	hub.jobs.Wait()
}

func (hub *mcpHub) lookup(req *http.Request, entry apikey.Entry, id string) *mcpLease {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	web, _ := req.Context().Value(webChatKey{}).(webChatGrant)
	g := hub.grants[id]
	if g == nil || g.ctx.Err() != nil || g.key != entry.ID || g.web != web.ctx || !time.Now().Before(g.expires) {
		return nil
	}

	return g
}

func (handler *Handler) mcpAllowed(entry apikey.Entry, s mcpSelection, web bool) bool {
	p := handler.config.MCP
	can := func(scope string) bool { return handler.router.permissions.allows(entry.Username, scope) }
	approved := func(items, allowed []string) bool {
		for i, item := range items {
			if !slices.Contains(allowed, item) || slices.Contains(items[:i], item) {
				return false
			}
		}
		return true
	}
	if s.Agent != "" && (!can(scopeChat) || !handler.router.agents[s.Agent].allows(entry.Username)) {
		return false
	}

	if s.Connection == "" {
		if web || !can(scopeMCPServe) || !approved(s.Tools, p.ExportTools) || len(s.Resources)+len(s.Prompts) != 0 || s.Relay || s.Job != "" || s.App != "" {
			return false
		}

		for _, name := range s.Tools {
			if handler.managedAccess(entry.Username, name, s.Agent, handler.mcpRevision(s.Agent)) != nil {
				return false
			}
		}

		if len(s.Sessions)+len(s.Snapshots) > 0 {
			if !approved(s.Sessions, s.Sessions) || !approved(s.Snapshots, s.Snapshots) {
				return false
			}
			if !p.ExportSessions || !can(scopeSessionRead) || len(s.Snapshots) > 0 && handler.shares == nil {
				return false
			}
			for _, id := range s.Sessions {
				if _, err := handler.mcpTranscript(entry, id, false); err != nil {
					return false
				}
			}
			for _, id := range s.Snapshots {
				if _, err := handler.mcpTranscript(entry, id, true); err != nil {
					return false
				}
			}
		}
		return len(s.Tools)+len(s.Sessions)+len(s.Snapshots) > 0
	}

	peer, ok := p.Connections[s.Connection]
	if !ok || !can(scopeMCPConnect) || !slices.Contains(peer.Users, entry.Username) ||
		(len(peer.Agents) > 0 || s.Agent != "") && !slices.Contains(peer.Agents, s.Agent) ||
		!approved(s.Tools, peer.Tools) || !approved(s.Prompts, peer.Prompts) || !approved(s.Resources, peer.Resources) ||
		len(s.Sessions)+len(s.Snapshots) > 0 || s.Relay && (!peer.Relay || !can(scopeMCPServe)) ||
		s.Job != "" && (peer.EventSource == "" || !can(scopeWorkEvents)) {
		return false
	}

	if web {
		return can(scopeMCPApp) && peer.Apps[s.App] != "" && slices.Equal(s.Resources, []string{s.App}) && !s.Relay && s.Job == "" && len(s.Prompts) == 0
	}
	if s.Job != "" {
		source := handler.config.Sessions.Work.Sources[peer.EventSource]
		if source.Bridge != entry.Username || source.KeyName != entry.Name {
			return false
		}
		err := handler.withSessions(entry, func(index sessionIndex, _ string, now time.Time, _ SessionPolicy) (bool, error) {
			item := index.Work[s.Job]
			if item == nil || item.Job == nil || item.Job.Trigger.Source != peer.EventSource ||
				!handler.config.allowsWork(item) || item.State != workActive || !now.Before(item.Deadline) || !index.workSession(item) {
				return false, errWorkDenied
			}

			return false, nil
		})
		if err != nil {
			return false
		}
	}

	return s.App == ""
}

func (handler *Handler) mcpRevision(name string) string {
	if name == "" {
		return ""
	}
	return handler.router.agents[name].revision()
}

type peerHTTP struct {
	base  http.RoundTripper
	url   string
	token func(context.Context) (string, error)
	limit int64
}

func (t peerHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != t.url {
		return nil, errWorkDenied
	}
	req = req.Clone(req.Context())
	if t.token != nil {
		key, err := t.token(req.Context())
		if err != nil || key == "" {
			return nil, errProviderAccount
		}
		req.Header.Set("Authorization", "Bearer "+key)
	}
	reply, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(reply.Header.Get("Content-Type"), "text/event-stream") {
		reply.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(reply.Body, t.limit+1), reply.Body}
	}
	return reply, nil
}

func (handler *Handler) connectMCP(ctx context.Context, entry apikey.Entry, g *mcpLease) (*mcp.ClientSession, error) {
	cfg := handler.policySnapshot()
	p := cfg.MCP
	peer := p.Connections[g.selection.Connection]
	var transport mcp.Transport
	if peer.URL != "" {
		rt := peerHTTP{url: peer.URL, base: &http.Transport{
			DisableKeepAlives: true, MaxResponseHeaderBytes: int64(p.MaxBytes),
			ResponseHeaderTimeout: time.Duration(p.Timeout), TLSHandshakeTimeout: time.Duration(p.Timeout),
		}, limit: int64(p.MaxBytes)}
		if peer.Account != "" {
			policy := cfg.providerPolicy()
			a := policy.accounts[peer.Account]
			if a.Owner != "" && a.Owner != entry.Username {
				return nil, errWorkDenied
			}
			rt.token = func(ctx context.Context) (string, error) {
				if policy.state(peer.Account, time.Now()) != "ready" {
					return "", errProviderAccount
				}
				return policy.vaultKey(ctx, peer.Account)
			}
		} else if peer.BearerEnv != "" {
			rt.token = func(context.Context) (string, error) { return os.Getenv(peer.BearerEnv), nil }
		}
		transport = &mcp.StreamableClientTransport{Endpoint: peer.URL, HTTPClient: &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, MaxRetries: -1, MaxEventSize: int(p.MaxBytes)}
	} else {
		if err := verifyRuntimeFile(ctx, peer.Executable, peer.SHA256, false); err != nil {
			return nil, err
		}
		cmd, err := isolatedCommand(g.ctx, peer.Executable, peer.Args)
		if err != nil {
			return nil, err
		}
		g.workdir = cmd.Dir
		transport = &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second, MaxLineLength: int(p.MaxBytes)}
	}
	notify := func(method string) {
		if g.ctx.Err() != nil {
			return
		}
		g.mu.Lock()
		if len(g.events) >= 64 {
			g.events = g.events[1:]
		}
		g.events = append(g.events, method)
		g.mu.Unlock()
		if g.selection.Job != "" {
			data := planJSON(map[string]any{"event_id": rand.Text(), "notification": map[string]string{"jsonrpc": "2.0", "method": method}})
			if _, err := handler.acceptWorkEvent(entry, g.selection.Job, peer.EventSource, data, cfg); err != nil {
				g.cancel()
			}
		}
	}
	options := &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{},
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			if len(g.selection.Tools) > 0 {
				notify("notifications/tools/list_changed")
			}
		},
		PromptListChangedHandler: func(context.Context, *mcp.PromptListChangedRequest) {
			if len(g.selection.Prompts) > 0 {
				notify("notifications/prompts/list_changed")
			}
		},
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {
			if len(g.selection.Resources) > 0 {
				notify("notifications/resources/list_changed")
			}
		},
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req.Params != nil && slices.Contains(g.selection.Resources, req.Params.URI) {
				notify("notifications/resources/updated")
			}
		},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "llmgw", Version: "1"}, options)
	return client.Connect(ctx, transport, nil)
}

func isolatedCommand(ctx context.Context, path string, args []string) (*exec.Cmd, error) {
	dir, err := os.MkdirTemp("", "llmgw-stdio-*")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir, "TMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir}
	if root := os.Getenv("SystemRoot"); root != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+root)
	}
	cmd.WaitDelay = time.Second
	return cmd, nil
}

func (handler *Handler) grantMCP(ctx context.Context, entry apikey.Entry, s mcpSelection, web webChatGrant) (*mcpLease, error) {
	hub, p := &handler.mcp, handler.config.MCP
	until := time.Now().Add(time.Duration(p.TTL))
	for _, expiry := range []time.Time{entry.Expires, web.expires} {
		if !expiry.IsZero() && expiry.Before(until) {
			until = expiry
		}
	}
	g := &mcpLease{id: rand.Text(), key: entry.ID, selection: s, expires: until, maxBytes: int(p.MaxBytes), web: web.ctx}
	g.ctx, g.cancel = context.WithDeadline(context.Background(), until)
	hub.mu.Lock()
	if hub.closed || len(hub.grants) >= p.MaxGrants {
		hub.mu.Unlock()
		g.cancel()
		return nil, errWorkFull
	}
	if hub.grants == nil {
		hub.grants = make(map[string]*mcpLease)
	}
	hub.grants[g.id] = g
	hub.jobs.Add(1)
	hub.mu.Unlock()
	if web.ctx != nil {
		stop := context.AfterFunc(web.ctx, g.cancel)
		context.AfterFunc(g.ctx, func() { stop() })
	}
	var err error
	if s.Connection != "" {
		connect, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(g.ctx, cancel)
		g.session, err = handler.connectMCP(connect, entry, g)
		stop()
		cancel()
	}
	context.AfterFunc(g.ctx, func() {
		defer hub.jobs.Done()
		if g.session != nil {
			g.session.Close()
		}
		if g.workdir != "" {
			os.RemoveAll(g.workdir)
		}
		hub.mu.Lock()
		delete(hub.grants, g.id)
		hub.mu.Unlock()
	})
	if err != nil || g.ctx.Err() != nil {
		g.cancel()
		return nil, errors.New("MCP connection failed")
	}
	if g.session != nil {
		go func() { g.session.Wait(); g.cancel() }()
	}
	return g, nil
}

// Bound selected metadata across pages, not just the final serialized reply.
type mcpDiscoveryBudget int

func (remaining *mcpDiscoveryBudget) include(item any) bool {
	data, err := json.Marshal(item)
	*remaining -= mcpDiscoveryBudget(len(data))
	return err == nil && *remaining >= 0
}

func (g *mcpLease) peerTools(ctx context.Context, remaining *mcpDiscoveryBudget) (map[string]*mcp.Tool, error) {
	tools := make(map[string]*mcp.Tool)
	s := g.selection
	if len(s.Tools) > 0 {
		for t, err := range g.session.Tools(ctx, nil) {
			if err != nil {
				return nil, err
			}
			if t == nil {
				return nil, errWorkInput
			}

			if !slices.Contains(s.Tools, t.Name) {
				continue
			}
			name := s.Connection + "__" + t.Name
			if tools[name] != nil {
				return nil, errWorkInput
			}

			t.Name = name
			if !remaining.include(t) {
				return nil, errManagedSize
			}

			tools[name] = t
		}
	}

	return tools, nil
}

func (g *mcpLease) discover(ctx context.Context) (any, error) {
	remaining := mcpDiscoveryBudget(g.maxBytes)
	tools, err := g.peerTools(ctx, &remaining)
	if err != nil {
		return nil, err
	}

	resources := make(map[string]*mcp.Resource)
	prompts := make(map[string]*mcp.Prompt)
	s := g.selection
	if len(s.Resources) > 0 {
		for r, err := range g.session.Resources(ctx, nil) {
			if err != nil {
				return nil, err
			}
			if r == nil {
				return nil, errWorkInput
			}
			if !slices.Contains(s.Resources, r.URI) {
				continue
			}
			if resources[r.URI] != nil {
				return nil, errWorkInput
			}

			if !remaining.include(r) {
				return nil, errManagedSize
			}

			resources[r.URI] = r
		}
	}
	if len(s.Prompts) > 0 {
		for p, err := range g.session.Prompts(ctx, nil) {
			if err != nil {
				return nil, err
			}
			if p == nil {
				return nil, errWorkInput
			}
			if !slices.Contains(s.Prompts, p.Name) {
				continue
			}
			if prompts[p.Name] != nil {
				return nil, errWorkInput
			}

			if !remaining.include(p) {
				return nil, errManagedSize
			}

			prompts[p.Name] = p
		}
	}
	return map[string]any{"tools": tools, "resources": resources, "prompts": prompts}, nil
}

func (g *mcpLease) operate(ctx context.Context, action string, in mcpInput) (any, error) {
	s := g.selection
	switch action {
	case "health":
		return map[string]any{"expires_at": g.expires, "connected": true}, g.session.Ping(ctx, nil)
	case "events":
		g.mu.Lock()
		defer g.mu.Unlock()
		events := g.events
		g.events = nil
		return map[string]any{"events": events}, nil
	case "discover":
		return g.discover(ctx)
	case "read", "subscribe", "unsubscribe":
		if !slices.Contains(s.Resources, in.Name) {
			return nil, errWorkDenied
		}
		switch action {
		case "subscribe":
			return struct{}{}, g.session.Subscribe(ctx, &mcp.SubscribeParams{URI: in.Name})
		case "unsubscribe":
			return struct{}{}, g.session.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: in.Name})
		}
		result, err := g.session.ReadResource(ctx, &mcp.ReadResourceParams{URI: in.Name})
		if err != nil {
			return nil, err
		}
		for _, part := range result.Contents {
			if part == nil || part.URI != in.Name {
				return nil, errWorkDenied
			}
		}
		return result, nil
	case "prompt":
		var args map[string]string
		if !slices.Contains(s.Prompts, in.Name) || len(in.Arguments) > 0 && json.Unmarshal(in.Arguments, &args) != nil {
			return nil, errWorkDenied
		}
		return g.session.GetPrompt(ctx, &mcp.GetPromptParams{Name: in.Name, Arguments: args})
	case "call":
		name, ok := strings.CutPrefix(in.Name, s.Connection+"__")
		if !ok || !slices.Contains(s.Tools, name) || len(in.Arguments) == 0 || in.Arguments[0] != '{' {
			return nil, errWorkDenied
		}
		return g.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: in.Arguments})
	}
	return nil, errWorkInput
}

func (handler *Handler) mcpRequest(out http.ResponseWriter, req *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	if !handler.beginRequest(out, req) {
		return
	}
	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	web, browser := req.Context().Value(webChatKey{}).(webChatGrant)
	cfg := handler.policySnapshot()
	p := cfg.MCP
	if !browser && !directNativeRequest(req, cfg.Listen) {
		writeError(out, 403, "native MCP request required")
		return
	}
	var in mcpInput
	if !readNativeSession(out, req, &in, min(int64(p.MaxBytes), int64(handler.Runtime().RequestBytes))) {
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(p.Timeout))
	defer cancel()
	action := req.PathValue("action")
	var result any
	var err error
	switch action {
	case "list":
		var list []any
		for _, name := range slices.Sorted(maps.Keys(p.Connections)) {
			peer := p.Connections[name]
			if !slices.Contains(peer.Users, entry.Username) || !handler.router.permissions.allows(entry.Username, scopeMCPConnect) {
				continue
			}
			if browser && len(peer.Apps) == 0 {
				continue
			}
			var agents []string
			for _, agent := range peer.Agents {
				if handler.router.permissions.allows(entry.Username, scopeChat) && handler.router.agents[agent].allows(entry.Username) {
					agents = append(agents, agent)
				}
			}
			if len(peer.Agents) > 0 && len(agents) == 0 {
				continue
			}
			item := map[string]any{"name": name, "tools": peer.Tools, "agents": agents}
			if handler.router.permissions.allows(entry.Username, scopeMCPApp) {
				item["apps"] = peer.Apps
			}
			if !browser {
				item["resources"], item["prompts"] = peer.Resources, peer.Prompts
			}
			list = append(list, item)
		}
		result = map[string]any{"connections": list}
	case "review", "grant":
		s := in.mcpSelection
		if !handler.mcpAllowed(entry, s, browser) {
			writeError(out, 403, "MCP selection denied")
			return
		}
		digest := workDigest([]any{entry.ID, s, p, handler.mcpRevision(s.Agent), browser})
		if action == "review" {
			result = map[string]any{"selection": s, "review": digest, "ttl": p.TTL}
		} else if in.Review != digest {
			writeError(out, 412, "review this exact MCP selection first")
			return
		} else {
			var grant *mcpLease
			grant, err = handler.grantMCP(ctx, entry, s, web)
			if err == nil {
				result = map[string]any{"grant": grant.id, "expires_at": grant.expires}
			}
		}
	default:
		g := handler.mcp.lookup(req, entry, in.Grant)
		if g == nil {
			writeError(out, 404, "MCP grant unavailable")
			return
		}
		if action == "revoke" {
			g.cancel()
			out.WriteHeader(http.StatusNoContent)
			return
		}
		if g.session == nil {
			writeError(out, 403, "MCP operation denied")
			return
		}
		defer context.AfterFunc(g.ctx, cancel)()
		if browser {
			result, err = g.appOperation(ctx, cfg.MCP.Connections[g.selection.Connection], action, in)
		} else {
			result, err = g.operate(ctx, action, in)
		}
	}
	switch {
	case errors.Is(err, errWorkDenied):
		writeError(out, 403, "MCP operation denied")
	case errors.Is(err, errWorkInput):
		writeError(out, 400, "invalid or conflicting MCP operation")
	case errors.Is(err, errWorkFull):
		writeError(out, 429, "MCP grant limit reached")
	case ctx.Err() != nil:
		writeError(out, 504, "MCP operation cancelled")
	case err != nil:
		writeError(out, 502, "MCP operation failed")
	default:
		data, err := json.Marshal(result)
		if err != nil || len(data) > int(p.MaxBytes) {
			writeError(out, 502, "invalid or oversized MCP result")
			return
		}
		out.Header().Set("Content-Type", "application/json")
		out.Write(data)
	}
}
