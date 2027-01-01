package gateway

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"net/http"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type reviewedAction struct {
	Background    bool   `json:"background,omitempty"`
	Action        string `json:"action"`
	Target        string `json:"target"`
	Agent         string `json:"agent,omitempty"`
	AgentRevision string `json:"agent_revision,omitempty"`
	URL           string `json:"url,omitempty"`
	Input         string `json:"input"`
}

type actionReview struct {
	reviewedAction
	Actor                                            string    `json:"actor"`
	Policy                                           string    `json:"policy_revision"`
	Expires                                          time.Time `json:"expires_at"`
	owner, key, reviewer, reviewerOwner, reviewerKey string
	digest, workRevision                             string
}

type reviewTicket struct {
	ID       string    `json:"approval"`
	Reviewer string    `json:"reviewer"`
	Expires  time.Time `json:"expires_at"`
}

func (r *identityRuntime) reviewer(action, target string) string {
	if r == nil {
		return ""
	}

	if action == actionTool {
		return r.policy.Tools[target]
	}

	return r.policy.Webhooks[target]
}

func (r *identityRuntime) clearPending() {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.reviews)
	clear(r.codes)
}

func (handler *Handler) decideAction(req *http.Request, entry apikey.Entry, data []byte) (any, error) {
	var decision struct {
		Approve *bool `json:"approve"`
	}
	if req.Method == http.MethodPost && (jsonv2.Unmarshal(data, &decision, jsonv2.RejectUnknownMembers(true)) != nil || decision.Approve == nil) {
		return nil, errWorkInput
	}

	r := handler.identity
	id := req.PathValue("review")
	r.mu.Lock()
	item := r.reviews[id]
	r.mu.Unlock()
	if item.reviewer != entry.Username || item.Actor == entry.Username {
		return nil, errWorkDenied
	}

	var result any
	config := handler.policySnapshot()
	keys, store := handler.router.options.Keys, handler.router.options.Assistant
	var granted bool
	err := keys.WithSharingOwners(entry, item.Actor, func(reviewer, actor string, entries []apikey.Entry) error {
		return config.Sessions.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.prune(now)
			review, ok := r.reviews[id]
			if !ok || review.reviewerKey != "" || review.Policy != r.revision || review.owner != actor ||
				review.reviewerOwner != reviewer || !activeIdentity(entries, review.Actor, review.key, now) {
				return false, errWorkDenied
			}

			if decision.Approve == nil {
				result = review
				return false, nil
			}

			outcome := "denied"
			if *decision.Approve {
				outcome = "approved"
				review.reviewerKey = entry.ID
				granted = true
				review.Input = ""
				r.reviews[id] = review
			} else {
				delete(r.reviews, id)
			}

			r.record(index, actor, entry.Username, review.Action, review.Target, outcome, now)
			r.record(index, reviewer, entry.Username, review.Action, review.Target, outcome, now)
			result = map[string]bool{"approved": *decision.Approve}
			return true, nil
		})
	})
	if err != nil && granted {
		r.mu.Lock()
		if r.reviews[id].reviewerKey == entry.ID {
			delete(r.reviews, id)
		}
		r.mu.Unlock()
	}

	return result, err
}

// The key vault always precedes assistant state and the in-memory review lock.
// No vault or review lock is held while invoking WASI or performing network I/O.
func (handler *Handler) checkAction(entry apikey.Entry, action reviewedAction, request bool, approval string, item *workItem, resume bool) (reviewTicket, error) {
	r := handler.identity
	var ticket reviewTicket
	reviewer := r.reviewer(action.Action, action.Target)
	if reviewer == "" {
		if request || approval != "" {
			return ticket, errWorkDenied
		}

		if r == nil {
			return ticket, nil
		}

		return ticket, handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
			r.record(index, owner, entry.Username, action.Action, action.Target, "allowed", now)
			return true, nil
		})
	}

	if reviewer == entry.Username || request && approval != "" {
		if err := handler.recordDenial(entry, action.Action, action.Target); err != nil {
			return ticket, err
		}

		return ticket, errWorkDenied
	}

	config := handler.policySnapshot()
	keys, store := handler.router.options.Keys, handler.router.options.Assistant
	var denied bool
	err := keys.WithSharingOwners(entry, reviewer, func(owner, other string, entries []apikey.Entry) error {
		return config.Sessions.access(store, func(index sessionIndex, now time.Time) (bool, error) {
			if other == "" || !handler.router.permissions.allows(reviewer, scopeDecideAction) {
				return false, errWorkDenied
			}

			var revision string
			if item != nil {
				current := index.Work[item.ID]
				if !current.owned(owner, entry.Username) || current.Revision != item.Revision || current.Lease != item.Lease ||
					!index.Work.authorized(current, config) || !index.workSession(current) || !now.Before(current.Deadline) {
					return false, errWorkChanged
				}

				if request || resume {
					if current.Delivery != "held" {
						return false, errWorkState
					}
					revision = item.Revision
				} else if current.Delivery != "sending" || !now.Before(current.LeaseUntil) {
					return false, errWorkState
				}
			}

			r.mu.Lock()
			defer r.mu.Unlock()
			r.prune(now)
			if request {
				if len(r.reviews)+len(r.codes) >= r.policy.MaxPending {
					return false, errWorkFull
				}

				ticket = reviewTicket{rand.Text(), reviewer, now.Add(time.Duration(r.policy.TTL))}
				r.reviews[ticket.ID] = actionReview{reviewedAction: action, Actor: entry.Username, Policy: r.revision, Expires: ticket.Expires,
					owner: owner, key: entry.ID, reviewer: reviewer, reviewerOwner: other, digest: workDigest(action), workRevision: revision}
				time.AfterFunc(time.Until(ticket.Expires), func() {
					r.mu.Lock()
					defer r.mu.Unlock()
					delete(r.reviews, ticket.ID)
				})
				r.record(index, owner, entry.Username, action.Action, action.Target, "requested", now)
				return true, nil
			}

			review, ok := r.reviews[approval]
			if !ok || review.Policy != r.revision || review.key != entry.ID || review.owner != owner || review.Actor != entry.Username ||
				review.reviewer != reviewer || review.reviewerOwner != other || !activeIdentity(entries, reviewer, review.reviewerKey, now) ||
				review.digest != workDigest(action) || resume && review.workRevision != revision {
				denied = true
				r.record(index, owner, entry.Username, action.Action, action.Target, "denied", now)
				return true, nil
			}

			if resume {
				current := index.Work[item.ID]
				if _, err := index.controlWork(current, "resume", nil, entry, now, config); err != nil {
					return false, err
				}

				current.Approval = approval
				*item = *current
				r.record(index, owner, entry.Username, action.Action, action.Target, "resumed", now)
			} else {
				delete(r.reviews, approval)
				r.record(index, owner, entry.Username, action.Action, action.Target, "consumed", now)
			}

			return true, nil
		})
	})
	if err != nil && ticket.ID != "" {
		r.mu.Lock()
		delete(r.reviews, ticket.ID)
		r.mu.Unlock()
	}

	if err == nil && denied {
		err = errWorkDenied
	}

	return ticket, err
}

func (config Config) webhookAction(item *workItem) reviewedAction {
	body, _ := json.Marshal(map[string]string{"id": item.ID, "result": item.Result})
	return reviewedAction{Action: actionWebhook, Target: item.Webhook, URL: config.Sessions.Work.Webhooks[item.Webhook].URL, Input: string(body)}
}
