package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type IdentitySender struct {
	Account string `json:"account"`
	Channel string `json:"channel"`
	Peer    string `json:"peer,omitempty"`
	Group   string `json:"group,omitempty"`
	Device  string `json:"device,omitempty"`
}

type IdentityRegistration struct {
	Sender  IdentitySender `json:"sender"`
	User    string         `json:"user"`
	Bridge  string         `json:"bridge"`
	KeyName string         `json:"key_name"`
	Profile string         `json:"profile"`
}

type IdentityBinding struct {
	Account string `json:"account"`
	Peer    string `json:"peer,omitempty"`
	Thread  string `json:"thread,omitempty"`
	Agent   string `json:"agent"`
	Project string `json:"project,omitempty"`
}

func (p IdentityPolicy) validateBindings(config Config, permissions listenerPermissions) error {
	seen := make(map[IdentitySender]bool)
	for name, reg := range p.Registrations {
		_, ok := config.ListenerAccess.Profiles[reg.Profile]
		s := reg.Sender
		if !ok || !routeName.MatchString(name) || !apikey.ValidName(reg.KeyName) || reg.User == reg.Bridge ||
			!permissions.allows(reg.Bridge, scopeBridge) || !permissions.allows(reg.User, scopePair) ||
			!permissions.allows(reg.User, scopeChat) || s.Account == "" || s.Channel == "" || seen[s] {
			return errors.New("identity registration requires a unique sender, profile, chat and pairing owner, and distinct named bridge")
		}

		seen[s] = true
	}

	routes := make(map[[3]string]bool)
	for _, binding := range p.Bindings {
		key := [3]string{binding.Account, binding.Peer, binding.Thread}
		agent, ok := config.Agents[binding.Agent]
		if !ok || binding.Account == "" || binding.Thread != "" && binding.Peer == "" || routes[key] ||
			binding.Project != "" && agent.Projects[binding.Project] == "" {
			return errors.New("identity binding requires a unique account/peer/thread and registered agent and project")
		}

		routes[key] = true
	}

	return nil
}

func (p IdentityPolicy) resolve(sender IdentitySender, thread string) IdentityBinding {
	var selected IdentityBinding
	for _, route := range p.Bindings {
		if route.Account != sender.Account || route.Peer != "" && route.Peer != sender.Peer ||
			route.Thread != "" && route.Thread != thread {
			continue
		}

		if route.Thread != "" {
			return route
		}

		if selected.Account == "" || route.Peer != "" {
			selected = route
		}
	}

	return selected
}

type identityLink struct {
	Confirmed string    `json:"confirmed"`
	Owner     string    `json:"owner"`
	Username  string    `json:"username"`
	BridgeKey string    `json:"bridge_key"`
	Binding   string    `json:"binding"`
	Linked    time.Time `json:"linked"`
}

type pairingCode struct {
	digest, owner, key, bridge string
	expires                    time.Time
}

func (r *identityRuntime) prune(now time.Time) {
	for id, code := range r.codes {
		if !now.Before(code.expires) {
			delete(r.codes, id)
		}
	}

	for id, review := range r.reviews {
		if !now.Before(review.Expires) {
			delete(r.reviews, id)
		}
	}
}

func (handler *Handler) registerIdentity(register func(string, string, http.HandlerFunc)) {
	register("GET /v1/identity/receipts", scopeReceipts, handler.serveIdentity)
	register("GET /v1/identity/links", scopePair, handler.serveIdentity)
	register("POST /v1/identity/links/{name}/code", scopePair, handler.serveIdentity)
	register("POST /v1/identity/links/{name}/confirm", scopePair, handler.serveIdentity)
	register("DELETE /v1/identity/links/{name}", scopePair, handler.serveIdentity)
	register("POST /v1/identity/links/{name}/redeem", scopeBridge, handler.serveIdentity)
	register("POST /v1/identity/links/{name}/ask", scopeBridge, handler.serveIdentity)
	register("GET /v1/actions/{review}", scopeDecideAction, handler.serveIdentity)
	register("POST /v1/actions/{review}", scopeDecideAction, handler.serveIdentity)
}

