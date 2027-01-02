package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

type ControlRequest struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type pairedKey struct{}

func (r ControlRequest) Binding() string { return workDigest(r) }

type controlPeer struct {
	hub      *controlHub
	device   pairedDevice
	commands []string
	ctx      context.Context
	cancel   context.CancelFunc
	conn     *websocket.Conn
	sendMu   sync.Mutex
	pending  map[string]chan NodeResult
	seq      int
}

func controlJSON(out http.ResponseWriter, data any) {
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(out).Encode(data); err != nil {
		return
	}
}

func (h *Handler) Control(profiles *Profiles) http.Handler {
	hub := h.config.control
	if hub == nil {
		return http.NotFoundHandler()
	}
	return http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values("Origin")) != 0 || r.Header.Get("Sec-Fetch-Site") != "" ||
			hub.policy.Certificate != "" && r.TLS == nil {
			http.Error(out, "direct control required", 403)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/.well-known/llmgw" {
			controlJSON(out, map[string]any{"protocol": 1, "tls": hub.policy.Certificate != "", "service": hub.policy.Discovery})
			return
		}
		if !h.beginRequest(out, r) {
			return
		}
		defer h.finishRequest()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		done := make(chan struct{})
		hub.mu.Lock()
		if hub.closed || len(hub.connections) >= hub.policy.MaxConnections {
			hub.mu.Unlock()
			http.Error(out, "unavailable", 503)
			return
		}
		hub.connections[done] = cancel
		hub.mu.Unlock()
		defer func() {
			hub.mu.Lock()
			delete(hub.connections, done)
			close(done)
			hub.mu.Unlock()
		}()
		if r.Method == "POST" && hub.policy.AdminHTTP {
			hub.adminHTTP(out, r.WithContext(ctx), profiles)
			return
		}
		if r.Method != "GET" || r.URL.Path != "/" {
			http.NotFound(out, r)
			return
		}
		conn, err := websocket.Accept(out, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(16384)
		peer := &controlPeer{hub: hub, ctx: ctx, cancel: cancel, conn: conn, pending: make(map[string]chan NodeResult)}
		peer.run(profiles)
	})
}

func (p *controlPeer) write(frame any) bool {
	data := planJSON(frame)
	if len(data) > controlFrameBytes {
		p.cancel()
		return false
	}
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	if err := p.conn.Write(ctx, websocket.MessageText, data); err != nil {
		p.cancel()
		return false
	}
	return true
}

func (p *controlPeer) event(name string, data any) bool {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	p.seq++
	return p.write(map[string]any{"type": "event", "event": name, "payload": data, "seq": p.seq})
}

var (
	controlID           = regexp.MustCompile(`^(?:[0-9]{1,12}:)?[A-Za-z0-9][A-Za-z0-9_.@-]{0,63}$`)
	errDuplicateControl = errors.New("duplicate request; refresh snapshot")
)

func controlResponse(id string, data any, err error) any {
	if err != nil {
		var status *dailyError
		if !errors.As(err, &status) && !errors.Is(err, errDuplicateControl) {
			err = errDevice
		}
		return map[string]any{"type": "res", "id": id, "ok": false, "error": map[string]string{"code": "INVALID_REQUEST", "message": err.Error()}}
	}
	return map[string]any{"type": "res", "id": id, "ok": true, "payload": data}
}

func (p *controlPeer) read(ctx context.Context) (ControlRequest, error) {
	var r ControlRequest
	kind, data, err := p.conn.Read(ctx)
	if err != nil || kind != websocket.MessageText || codec.Decode(data, &r) != nil || r.Type != "req" || !controlID.MatchString(r.ID) || r.Method == "" {
		return r, errDevice
	}
	if r.Params == nil {
		r.Params = json.RawMessage(`{}`)
	}
	return r, nil
}

func (p *controlPeer) check(id string) error {
	d := p.device
	return p.hub.handler.withSessionContext(p.ctx, d.Key, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if d.match(index, owner) != nil || p.ctx.Err() != nil {
			return false, errDevice
		}
		if id == "" {
			return false, nil
		}
		record := index.Devices[d.ID]
		if slices.Contains(record.Receipts, id) {
			return false, errDuplicateControl
		}
		record.Receipts = append(record.Receipts, id)
		if len(record.Receipts) > controlHistory {
			record.Receipts = record.Receipts[1:]
		}
		return true, nil
	})
}

