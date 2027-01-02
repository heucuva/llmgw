package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	controlHistory    = 128
	controlFrameBytes = 4 << 20
	controlTick       = 2 * time.Second
)

var errDevice = errors.New("device authorization denied")

type ControlPolicy struct {
	Listen         string               `json:"listen"`
	Certificate    string               `json:"certificate,omitempty"`
	PrivateKey     string               `json:"private_key,omitempty"`
	MaxDevices     int                  `json:"max_devices"`
	MaxConnections int                  `json:"max_connections"`
	InviteTTL      units.Duration       `json:"invite_ttl"`
	AdminHTTP      bool                 `json:"admin_http,omitempty"`
	Discovery      string               `json:"discovery,omitempty"`
	OpenClaw       bool                 `json:"openclaw,omitempty"`
	NodeCommands   []string             `json:"node_commands,omitempty"`
	NodeModels     map[string]NodeRoute `json:"node_models,omitempty"`
}

type NodeRoute struct {
	Device  string   `json:"device"`
	Service string   `json:"service"`
	Users   []string `json:"users"`
}

type DailyPolicy struct {
	Offline bool `json:"offline_drafts,omitempty"`
	Widgets bool `json:"interactive_widgets,omitempty"`
}

func (c Config) validateControl() error {
	p := c.Sessions.Control
	if p == nil {
		return nil
	}
	addr, err := netip.ParseAddrPort(p.Listen)
	if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" || addr.Addr().IsUnspecified() || addr.Addr().IsMulticast() ||
		p.Listen == c.Listen || c.Sessions.WebChat != nil && p.Listen == c.Sessions.WebChat.Listen ||
		p.MaxDevices < 1 || p.MaxDevices > 1024 || p.MaxConnections < 1 || p.MaxConnections > p.MaxDevices ||
		p.InviteTTL <= 0 || time.Duration(p.InviteTTL) > 15*time.Minute {
		return errors.New("sessions.control requires a separate numeric bind, bounded devices, connections and invite_ttl up to 15m")
	}

	if !addr.Addr().IsLoopback() || p.Certificate != "" || p.PrivateKey != "" {
		if ValidateLocalPath(p.Certificate) != nil || ValidateLocalPath(p.PrivateKey) != nil || p.Certificate == p.PrivateKey {
			return errors.New("control TLS requires separate absolute certificate and private_key files")
		}
	}

	if p.Discovery != "" && (!routeName.MatchString(p.Discovery) || len(p.Discovery) > 48 || !addr.Addr().Is4() || addr.Addr().IsLoopback()) {
		return errors.New("control discovery requires an IPv4 LAN bind and a short service name")
	}
	for i, name := range p.NodeCommands {
		if nodeScope(name) == "" || slices.Contains(p.NodeCommands[:i], name) {
			return errors.New("invalid node command")
		}
	}
	return c.validateNodeModels(p)
}

type DeviceInvite struct {
	Role     string   `json:"role"`
	Scopes   []string `json:"scopes"`
	Commands []string `json:"commands,omitempty"`
}

type pairedDevice struct {
	DeviceInvite
	ID       string       `json:"id"`
	Key      apikey.Entry `json:"key"`
	Owner    string       `json:"owner"`
	Bound    string       `json:"bound"`
	Created  time.Time    `json:"created"`
	Receipts []string     `json:"receipts,omitempty"`
}

type invitation struct {
	device  pairedDevice
	expires time.Time
}

type controlHub struct {
	policy      ControlPolicy
	handler     *Handler
	mu          sync.Mutex
	invites     map[string]invitation
	nonces      map[string]time.Time
	peers       map[string]*controlPeer
	connections map[chan struct{}]context.CancelFunc
	start       time.Time
	closed      bool
}

func newControlHub(p ControlPolicy) *controlHub {
	return &controlHub{policy: p, invites: make(map[string]invitation), nonces: make(map[string]time.Time), peers: make(map[string]*controlPeer),
		connections: make(map[chan struct{}]context.CancelFunc), start: time.Now()}
}