func (handler *Handler) serveIdentity(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	if !directNativeRequest(req, handler.policySnapshot().Listen) || req.URL.ForceQuery || req.Context().Value(webChatKey{}) != nil {
		workError(out, errWorkDenied)
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
	defer clear(data)
	if err != nil || req.Method != http.MethodPost && len(data) > 0 {
		workError(out, errWorkInput)
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var result any
	switch {
	case req.PathValue("review") != "":
		result, err = handler.decideAction(req, entry, data)
	case req.PathValue("name") != "":
		result, err = handler.changeLink(req, entry, data)
	default:
		err = handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
			if strings.HasSuffix(req.Pattern, "/receipts") {
				items := index.Decisions[owner]
				result = map[string]any{"data": items[max(0, len(items)-handler.identity.policy.MaxReceipts):]}
				return false, nil
			}

			links := make(map[string]any)
			for name, reg := range handler.identity.policy.Registrations {
				if reg.User == entry.Username {
					link := index.Links[name]
					paired := link.Owner == owner && link.Username == entry.Username && link.Binding == workDigest(reg)
					links[name] = map[string]any{"sender": reg.Sender, "profile": reg.Profile, "linked": paired, "confirmed": paired && link.Confirmed == handler.identity.epoch}
				}
			}

			result = map[string]any{"data": links}
			return false, nil
		})
	}

	if err != nil {
		if errors.Is(err, errPairedInference) {
			writeError(out, http.StatusBadGateway, err.Error())
			return
		}

		var limited *agentLimitError
		if errors.As(err, &limited) {
			limited.write(out)
			return
		}

		workError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(result)
}

func activeIdentity(entries []apikey.Entry, user, key string, now time.Time) bool {
	return slices.ContainsFunc(entries, func(e apikey.Entry) bool {
		return e.Username == user && e.ID == key && !e.Expired(now)
	})
}

type bridgeQuestion struct {
	Sender       IdentitySender `json:"sender"`
	Thread       string         `json:"thread"`
	Text         string         `json:"text"`
	AllowRouting bool           `json:"allow_routing"`
}

func (handler *Handler) changeLink(req *http.Request, entry apikey.Entry, data []byte) (any, error) {
	name := req.PathValue("name")
	r := handler.identity
	reg, ok := r.policy.Registrations[name]
	if !ok {
		return nil, errWorkDenied
	}

	ask := strings.HasSuffix(req.Pattern, "/ask")
	redeem := strings.HasSuffix(req.Pattern, "/redeem")
	peer := reg.Bridge
	var question bridgeQuestion
	var input struct {
		Code   string         `json:"code"`
		Sender IdentitySender `json:"sender"`
	}
	if ask || redeem {
		if entry.Username != reg.Bridge || entry.Name != reg.KeyName {
			return nil, errWorkDenied
		}

		peer = reg.User
		if ask {
			if jsonv2.Unmarshal(data, &question, jsonv2.RejectUnknownMembers(true)) != nil ||
				!question.AllowRouting || strings.TrimSpace(question.Text) == "" || question.Sender != reg.Sender {
				return nil, errWorkDenied
			}
		} else if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || input.Sender != reg.Sender {
			return nil, errWorkDenied
		}
	} else if entry.Username != reg.User || len(data) != 0 {
		return nil, errWorkDenied
	}

	var result any
	route := r.policy.resolve(reg.Sender, question.Thread)
	var linked identityLink
	config := handler.policySnapshot()
	keys, store := handler.router.options.Keys, handler.router.options.Assistant
	err := keys.WithSharingOwners(entry, peer, func(actor, other string, entries []apikey.Entry) error {
		owner := actor
		if ask || redeem {
			owner = other
		}

		return config.Sessions.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.prune(now)
			link := index.Links[name]
			if owner == "" {
				return false, errWorkDenied
			}

			switch {
			case ask:
				if link.Owner != owner || link.Username != reg.User || link.Confirmed != r.epoch || link.Binding != workDigest(reg) || link.BridgeKey != entry.ID ||
					!config.ListenerAccess.Profiles[reg.Profile].Scopes.permits(scopeChat) ||
					!handler.router.agents[route.Agent].allows(reg.User) {
					return false, errWorkDenied
				}

				if limit := r.limits[name]; limit != nil {
					if delay := limit.admit(now); delay > 0 {
						return false, &agentLimitError{delay}
					}
				}

				grant := handler.router.permissions[reg.User]
				if delay := grant.admitPrincipal(now); delay > 0 {
					return false, &agentLimitError{delay}
				}

				if delay := grant.admit(now); delay > 0 {
					return false, &agentLimitError{delay}
				}

				if err := handler.router.admitAgent(route.Agent, reg.User); err != nil {
					return false, err
				}

				linked = link
				r.record(index, owner, reg.User, "paired_chat", route.Agent, "allowed", now)
			case redeem:
				code := r.codes[name]
				if code.owner != owner || code.bridge != entry.ID || code.digest != workDigest(input.Code) ||
					!activeIdentity(entries, reg.User, code.key, now) {
					return false, errWorkDenied
				}

				delete(r.codes, name)
				index.forgetThreads(name)
				index.Links[name] = identityLink{Owner: owner, Username: reg.User, BridgeKey: entry.ID, Binding: workDigest(reg), Linked: now, Confirmed: r.epoch}
				result = map[string]bool{"linked": true}
				r.record(index, owner, entry.Username, "link", name, "linked", now)
			case strings.HasSuffix(req.Pattern, "/confirm"):
				if link.Owner != owner || link.Username != reg.User || link.Binding != workDigest(reg) || link.Confirmed == r.epoch ||
					!activeIdentity(entries, reg.Bridge, link.BridgeKey, now) {
					return false, errWorkDenied
				}

				link.Confirmed = r.epoch
				index.Links[name] = link
				result = map[string]bool{"confirmed": true}
				r.record(index, owner, reg.User, "link", name, "confirmed", now)
			case req.Method == http.MethodDelete:
				delete(r.codes, name)
				if link.Owner == owner && link.Username == entry.Username {
					index.forgetThreads(name)
					delete(index.Links, name)
				}

				result = map[string]bool{"linked": false}
				r.record(index, owner, reg.User, "link", name, "revoked", now)
			default:
				if _, exists := r.codes[name]; !exists && len(r.codes)+len(r.reviews) >= r.policy.MaxPending {
					return false, errWorkFull
				}

				var key string
				for _, candidate := range entries {
					if candidate.Username == reg.Bridge && candidate.Name == reg.KeyName && !candidate.Expired(now) {
						key = candidate.ID
					}
				}

				if key == "" {
					return false, errWorkDenied
				}

				code := rand.Text()
				expires := now.Add(time.Duration(r.policy.TTL))
				r.codes[name] = pairingCode{workDigest(code), owner, entry.ID, key, expires}
				result = map[string]any{"code": code, "expires_at": expires}
				r.record(index, owner, reg.User, "link", name, "issued", now)
			}

			return true, nil
		})
	})
	if err != nil || !ask {
		return result, err
	}

	// Isolate progress and handoffs from both the bridge and owner's listener keys.
	identity := apikey.Entry{Username: reg.User, ID: rand.Text(), Name: "paired"}
	ctx := context.WithValue(req.Context(), identityKey{}, identity)
	answer, status := handler.router.sessionAnswer(ctx, conversation{Agent: route.Agent}, question.Text, 0)
	if status != http.StatusOK {
		return nil, errPairedInference
	}

	err = keys.WithSharingOwners(entry, reg.User, func(_, owner string, _ []apikey.Entry) error {
		return config.Sessions.access(store, func(index sessionIndex, _ time.Time) (bool, error) {
			if owner != linked.Owner || index.Links[name] != linked {
				return false, errWorkDenied
			}

			return false, nil
		})
	})
	return map[string]string{"agent": route.Agent, "project": route.Project, "answer": answer}, err
}

var errPairedInference = errors.New("paired text inference unavailable")