func (p *controlPeer) run(profiles *Profiles) {
	hub := p.hub
	nonce := rand.Text()
	if !p.event("connect.challenge", map[string]any{"nonce": nonce, "ts": time.Now().UnixMilli()}) {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	defer cancel()
	r, err := p.read(ctx)
	var connect ControlConnect
	if err != nil || r.Method != "connect" || codec.Decode(r.Params, &connect) != nil {
		p.write(controlResponse(r.ID, nil, errDevice))
		return
	}
	d, err := hub.authenticate(ctx, connect, nonce, "")
	if err != nil {
		p.write(controlResponse(r.ID, nil, errDevice))
		return
	}
	p.device = d
	p.commands = slices.Clone(d.Commands)
	hub.mu.Lock()
	if old := hub.peers[d.ID]; old != nil {
		old.cancel()
	}
	hub.peers[d.ID] = p
	hub.mu.Unlock()
	defer func() {
		hub.mu.Lock()
		if hub.peers[d.ID] == p {
			delete(hub.peers, d.ID)
		}
		hub.mu.Unlock()
	}()
	if p.check("") != nil {
		return
	}
	p.conn.SetReadLimit(controlFrameBytes)
	events := []string{"tick"}
	if d.Role == "node" {
		events = append(events, "node.invoke", "node.cancel")
	}
	if d.Role == "client" || d.Role == "admin" {
		events = append(events, "snapshot.changed")
	}
	hello := map[string]any{
		"type": "hello-ok", "protocol": connect.Max, "server": map[string]string{"version": "llmgw/1", "connId": rand.Text()},
		"features": map[string]any{"methods": p.methods(), "events": events},
		"auth":     map[string]any{"role": d.Role, "scopes": d.Scopes},
		"snapshot": p.snapshot(), "policy": map[string]any{"maxPayload": controlFrameBytes, "maxBufferedBytes": controlFrameBytes, "tickIntervalMs": controlTick.Milliseconds()},
	}
	if !p.write(controlResponse(r.ID, hello, nil)) {
		return
	}
	var workers sync.WaitGroup
	defer func() { p.cancel(); workers.Wait() }()
	workers.Go(func() {
		ticker := time.NewTicker(controlTick)
		defer ticker.Stop()
		previous := ""
		for {
			select {
			case <-p.ctx.Done():
				return
			case now := <-ticker.C:
				if p.check("") != nil || !p.event("tick", map[string]any{"ts": now.UnixMilli()}) {
					p.cancel()
					return
				}
				if d.Role == "client" || d.Role == "admin" {
					version := workDigest(p.snapshot())
					if version != previous {
						p.event("snapshot.changed", map[string]string{"cursor": version})
						previous = version
					}
				}
			}
		}
	})
	slots := make(chan struct{}, 4)
	for {
		req, err := p.read(p.ctx)
		if err != nil {
			return
		}
		if d.Role == "node" {
			if p.check("") != nil || !p.nodeMessage(req) {
				return
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			return
		}
		workers.Go(func() {
			defer func() { <-slots }()
			result, err := p.call(req, profiles)
			if req.Method == "config.reload" && err == nil {
				// The accepted reload canceled all control contexts, including this requester.
				replyCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := p.conn.Write(replyCtx, websocket.MessageText, planJSON(controlResponse(req.ID, result, nil))); err != nil {
					p.cancel()
				}
				return
			}
			if p.check("") != nil {
				p.cancel()
				return
			}
			p.write(controlResponse(req.ID, result, err))
		})
	}
}

func (p *controlPeer) snapshot() any {
	d, hub := p.device, p.hub
	if d.Role == "operator" {
		return map[string]any{"presence": []any{}, "health": map[string]bool{"ok": true}, "stateVersion": map[string]int{"presence": 1, "health": 1}, "uptimeMs": time.Since(hub.start).Milliseconds()}
	}
	var value any
	err := hub.handler.withSessionContext(p.ctx, d.Key, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if d.match(index, owner) != nil {
			return false, errDevice
		}
		state := map[string]any{"presence": hub.devices(index, owner, d.Key.Username, d.Role == "admin")}
		if d.Role == "node" {
			state = map[string]any{"id": d.ID}
		} else if d.allows(scopeSessionRead) {
			state["sessions"] = index.list(owner, d.Key.Username, "")
			tasks := map[string]any{}
			for id, s := range index.Sessions {
				if s.Owner == owner && s.Username == d.Key.Username && s.Receipt != nil {
					tasks[id] = s.Receipt.metadata()
				}
			}
			state["tasks"] = tasks
		}
		value = state
		return false, nil
	})
	if err != nil {
		p.cancel()
		return nil
	}
	return value
}

func (p *controlPeer) methods() []string {
	d := p.device
	switch d.Role {
	case "operator":
		return []string{"health", "system-presence"}
	case "node":
		return []string{"node.result", "node.permissions"}
	case "admin":
		names := []string{"health", "snapshot", "usage.get", "config.get", "devices.list", "devices.revoke"}
		if d.allows(scopeControlReload) {
			names = append(names, "config.reload")
		}
		return names
	}
	names := []string{"health", "snapshot"}
	if d.allows(scopeModels) {
		names = append(names, "models.list")
	}
	if d.allows(scopeSessionRead, scopeDaily) && p.hub.handler.config.Sessions.Daily != nil {
		names = append(names, p.hub.handler.dailyMethods(d.allows)...)
	}
	for _, command := range p.hub.policy.NodeCommands {
		if d.allows(nodeScope(command)) {
			names = append(names, "node."+command)
		}
	}
	slices.Sort(names)
	return names
}

func (p *controlPeer) call(r ControlRequest, profiles *Profiles) (any, error) {
	if !slices.Contains(p.methods(), r.Method) {
		return nil, errDevice
	}
	h, d := p.hub.handler, p.device
	if h.router.permissions[d.Key.Username].admitPrincipal(time.Now()) > 0 {
		status := dailyError(429)
		return nil, &status
	}
	mutating := strings.HasPrefix(r.Method, "node.") || slices.Contains([]string{"devices.revoke", "config.reload", "sessions.create", "sessions.send", "sessions.stop", "sessions.steer", "sessions.share", "sessions.unshare", "sessions.fork", "draft.save", "draft.delete", "approvals.decide"}, r.Method)
	id := ""
	if mutating {
		id = r.ID
	}
	if err := p.check(id); err != nil {
		return nil, err
	}
	switch r.Method {
	case "health":
		return map[string]bool{"ok": true}, nil
	case "system-presence":
		return []any{}, nil
	case "snapshot", "devices.list":
		return p.snapshot(), nil
	case "config.get":
		status := h.Status()
		return map[string]any{"change": status.Change, "revision": status.Change.Revision, "models": len(status.Models), "pools": len(status.Pools), "tls": p.hub.policy.Certificate != "", "max_devices": p.hub.policy.MaxDevices}, nil
	case "usage.get":
		s := h.Status()
		return map[string]any{"completed": s.Completed, "failed": s.Failed, "input_tokens": s.InputTokens, "output_tokens": s.OutputTokens, "media": s.Media}, nil
	case "models.list":
		var names []string
		for _, m := range h.Status().Models {
			if !m.Disabled {
				names = append(names, m.Name)
			}
		}
		return names, nil
	case "config.reload":
		var in struct {
			Revision string `json:"revision"`
			Reviewed bool   `json:"reviewed"`
		}
		if profiles == nil || codec.Decode(r.Params, &in) != nil || !in.Reviewed || in.Revision == "" || profiles.Request(in.Revision) != nil {
			return nil, errors.New("review a pending local profile revision first")
		}
		return map[string]bool{"requested": true}, nil
	case "devices.revoke":
		var in struct {
			ID string `json:"id"`
		}
		if codec.Decode(r.Params, &in) != nil || !validDeviceID(in.ID) || in.ID == d.ID {
			return nil, errDevice
		}
		err := h.withSessionContext(p.ctx, d.Key, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
			if d.match(index, owner) != nil || index.Devices[in.ID] == nil {
				return false, errDevice
			}
			delete(index.Devices, in.ID)
			return true, nil
		})
		if err != nil {
			return nil, errDevice
		}
		p.hub.disconnect(in.ID)
		return in, nil
	}
	if command, ok := strings.CutPrefix(r.Method, "node."); ok {
		var input NodeCall
		if codec.Decode(r.Params, &input) != nil {
			return nil, errDevice
		}
		input.Command = command
		return p.hub.invoke(p.ctx, d.Key, input, false)
	}
	var input DailyRequest
	if codec.Decode(r.Params, &input) != nil {
		return nil, errDevice
	}
	ctx := context.WithValue(p.ctx, identityKey{}, d.Key)
	ctx = context.WithValue(ctx, pairedKey{}, d)
	return h.daily(ctx, d.Key, d.allows, r.Method, input)
}

