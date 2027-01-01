package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	workQueued      = "queued"
	workHeld        = "held"
	workRunning     = "running"
	workWaiting     = "waiting"
	workActive      = "active"
	workDone        = "completed"
	workCanceled    = "canceled"
	workFailed      = "failed"
	workInterrupted = "interrupted"
	workMaxDepth    = 32
	workMaxTokens   = 1 << 30
)

var (
	errWorkInput    = errors.New("invalid goal, lane, limits, subscription or delivery settings")
	errWorkDenied   = errors.New("work authority unavailable or changed")
	errWorkMissing  = errors.New("work item unavailable")
	errWorkChanged  = errors.New("expected current work ETag")
	errWorkState    = errors.New("work transition blocked; review the item and its dependencies")
	errWorkFull     = errors.New("work board, lane or event history full")
	workEnvironment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type WorkPolicy struct {
	MaxItems    int                    `json:"max_items"`
	MaxPerOwner int                    `json:"max_per_owner"`
	MaxDepth    int                    `json:"max_depth"`
	MaxChildren int                    `json:"max_children"`
	MaxEvents   int                    `json:"max_events"`
	MaxTokens   int64                  `json:"max_tokens"`
	MaxMicros   int64                  `json:"max_micros"`
	MaxDuration units.Duration         `json:"max_duration"`
	MaxRetries  int                    `json:"max_retries"`
	Backoff     units.Duration         `json:"backoff"`
	Lanes       map[string]WorkLane    `json:"lanes"`
	Sources     map[string]WorkSource  `json:"sources,omitempty"`
	Webhooks    map[string]WorkWebhook `json:"webhooks,omitempty"`
}

type WorkLane struct {
	Model          string   `json:"model"`
	Agents         []string `json:"agents"`
	Parallel       int      `json:"parallel"`
	Capacity       int      `json:"capacity"`
	InputTokens    int64    `json:"input_tokens"`
	OutputTokens   int64    `json:"output_tokens"`
	MicrosPerToken int64    `json:"micros_per_token"`
}

type WorkSource struct {
	Kind    string   `json:"kind"`
	Users   []string `json:"users"`
	Bridge  string   `json:"bridge,omitempty"`
	KeyName string   `json:"key_name,omitempty"`
}

type WorkWebhook struct {
	URL    string   `json:"url"`
	KeyEnv string   `json:"key_env"`
	Users  []string `json:"users"`
}

func (config Config) validateWork() error {
	p := config.Sessions.Work
	if p == nil {
		return nil
	}

	if p.MaxItems < 1 || p.MaxPerOwner < 1 || p.MaxPerOwner > p.MaxItems || p.MaxDepth < 1 || p.MaxDepth > workMaxDepth ||
		p.MaxChildren < 1 || p.MaxEvents < 1 || p.MaxTokens < 1 || p.MaxTokens > workMaxTokens || p.MaxMicros < 1 ||
		p.MaxDuration <= 0 || p.MaxRetries < 0 || p.MaxRetries > 16 || p.Backoff < units.Duration(time.Second) ||
		p.Backoff > units.Duration(time.Hour) || len(p.Lanes) == 0 {
		return errors.New("sessions.work requires bounded board, depth, duration, retry, token, spend and lane limits")
	}

	for name, lane := range p.Lanes {
		model := config.Model(lane.Model)
		if !routeName.MatchString(name) || len(lane.Agents) == 0 || lane.Parallel < 1 || lane.Capacity < lane.Parallel ||
			lane.InputTokens < 1 || lane.OutputTokens < 1 || lane.InputTokens > p.MaxTokens || lane.OutputTokens > p.MaxTokens-lane.InputTokens ||
			lane.MicrosPerToken < 1 || lane.MicrosPerToken > p.MaxMicros/(lane.InputTokens+lane.OutputTokens) ||
			model == nil || model.Disabled || model.Remote || model.NPU != nil || model.Protocol != "" || model.Account != "" ||
			!localEmbeddingURL(model.BaseURL) || !slices.Contains(model.APIs, ChatAPI) {
			return errors.New("sessions.work lane requires an enabled numeric-loopback compatible chat model, agents, valid capacity and metered bounds")
		}

		for _, agent := range lane.Agents {
			if _, ok := config.Agents[agent]; !ok {
				return errors.New("unknown work lane agent")
			}
		}

		found := false
		for _, pool := range config.Pools {
			if pool.Name == classifierPool || pool.Name == plannerPool || pool.Name == exceptionalPool || pool.Disabled {
				continue
			}

			for _, member := range pool.Members {
				if member.Model == lane.Model && !member.Disabled {
					found = true
				}
			}
		}

		if !found {
			return errors.New("work lane model must be a member of an ordinary pool")
		}
	}

	for name, source := range p.Sources {
		if !routeName.MatchString(name) || len(source.Users) == 0 {
			return errWorkInput
		}

		switch source.Kind {
		case "lifecycle":
			if source.Bridge != "" || source.KeyName != "" {
				return errWorkInput
			}
		case "gmail", "imap", "mcp", "webhook":
			if !apikey.ValidName(source.KeyName) || !slices.Contains(config.ListenerAccess.Users[source.Bridge], scopeWorkEvents) {
				return errors.New("each work source requires a named bridge key with work:events")
			}
		default:
			return errWorkInput
		}
	}

	for name, target := range p.Webhooks {
		u, err := url.Parse(target.URL)
		if !routeName.MatchString(name) || len(target.Users) == 0 || !workEnvironment.MatchString(target.KeyEnv) ||
			err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
			!localEmbeddingURL(target.URL) && (u.Scheme != "https" || u.Port() != "" && u.Port() != "443") {
			return errors.New("work webhooks require allowed users, key_env and fixed loopback or public HTTPS port 443 URL without credentials or queries")
		}
	}

	return nil
}

type workSpec struct {
	Goal          string         `json:"goal"`
	Agent         string         `json:"agent"`
	AgentRevision string         `json:"agent_revision"`
	Lane          string         `json:"lane"`
	Tokens        int64          `json:"tokens"`
	Micros        int64          `json:"micros"`
	Duration      units.Duration `json:"duration"`
	Session       string         `json:"session,omitempty"`
	Webhook       string         `json:"webhook,omitempty"`
	AllowExternal bool           `json:"allow_external,omitempty"`
	Notify        string         `json:"notify,omitempty"`
}

type workJob struct {
	Trigger    workTrigger     `json:"trigger"`
	Next       time.Time       `json:"next,omitzero"`
	Pending    *workEvent      `json:"pending,omitempty"`
	Seen       map[string]bool `json:"seen,omitempty"`
	LastState  string          `json:"last_state,omitempty"`
	LastDigest string          `json:"last_digest,omitempty"`
	Skipped    int             `json:"skipped,omitempty"`
}

type workEvent struct {
	Kind  string `json:"kind"`
	Type  string `json:"type"`
	Count int    `json:"count"`
}

type workProposal struct {
	Agent string `json:"agent"`
	Goal  string `json:"goal"`
	Lane  string `json:"lane"`
}

type workCard struct {
	ID           string    `json:"id"`
	Revision     string    `json:"revision"`
	State        string    `json:"state"`
	Parent       string    `json:"parent,omitempty"`
	JobID        string    `json:"job_id,omitempty"`
	After        string    `json:"after,omitempty"`
	Side         bool      `json:"side,omitempty"`
	Created      time.Time `json:"created_at"`
	Updated      time.Time `json:"updated_at"`
	Deadline     time.Time `json:"deadline"`
	LeaseUntil   time.Time `json:"lease_until,omitzero"`
	Ready        time.Time `json:"ready_at,omitzero"`
	Attempts     int       `json:"attempts"`
	UsedTokens   int64     `json:"used_tokens"`
	UsedMicros   int64     `json:"used_micros"`
	Alert        string    `json:"alert,omitempty"`
	Delivery     string    `json:"delivery,omitempty"`
	Acknowledged bool      `json:"acknowledged,omitempty"`
	Quiet        bool      `json:"quiet,omitempty"`
	WaitChildren bool      `json:"wait_children,omitempty"`
	Closed       bool      `json:"closed,omitempty"`
}

type workDetail struct {
	workCard
	workSpec
	Job       *workJob       `json:"job,omitempty"`
	Event     *workEvent     `json:"event,omitempty"`
	Result    string         `json:"result,omitempty"`
	Proposals []workProposal `json:"proposals,omitempty"`
}

type workItem struct {
	workDetail
	Approval string       `json:"approval,omitempty"`
	Owner    string       `json:"owner"`
	Entry    apikey.Entry `json:"entry"`
	Binding  string       `json:"binding"`
	Lease    string       `json:"lease,omitempty"`
}

type workBoard map[string]*workItem

func (item *workItem) touch(state string, now time.Time) {
	item.State, item.Updated, item.Revision = state, now, rand.Text()
}

func (item *workItem) terminal() bool {
	switch item.State {
	case workDone, workCanceled, workInterrupted, workFailed:
		return true
	}

	return false
}

func (item *workItem) owned(owner, username string) bool {
	return item != nil && item.Owner == owner && item.Entry.Username == username
}

func (item *workItem) ancestor() string {
	if item.Parent != "" {
		return item.Parent
	}

	return item.JobID
}

func (board workBoard) chain(item *workItem) []*workItem {
	var path []*workItem
	for item != nil && len(path) <= workMaxDepth+1 {
		path = append(path, item)
		item = board[item.ancestor()]
	}

	return path
}

func (board workBoard) valid() bool {
	for id, item := range board {
		if item == nil || item.ID != id || !apikey.ValidName(id) || !apikey.ValidName(item.Revision) ||
			!apikey.ValidName(item.Owner) || !apikey.ValidName(item.Entry.Username) || !apikey.ValidName(item.Entry.ID) ||
			!routeName.MatchString(item.Agent) || !routeName.MatchString(item.Lane) || !apikey.ValidName(item.AgentRevision) ||
			item.Created.IsZero() || !item.Deadline.After(item.Created) || item.Tokens < 1 || item.Micros < 1 ||
			item.UsedTokens < 0 || item.UsedTokens > item.Tokens || item.UsedMicros < 0 || item.UsedMicros > item.Micros ||
			strings.TrimSpace(item.Goal) == "" || item.Job != nil && item.ancestor() != "" || item.Parent != "" && item.JobID != "" {
			return false
		}

		if !item.terminal() && item.State != workQueued && item.State != workWaiting && item.State != workRunning && item.State != workActive && item.State != workHeld {
			return false
		}

		if (item.State == workRunning || item.Delivery == "sending") != (item.Lease != "") ||
			(item.Lease == "") != item.LeaseUntil.IsZero() || item.Lease != "" && !apikey.ValidName(item.Lease) ||
			item.Duration <= 0 || item.Attempts < 0 || item.Side && item.Parent == "" || item.Notify != "" && item.Webhook != "" ||
			item.Job != nil && item.Delivery != "" || item.Delivery != "" && item.State != workDone ||
			item.Job != nil && !item.terminal() && item.State != workActive && item.State != workHeld ||
			item.Job == nil && item.State == workActive {
			return false
		}

		if item.Job != nil {
			if _, err := item.Job.Trigger.first(item.Created); err != nil {
				return false
			}
		}

		if parent := item.ancestor(); parent != "" {
			if !board[parent].owned(item.Owner, item.Entry.Username) || (board[parent].Job != nil) != (item.JobID != "") ||
				len(board.chain(item)) > workMaxDepth+1 {
				return false
			}
		}

		if item.After != "" && (!board[item.After].owned(item.Owner, item.Entry.Username) || item.After == id ||
			board[item.After].Parent != item.Parent || board[item.After].Job != nil || board[item.After].JobID != "") {
			return false
		}
	}

	return true
}

func (board workBoard) room(owner, lane string, p *WorkPolicy) bool {
	n, waiting := 0, 0
	for _, item := range board {
		if item.Owner == owner {
			n++
		}

		if item.Job == nil && !item.terminal() && item.Lane == lane {
			waiting++
		}
	}

	return len(board) < p.MaxItems && n < p.MaxPerOwner && (lane == "" || waiting < p.Lanes[lane].Capacity)
}

func workDigest(value any) string {
	sum := sha256.Sum256(planJSON(value))
	return hex.EncodeToString(sum[:])
}

func (config Config) workBinding(item *workItem) string {
	p := config.Sessions.Work
	lane := p.Lanes[item.Lane]
	var source WorkSource
	if item.Job != nil {
		source = p.Sources[item.Job.Trigger.Source]
	}

	return workDigest([]any{lane, config.Model(lane.Model), p.Webhooks[item.Webhook], source})
}

func (config Config) allowsWork(item *workItem) bool {
	p := config.Sessions.Work
	user := item.Entry.Username
	scopes := config.ListenerAccess.effectiveScopes(user)
	lane := p.Lanes[item.Lane]
	agent := config.resolvedAgent(item.Agent)
	if !slices.Contains(scopes, scopeWorkRead) || !slices.Contains(scopes, scopeWorkWrite) || !slices.Contains(scopes, scopeChat) ||
		!agent.allows(user) || agent.revision() != item.AgentRevision || !slices.Contains(lane.Agents, item.Agent) ||
		item.Duration <= 0 || item.Duration > p.MaxDuration || item.Tokens < 1 || item.Tokens > p.MaxTokens ||
		item.Micros < 1 || item.Micros > p.MaxMicros || item.Binding != config.workBinding(item) {
		return false
	}

	if item.Job != nil || item.JobID != "" {
		if !slices.Contains(scopes, scopeWorkSchedule) {
			return false
		}
	}

	if item.Job != nil && item.Job.Trigger.Source != "" && !slices.Contains(p.Sources[item.Job.Trigger.Source].Users, user) {
		return false
	}

	if item.Session != "" && !slices.Contains(scopes, scopeSessionRead) || item.Parent != "" && !slices.Contains(scopes, scopeSessionDelegate) {
		return false
	}

	if item.Webhook != "" {
		hook := p.Webhooks[item.Webhook]
		if !config.ListenerAccess.permitsTarget(user, actionWebhook, item.Webhook) || !slices.Contains(hook.Users, user) || !slices.Contains(scopes, scopeWorkDeliver) ||
			!localEmbeddingURL(hook.URL) && !item.AllowExternal {
			return false
		}
	}

	return item.Notify == "" || config.Notifications != nil && slices.Contains(scopes, scopeNotifySend)
}

func newWorkItem(spec workSpec, entry apikey.Entry, owner string, now time.Time) *workItem {
	item := &workItem{Owner: owner, Entry: entry}
	item.workSpec = spec
	item.ID, item.Created, item.Deadline = rand.Text(), now, now.Add(time.Duration(spec.Duration))
	item.touch(workQueued, now)
	return item
}

func (board workBoard) finish(item *workItem, state, alert string, now time.Time) {
	if item.terminal() {
		return
	}

	item.Lease, item.LeaseUntil, item.Alert = "", time.Time{}, alert
	item.touch(state, now)
	if item.Job != nil {
		// A job is a schedule, not a second copy of its final run.
		item.Quiet = state == workDone
		return
	}
	if parent := board[item.JobID]; parent != nil {
		parent.Job.LastState = state
		if state == workDone {
			digest := workDigest(item.Result)
			item.Quiet = parent.Job.Trigger.Quiet && digest == parent.Job.LastDigest
			parent.Job.LastDigest = digest
		}

		parent.touch(parent.State, now)
	}

	if state == workDone && !item.Quiet && (item.Webhook != "" || item.Notify != "") {
		item.Delivery = "pending"
	}
}

func (board workBoard) recover(now time.Time) bool {
	changed := false
	for _, item := range board {
		if item.Approval != "" {
			item.Approval = ""
			changed = true
		}

		switch {
		case item.State == workRunning:
			board.finish(item, workInterrupted, "uncertain execution; not replayed", now)
		case item.Delivery == "sending":
			item.Lease, item.LeaseUntil, item.Delivery, item.Alert = "", time.Time{}, "uncertain", "delivery interrupted; not replayed"
			item.touch(item.State, now)
		case item.Delivery == "pending":
			item.Delivery = "held"
			item.touch(item.State, now)
		case item.State == workQueued || item.State == workActive || item.State == workWaiting:
			item.touch(workHeld, now)
		default:
			continue
		}

		changed = true
	}

	return changed
}
