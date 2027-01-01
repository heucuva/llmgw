package gateway

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	actionTool     = "tool"
	actionWebhook  = "webhook"
	maxIdentityTTL = 15 * time.Minute
)

type AccessRule struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

func (rule AccessRule) permits(value string) bool {
	return !slices.Contains(rule.Deny, value) && (len(rule.Allow) == 0 || slices.Contains(rule.Allow, value))
}

func (rule AccessRule) valid(known func(string) bool) bool {
	for _, list := range [][]string{rule.Allow, rule.Deny} {
		for i, value := range list {
			if !known(value) || slices.Contains(list[:i], value) {
				return false
			}
		}
	}

	return true
}

type AccessProfile struct {
	Scopes       AccessRule     `json:"scopes,omitzero"`
	Tools        AccessRule     `json:"tools,omitzero"`
	Destinations AccessRule     `json:"destinations,omitzero"`
	Limit        *ListenerLimit `json:"limit,omitempty"`
}

type IdentityPolicy struct {
	TTL           units.Duration                  `json:"ttl"`
	MaxPending    int                             `json:"max_pending"`
	MaxReceipts   int                             `json:"max_receipts"`
	Tools         map[string]string               `json:"tools,omitempty"`
	Webhooks      map[string]string               `json:"webhooks,omitempty"`
	Registrations map[string]IdentityRegistration `json:"registrations,omitempty"`
	Bindings      []IdentityBinding               `json:"bindings,omitempty"`
}

func (access *ListenerAccess) profile(username string) AccessProfile {
	if access == nil {
		return AccessProfile{}
	}

	return access.Profiles[access.UserProfiles[username]]
}

func (access *ListenerAccess) effectiveScopes(user string) []string {
	scopes := access.Users[user]
	if access.UserProfiles[user] == "" {
		return scopes
	}

	rule := access.profile(user).Scopes
	return slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool { return !rule.permits(scope) })
}

func (access *ListenerAccess) permitsTarget(user, action, target string) bool {
	profile := access.profile(user)
	switch action {
	case actionTool:
		return profile.Tools.permits(target)
	case actionWebhook:
		return profile.Destinations.permits(target)
	}

	return false
}

func (config Config) applyProfiles(permissions listenerPermissions) error {
	access := config.ListenerAccess
	tool := func(name string) bool {
		return config.ManagedTools != nil && config.ManagedTools.Tools[name].Description != ""
	}
	hook := func(name string) bool {
		return config.Sessions != nil && config.Sessions.Work != nil && config.Sessions.Work.Webhooks[name].URL != ""
	}
	for name, p := range access.Profiles {
		if !routeName.MatchString(name) || !p.Scopes.valid(listenerScope) || !p.Tools.valid(tool) || !p.Destinations.valid(hook) ||
			p.Limit != nil && (p.Limit.Requests < 1 || p.Limit.Window <= 0) {
			return fmt.Errorf("listener_access.profiles.%s: invalid name, scope, target or limit", name)
		}
	}

	for user, name := range access.UserProfiles {
		grant := permissions[user]
		profile, ok := access.Profiles[name]
		if grant == nil || !ok {
			return errors.New("listener_access.user_profiles requires known users and profiles")
		}

		for scope := range grant.scopes {
			if !profile.Scopes.permits(scope) {
				delete(grant.scopes, scope)
			}
		}

		if profile.Limit != nil {
			grant.principal = &listenerGrant{limit: *profile.Limit}
		}
	}

	p := access.Identity
	if p == nil {
		return nil
	}

	if config.Sessions == nil || p.MaxPending < 1 || p.MaxReceipts < 1 || p.TTL <= 0 || time.Duration(p.TTL) > maxIdentityTTL {
		return errors.New("listener_access.identity requires sessions, positive receipt and pending limits, and ttl up to 15 minutes")
	}

	for name, user := range p.Tools {
		if !tool(name) || !permissions.allows(user, scopeDecideAction) {
			return errors.New("identity.tools requires registered tools and actions:decide reviewers")
		}
	}

	for name, user := range p.Webhooks {
		if !hook(name) || !permissions.allows(user, scopeDecideAction) {
			return errors.New("identity.webhooks requires registered webhooks and actions:decide reviewers")
		}
	}

	return p.validateBindings(config, permissions)
}

func (permissions listenerPermissions) limitPrincipals(next http.Handler) http.Handler {
	return http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
		if delay := permissions[entry.Username].admitPrincipal(time.Now()); delay > 0 {
			retryAfterLimit(out, delay)
			listenerError(out, req, http.StatusTooManyRequests, "principal request limit reached")
			return
		}

		next.ServeHTTP(out, req)
	})
}

type identityRuntime struct {
	epoch    string
	policy   *IdentityPolicy
	revision string
	limits   map[string]*listenerGrant
	mu       sync.Mutex
	codes    map[string]pairingCode
	reviews  map[string]actionReview
}

func newIdentityRuntime(config Config) *identityRuntime {
	access := config.ListenerAccess
	r := &identityRuntime{epoch: rand.Text(), policy: access.Identity, revision: workDigest([]any{access, config.ManagedTools, config.Sessions.Work, config.Agents, config.AgentTemplates, config.AgentTeams}),
		codes: make(map[string]pairingCode), reviews: make(map[string]actionReview), limits: make(map[string]*listenerGrant)}
	for name, reg := range r.policy.Registrations {
		if limit := access.Profiles[reg.Profile].Limit; limit != nil {
			r.limits[name] = &listenerGrant{limit: *limit}
		}
	}

	return r
}

func (handler *Handler) policySnapshot() Config {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	return handler.config
}

type decisionReceipt struct {
	Actor   string    `json:"actor"`
	Action  string    `json:"action"`
	Target  string    `json:"target"`
	Policy  string    `json:"policy_revision"`
	Outcome string    `json:"outcome"`
	At      time.Time `json:"at"`
}

func (index *sessionIndex) validIdentity() bool {
	if index.Links == nil {
		index.Links = make(map[string]identityLink)
	}

	if index.Decisions == nil {
		index.Decisions = make(map[string][]decisionReceipt)
	}

	for name, link := range index.Links {
		if !routeName.MatchString(name) || !apikey.ValidName(link.Owner) || !apikey.ValidName(link.Username) ||
			link.BridgeKey == "" || link.Binding == "" || link.Linked.IsZero() {
			return false
		}
	}

	for owner, items := range index.Decisions {
		for _, item := range items {
			if !apikey.ValidName(owner) || !apikey.ValidName(item.Actor) || item.Action == "" || item.Target == "" ||
				item.Outcome == "" || item.Policy == "" || item.At.IsZero() {
				return false
			}
		}
	}

	return true
}

func (r *identityRuntime) record(index sessionIndex, owner, actor, action, target, outcome string, now time.Time) {
	items := append(index.Decisions[owner], decisionReceipt{actor, action, target, r.revision, outcome, now})
	index.Decisions[owner] = items[max(0, len(items)-r.policy.MaxReceipts):]
}

// Only registered targets may appear in receipts, never arbitrary request fields.
func (handler *Handler) recordDenial(entry apikey.Entry, action, target string) error {
	if handler.identity == nil {
		return nil
	}

	return handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		handler.identity.record(index, owner, entry.Username, action, target, "denied", now)
		return true, nil
	})
}