func (hub *controlHub) disconnect(id string) {
	if id != "" {
		h := hub.handler
		h.mu.Lock()
		for _, flight := range h.turns {
			if device, ok := flight.ctx.Value(pairedKey{}).(pairedDevice); ok && device.ID == id {
				flight.cancel()
			}
		}
		h.mu.Unlock()
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if id == "" {
		clear(hub.invites)
		clear(hub.nonces)
		for _, cancel := range hub.connections {
			cancel()
		}
	} else if peer := hub.peers[id]; peer != nil {
		peer.cancel()
	}
}

func (hub *controlHub) stop() {
	if hub == nil {
		return
	}
	hub.mu.Lock()
	hub.closed = true
	live := maps.Clone(hub.connections)
	hub.mu.Unlock()
	hub.disconnect("")
	for done := range live {
		<-done
	}
}

func (hub *controlHub) binding() string {
	policy := hub.policy
	// The device ID is needed to configure a route *after* enrollment.
	policy.NodeModels = nil
	return workDigest(policy)
}

func (hub *controlHub) permitted(d pairedDevice) bool {
	user := d.Key.Username
	can := func(scope string) bool { return hub.handler.router.permissions.allows(user, scope) }
	if !can(scopeControlPair) || d.Bound != hub.binding() || len(d.Scopes) == 0 {
		return false
	}
	switch d.Role {
	case "client":
		if !slices.Contains(d.Scopes, scopeControlRead) {
			return false
		}
	case "operator":
		return hub.policy.OpenClaw && slices.Equal(d.Scopes, []string{"operator.read"}) && len(d.Commands) == 0 && can(scopeControlRead)
	case "admin":
		if !slices.Contains(d.Scopes, scopeControlAdmin) {
			return false
		}
	case "node":
		if !slices.Contains(d.Scopes, scopeNodeHost) || len(d.Commands) == 0 {
			return false
		}
	default:
		return false
	}
	for i, s := range d.Scopes {
		if !can(s) || slices.Contains(d.Scopes[:i], s) {
			return false
		}
		switch s {
		case scopeControlAdmin, scopeControlReload:
			if d.Role != "admin" {
				return false
			}
		case scopeNodeHost:
			if d.Role != "node" {
				return false
			}
		case scopeNodeNotify, scopeNodeFiles, scopeNodeModels:
			if d.Role == "admin" {
				return false
			}
		case scopePair, scopeFileRoute:
			if d.Role != "client" {
				return false
			}
		case scopeControlRead, scopeDaily, scopeChat, scopeSessionRead, scopeSessionWrite, scopeSessionDetach, scopeSessionLive, scopeSessionSteer, scopeSessionQueue, scopeSessionShare, scopeSessionLink, scopeApprove, scopeModels, scopeReminderRead, scopeWorkRead, scopeAttachmentRead:
			if d.Role != "client" {
				return false
			}
		default:
			return false
		}
	}
	for i, c := range d.Commands {
		if d.Role != "node" || !slices.Contains(hub.policy.NodeCommands, c) || !slices.Contains(d.Scopes, nodeScope(c)) || slices.Contains(d.Commands[:i], c) {
			return false
		}
	}
	return true
}

func (h *Handler) localControl(out http.ResponseWriter, req *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	if !h.nativeSession(req) {
		writeError(out, 403, "direct local pairing required")
		return
	}
	if !h.beginRequest(out, req) {
		return
	}
	defer h.finishRequest()
	var input struct {
		DeviceInvite
		ID string `json:"id,omitempty"`
	}
	if !readNativeSession(out, req, &input, 8192) {
		return
	}
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	hub := h.config.control
	var result any
	action := req.PathValue("action")
	err := h.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		switch action {
		case "invite":
			d := pairedDevice{Key: entry, Owner: owner, DeviceInvite: input.DeviceInvite, Bound: hub.binding()}
			if !hub.permitted(d) || len(index.Devices) >= hub.policy.MaxDevices {
				return false, errDevice
			}
			hub.mu.Lock()
			defer hub.mu.Unlock()
			maps.DeleteFunc(hub.invites, func(_ string, i invitation) bool { return !now.Before(i.expires) })
			if len(hub.invites) >= hub.policy.MaxDevices || hub.closed {
				return false, errDevice
			}
			token := rand.Text()
			expires := now.Add(time.Duration(hub.policy.InviteTTL))
			hub.invites[workDigest(token)] = invitation{d, expires}
			result = map[string]any{"invite": token, "expires": expires, "role": d.Role, "scopes": d.Scopes, "commands": d.Commands}
		case "devices":
			result = hub.devices(index, owner, entry.Username, h.router.permissions.allows(entry.Username, scopeControlAdmin))
		case "revoke":
			d := index.Devices[input.ID]
			if d == nil || (d.Owner != owner || d.Key.Username != entry.Username) && !h.router.permissions.allows(entry.Username, scopeControlAdmin) {
				return false, errDevice
			}
			delete(index.Devices, input.ID)
			result = map[string]string{"revoked": input.ID}
			return true, nil
		default:
			return false, errDevice
		}
		return false, nil
	})
	if err != nil {
		writeError(out, 403, "pairing operation denied")
		return
	}
	if action == "revoke" {
		hub.disconnect(input.ID)
	}
	controlJSON(out, result)
}

