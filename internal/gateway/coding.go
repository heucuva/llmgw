package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type CodingPolicy struct {
	Runtimes      map[string]CodingRuntime `json:"runtimes"`
	Inbound       map[string]CodingTarget  `json:"inbound,omitempty"`
	MaxSessions   int                      `json:"max_sessions"`
	MaxConcurrent int                      `json:"max_concurrent"`
	MaxBytes      units.ByteSize           `json:"max_bytes"`
	Timeout       units.Duration           `json:"timeout"`
	IdleTTL       units.Duration           `json:"idle_ttl"`
}

type CodingTarget struct {
	Runtime   string `json:"runtime"`
	Workspace string `json:"workspace"`
}

type CodingRuntime struct {
	User        string            `json:"user"`
	Adapter     string            `json:"adapter"`
	Executable  string            `json:"executable,omitempty"`
	SHA256      string            `json:"sha256,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Home        string            `json:"home,omitempty"`
	Workspaces  map[string]string `json:"workspaces,omitempty"`
	URL         string            `json:"url,omitempty"`
	BearerEnv   string            `json:"bearer_env,omitempty"`
	Permissions []string          `json:"permissions,omitempty"`
	Peers       []string          `json:"peers,omitempty"`
}

const (
	codingACP    = "acp"
	codingCodex  = "codex"
	codingClaude = "claude"
	codingA2A    = "a2a"

	codingRunning     = "running"
	codingCompleted   = "completed"
	codingCanceled    = "canceled"
	codingInterrupted = "interrupted"
	codingFailed      = "failed"
)

var (
	errCodingProtocol    = errors.New("coding runtime protocol failure")
	errCodingLost        = errors.New("coding runtime session unavailable")
	errCodingUnsupported = errors.New("operation not supported by this coding runtime")
)

func (p *CodingPolicy) target(user string, t CodingTarget) (CodingRuntime, bool) {
	r, ok := p.Runtimes[t.Runtime]
	if !ok || user != r.User {
		return CodingRuntime{}, false
	}

	if r.Adapter == codingA2A {
		return r, t.Workspace == ""
	}

	return r, r.Workspaces[t.Workspace] != ""
}

func (c Config) validateCoding() error {
	p := c.Sessions.Coding
	if p == nil {
		return nil
	}

	if len(p.Runtimes) == 0 || p.MaxSessions < 1 || p.MaxConcurrent < 1 || p.MaxBytes < 1 ||
		p.MaxBytes > c.Sessions.QuotaBytes || p.MaxBytes > maxRequestSize || p.Timeout <= 0 || p.Timeout > units.Duration(24*time.Hour) ||
		p.IdleTTL <= 0 || p.IdleTTL > units.Duration(time.Hour) {
		return errors.New("coding requires runtimes, positive capacity, bounded bytes, timeout <= 24h and idle_ttl <= 1h")
	}

	_, port, _ := net.SplitHostPort(c.Listen)
	roots := make(map[string]bool)
	for name, r := range p.Runtimes {
		if !routeName.MatchString(name) || !apikey.ValidName(r.User) || c.ListenerAccess.Users[r.User] == nil {
			return errors.New("coding runtimes require a name and one registered listener user")
		}

		for i, peer := range r.Peers {
			if peer == name || p.Runtimes[peer].User != r.User || slices.Contains(r.Peers[:i], peer) {
				return errors.New("coding peers must be distinct registrations for the same user")
			}
		}

		if r.Adapter == codingA2A {
			u := oauthURL(r.URL, port)
			if u == nil || !oauthLoopback(u) && !c.AllowRemote || strings.HasSuffix(r.URL, "/") || !providerKeyName.MatchString(r.BearerEnv) ||
				r.Executable != "" || r.SHA256 != "" || r.Home != "" || len(r.Args)+len(r.Workspaces)+len(r.Permissions) != 0 {
				return errors.New("hosted coding requires an exact A2A base URL and separate bearer environment variable")
			}

			continue
		}

		if !slices.Contains([]string{codingACP, codingCodex, codingClaude}, r.Adapter) || r.URL != "" || r.BearerEnv != "" ||
			!(ExtensionBinary{r.Executable, r.SHA256, r.Args}).valid() || len(r.Workspaces) == 0 ||
			ValidateLocalPath(r.Home) != nil || filepath.Clean(r.Home) != r.Home || roots[strings.ToLower(r.Home)] {
			return errors.New("local coding requires a supported adapter, pinned child, distinct dedicated home and named workspaces")
		}

		roots[strings.ToLower(r.Home)] = true
		for name, path := range r.Workspaces {
			if !routeName.MatchString(name) || ValidateLocalPath(path) != nil || filepath.Clean(path) != path {
				return errors.New("invalid coding workspace")
			}
		}

		for i, op := range r.Permissions {
			if !slices.Contains([]string{"read", "edit", "execute"}, op) || slices.Contains(r.Permissions[:i], op) {
				return errors.New("coding permissions must be distinct read, edit or execute requests")
			}
		}
	}

	for user, t := range p.Inbound {
		if r, ok := p.target(user, t); !ok || r.Adapter == codingA2A {
			return errors.New("inbound A2A requires a fixed local runtime and workspace for each user")
		}
	}

	return nil
}

func (r CodingRuntime) billing() string {
	if r.Adapter == codingA2A {
		return "hosted-peer"
	}

	return "cli-managed"
}

type CodingPermission struct {
	Review  string          `json:"review"`
	Kind    string          `json:"kind"`
	Details json.RawMessage `json:"details"`
}

type CodingUsage struct {
	Input  *int64   `json:"input_tokens,omitempty"`
	Output *int64   `json:"output_tokens,omitempty"`
	USD    *float64 `json:"reported_usd,omitempty"`
}

type CodingTask struct {
	From       string      `json:"from,omitempty"`
	SourceTask string      `json:"source_task,omitempty"`
	ID         string      `json:"id"`
	MessageID  string      `json:"message_id"`
	Prompt     string      `json:"prompt"`
	State      string      `json:"state"`
	Answer     string      `json:"answer,omitempty"`
	Updated    time.Time   `json:"updated"`
	Usage      CodingUsage `json:"usage"`
	Steering   []string    `json:"steering,omitempty"`
}

type codingText struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type codingProposal struct {
	CodingTarget
	Prompt string `json:"prompt"`
	Review string `json:"review,omitempty"`
}

// Keep native identifiers and authorization bindings out of all client projections.
type CodingView struct {
	CodingTarget
	ID          string            `json:"id"`
	Billing     string            `json:"billing"`
	Thread      string            `json:"thread,omitempty"`
	Parent      string            `json:"parent,omitempty"`
	Unavailable bool              `json:"unavailable,omitempty"`
	ReadOnly    bool              `json:"read_only,omitempty"`
	Snapshot    []codingText      `json:"snapshot,omitempty"`
	Tasks       []CodingTask      `json:"tasks,omitempty"`
	Progress    string            `json:"progress,omitempty"`
	Permission  *CodingPermission `json:"permission,omitempty"`
	Proposal    *codingProposal   `json:"proposal,omitempty"`
}

type codingSession struct {
	CodingView
	Reservation string `json:"reservation,omitempty"`
	Owner       string `json:"owner"`
	User        string `json:"user"`
	Binding     string `json:"binding"`
	Native      string `json:"native,omitempty"`
	Warm        bool   `json:"warm,omitempty"`
	Inbound     bool   `json:"inbound,omitempty"`
}

func (s *codingSession) last() *CodingTask {
	if len(s.Tasks) == 0 {
		return nil
	}

	return &s.Tasks[len(s.Tasks)-1]
}

func (s *codingSession) running() bool {
	return s.last() != nil && s.last().State == codingRunning
}

func (index *sessionIndex) initCoding() error {
	if index.Coding == nil {
		index.Coding = make(map[string]*codingSession)
	}

	for id, s := range index.Coding {
		if s == nil || id == "" || id != s.ID || s.Owner == "" || s.User == "" || s.Binding == "" || s.Runtime == "" ||
			s.Permission != nil || s.Progress != "" || s.ReadOnly && len(s.Tasks) > 0 {
			return errors.New("invalid coding session")
		}

		for i, task := range s.Tasks {
			if task.ID == "" || task.MessageID == "" || task.State == codingRunning && i != len(s.Tasks)-1 ||
				!slices.Contains([]string{codingRunning, codingCompleted, codingFailed, codingInterrupted, codingCanceled}, task.State) {
				return errors.New("invalid coding task")
			}
		}
	}

	return nil
}

func (index sessionIndex) recoverCoding(now time.Time) bool {
	changed := false
	for _, s := range index.Coding {
		if s.running() {
			s.Reservation = ""
			s.last().State, s.last().Updated = codingInterrupted, now
			changed = true
		}

		if s.Warm && !s.Unavailable {
			s.Unavailable, changed = true, true
		}
	}

	return changed
}

type codingHub struct {
	mu     sync.Mutex
	active map[string]*codingRun
	idle   map[string]*codingProcess
	closed bool
	jobs   sync.WaitGroup
}

type codingRun struct {
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	entry      apikey.Entry
	session    codingSession
	runtime    CodingRuntime
	policy     *CodingPolicy
	proc       *codingProcess
	handler    *Handler
	steer      chan codingSteer
	nativeTurn string

	mu         sync.Mutex
	progress   string
	permission *CodingPermission
	decision   chan bool
	canceled   bool
}

type codingSteer struct {
	text string
	ack  chan error
}

func (hub *codingHub) drain() {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for _, run := range hub.active {
		run.cancel()
	}

	for id, proc := range hub.idle {
		proc.timer.Stop()
		proc.stop()
		delete(hub.idle, id)
	}
}

func (hub *codingHub) close() {
	hub.mu.Lock()
	hub.closed = true
	hub.mu.Unlock()
	hub.drain()
	hub.jobs.Wait()
}

func (hub *codingHub) view(s *codingSession) CodingView {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	v := s.CodingView
	if run := hub.active[s.ID]; run != nil && s.running() {
		run.mu.Lock()
		v.Progress, v.Permission = run.progress, run.permission
		run.mu.Unlock()
	} else if s.Warm && hub.idle[s.ID] == nil && hub.active[s.ID] == nil {
		v.Unavailable = true
	}

	return v
}

func (h *Handler) codingAccess(entry apikey.Entry, visit func(sessionIndex, string, time.Time) (bool, error)) error {
	return h.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		return visit(index, owner, now)
	})
}

func (s *codingSession) visible(owner, user string, p *CodingPolicy, inbound bool) bool {
	if s == nil || s.Owner != owner || s.User != user || s.Inbound != inbound || inbound && p.Inbound[user] != s.CodingTarget {
		return false
	}

	r, ok := p.target(user, s.CodingTarget)
	return ok && workDigest(r) == s.Binding
}

func (index sessionIndex) addCoding(owner string, r CodingRuntime, p *CodingPolicy, t CodingTarget, thread string, inbound bool) (*codingSession, error) {
	count := 0
	for _, s := range index.Coding {
		if s.Owner == owner {
			count++
			if thread != "" && thread == s.Thread {
				return nil, errTurnConflict
			}
		}
	}

	if count >= p.MaxSessions {
		return nil, errWorkFull
	}

	if thread != "" && !apikey.ValidName(thread) {
		return nil, errWorkInput
	}

	s := &codingSession{
		CodingView: CodingView{ID: rand.Text(), CodingTarget: t, Billing: r.billing(), Thread: thread},
		Owner:      owner, User: r.User, Binding: workDigest(r), Inbound: inbound,
	}
	index.Coding[s.ID] = s
	return s, nil
}

func (h *Handler) codingList(entry apikey.Entry, inbound bool) ([]CodingView, error) {
	p := h.config.Sessions.Coding
	var result []CodingView
	err := h.codingAccess(entry, func(index sessionIndex, owner string, _ time.Time) (bool, error) {
		for _, id := range slices.Sorted(maps.Keys(index.Coding)) {
			s := index.Coding[id]
			if s.visible(owner, entry.Username, p, inbound) {
				result = append(result, h.coding.view(s))
			}
		}

		return false, nil
	})
	return result, err
}