func (hub *controlHub) adminHTTP(out http.ResponseWriter, r *http.Request, profiles *Profiles) {
	if r.URL.Path == "/challenge" {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		now := time.Now()
		maps.DeleteFunc(hub.nonces, func(_ string, deadline time.Time) bool { return !deadline.After(now) })
		if len(hub.nonces) >= 128 {
			http.Error(out, "busy", 429)
			return
		}
		nonce := rand.Text()
		hub.nonces[nonce] = now.Add(time.Minute)
		controlJSON(out, map[string]string{"nonce": nonce})
		return
	}
	var body struct {
		Connect ControlConnect `json:"connect"`
		Request ControlRequest `json:"request"`
	}
	if r.URL.Path != "/rpc" {
		http.NotFound(out, r)
		return
	}
	if !readNativeSession(out, r, &body, 32768) {
		return
	}
	c, req := body.Connect, body.Request
	hub.mu.Lock()
	expires := hub.nonces[c.Device.Nonce]
	delete(hub.nonces, c.Device.Nonce)
	hub.mu.Unlock()
	if c.Role != "admin" || c.Auth.Token != "" || !expires.After(time.Now()) || !apikey.ValidName(req.ID) || req.Type != "req" {
		http.Error(out, "denied", 403)
		return
	}
	device, err := hub.authenticate(r.Context(), c, c.Device.Nonce, req.Binding())
	if err != nil {
		http.Error(out, "denied", 403)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	p := controlPeer{device: device, hub: hub, ctx: ctx, cancel: cancel}
	result, err := p.call(req, profiles)
	controlJSON(out, controlResponse(req.ID, result, err))
}