func (hub *controlHub) devices(index sessionIndex, owner, user string, admin bool) []any {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	rows := []any{}
	for _, id := range slices.Sorted(maps.Keys(index.Devices)) {
		d := index.Devices[id]
		if !admin && (d.Owner != owner || d.Key.Username != user) {
			continue
		}
		row := map[string]any{"id": d.ID, "role": d.Role, "scopes": d.Scopes, "created": d.Created, "online": false}
		if peer := hub.peers[d.ID]; peer != nil && peer.ctx.Err() == nil {
			row["online"] = true
			row["commands"] = slices.Clone(peer.commands)
			if d.Role == "node" {
				row["available"] = 4 - len(peer.pending)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

type DeviceProof struct {
	ID        string `json:"id"`
	PublicKey string `json:"publicKey"`
	Signature string `json:"signature"`
	SignedAt  int64  `json:"signedAt"`
	Nonce     string `json:"nonce"`
}

type ControlConnect struct {
	Min    int `json:"minProtocol"`
	Max    int `json:"maxProtocol"`
	Client struct {
		ID       string `json:"id"`
		Mode     string `json:"mode"`
		Platform string `json:"platform"`
		Family   string `json:"deviceFamily,omitempty"`
		Version  string `json:"version"`
	} `json:"client"`
	Auth struct {
		Token string `json:"token,omitempty"`
	} `json:"auth"`
	Device DeviceProof `json:"device"`
	DeviceInvite
	Caps      []string `json:"caps,omitempty"`
	Locale    string   `json:"locale,omitempty"`
	UserAgent string   `json:"userAgent,omitempty"`
}

func (c ControlConnect) payload(binding string) string {
	fields := []string{"v3", c.Device.ID, c.Client.ID, c.Client.Mode, c.Role, strings.Join(c.Scopes, ","), strconv.FormatInt(c.Device.SignedAt, 10), c.Auth.Token, c.Device.Nonce, strings.ToLower(strings.TrimSpace(c.Client.Platform)), strings.ToLower(strings.TrimSpace(c.Client.Family))}
	if c.Role != "operator" {
		fields = append(fields, workDigest([]any{c.Min, c.Max, c.Commands, binding}))
	}
	return strings.Join(fields, "|")
}

func (c *ControlConnect) Sign(key ed25519.PrivateKey, nonce, binding string) {
	pub := key.Public().(ed25519.PublicKey)
	c.Device = DeviceProof{ID: fmt.Sprintf("%x", sha256.Sum256(pub)), PublicKey: base64.RawURLEncoding.EncodeToString(pub), Nonce: nonce, SignedAt: time.Now().UnixMilli()}
	c.Device.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(c.payload(binding))))
}

func (hub *controlHub) authenticate(ctx context.Context, c ControlConnect, nonce, binding string) (pairedDevice, error) {
	proof := c.Device
	pub, err := base64.RawURLEncoding.DecodeString(proof.PublicKey)
	sig, bad := base64.RawURLEncoding.DecodeString(proof.Signature)
	version := 1
	if c.Role == "operator" {
		version = 4
	}
	age := time.Since(time.UnixMilli(proof.SignedAt))
	if err != nil || bad != nil || len(pub) != ed25519.PublicKeySize || fmt.Sprintf("%x", sha256.Sum256(pub)) != proof.ID ||
		c.Min != version || c.Max != version || nonce == "" || nonce != proof.Nonce || age > time.Minute || age < -time.Minute ||
		len(c.Caps) != 0 || strings.ContainsAny(c.Client.ID+c.Client.Mode+c.Client.Platform+c.Client.Family+c.Auth.Token, "|") ||
		!ed25519.Verify(pub, []byte(c.payload(binding)), sig) {
		return pairedDevice{}, errDevice
	}

	var device pairedDevice
	h := hub.handler
	enroll := c.Auth.Token != ""
	if enroll {
		digest := workDigest(c.Auth.Token)
		hub.mu.Lock()
		inv, ok := hub.invites[digest]
		if ok {
			delete(hub.invites, digest)
		}
		hub.mu.Unlock()
		if !ok || !time.Now().Before(inv.expires) {
			return device, errDevice
		}
		device = inv.device
		device.ID, device.Created = proof.ID, time.Now().UTC()
	} else {
		err = h.config.Sessions.access(h.router.options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
			d := index.Devices[proof.ID]
			if d == nil {
				return false, errDevice
			}
			device = *d
			return false, nil
		})
		if err != nil {
			return device, errDevice
		}
	}

	if device.Role != c.Role || !slices.Equal(device.Scopes, c.Scopes) || !slices.Equal(device.Commands, c.Commands) || !hub.permitted(device) {
		return device, errDevice
	}
	err = h.withSessionContext(ctx, device.Key, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if owner != device.Owner || ctx.Err() != nil {
			return false, errDevice
		}
		if enroll {
			if index.Devices[device.ID] != nil || len(index.Devices) >= hub.policy.MaxDevices {
				return false, errDevice
			}
			index.Devices[device.ID] = &device
			return true, nil
		}
		return false, device.match(index, owner)
	})
	return device, err
}

func (d pairedDevice) match(index sessionIndex, owner string) error {
	current := index.Devices[d.ID]
	if d.Owner != owner || current == nil || !current.Created.Equal(d.Created) || current.Bound != d.Bound || current.Key.ID != d.Key.ID {
		return errDevice
	}
	return nil
}

func (d pairedDevice) enrollment() string {
	d.Receipts = nil
	return workDigest(d)
}

func (d pairedDevice) allows(scopes ...string) bool {
	for _, scope := range scopes {
		if !slices.Contains(d.Scopes, scope) {
			return false
		}
	}
	return true
}

func validDeviceID(s string) bool {
	id, err := hex.DecodeString(s)
	return err == nil && len(id) == sha256.Size && s == strings.ToLower(s)
}
