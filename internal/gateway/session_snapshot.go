package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type SnapshotPolicy struct {
	TTL       units.Duration `json:"ttl"`
	MaxGrants int            `json:"max_grants"`
}

type snapshotGrant struct {
	ID        string    `json:"id"`
	Recipient string    `json:"recipient"`
	Turns     int       `json:"turns"`
	Expires   time.Time `json:"expires_at"`
	session   string
	owner     string
	author    string
	reader    string
}

func snapshotTarget(id string) string {
	return "/v1/sessions/" + id + "/shares/"
}

func (queue *shareApprovals) revokeSnapshots(session, recipient string) {
	if queue == nil {
		return
	}

	queue.mu.Lock()
	defer queue.mu.Unlock()
	prefix := snapshotTarget(session)
	for id, item := range queue.items {
		if strings.HasPrefix(item.Target, prefix) && (recipient == "" || item.Target == prefix+recipient) {
			delete(queue.items, id)
		}
	}

	for id, grant := range queue.grants {
		if grant.session == session && (recipient == "" || grant.Recipient == recipient) {
			delete(queue.grants, id)
		}
	}
}

func (queue *shareApprovals) snapshots(session string, now time.Time) []snapshotGrant {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	items := make([]snapshotGrant, 0)
	for id, grant := range queue.grants {
		if !grant.Expires.After(now) {
			delete(queue.grants, id)
		} else if grant.session == session {
			items = append(items, grant)
		}
	}

	slices.SortFunc(items, func(left, right snapshotGrant) int { return strings.Compare(left.Recipient, right.Recipient) })
	return items
}

func (queue *shareApprovals) grantSnapshot(grant snapshotGrant, limit int, now time.Time) error {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if queue.grants == nil {
		queue.grants = make(map[string]snapshotGrant)
	}

	for id, current := range queue.grants {
		if !current.Expires.After(now) || current.session == grant.session && current.Recipient == grant.Recipient {
			delete(queue.grants, id)
		}
	}

	if len(queue.grants) >= limit {
		return errApprovalFull
	}

	for id, approval := range queue.items {
		if approval.Target == snapshotTarget(grant.session)+grant.Recipient {
			delete(queue.items, id)
		}
	}

	queue.grants[grant.ID] = grant
	return nil
}

func (handler *Handler) shareSession(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id, recipient := req.PathValue("id"), req.PathValue("recipient")
	queue := handler.shares
	var result any
	var err error
	if req.Method != http.MethodPost {
		err = handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
			session := index.Sessions[id]
			if session == nil || session.Owner != owner || session.Username != entry.Username {
				return false, errSessionMissing
			}

			if req.Method == http.MethodDelete {
				queue.revokeSnapshots(id, recipient)
			} else {
				result = map[string]any{"data": queue.snapshots(id, now)}
			}

			return false, nil
		})
	} else {
		if recipient == entry.Username || !handler.router.permissions.allows(recipient, scopeSessionRead) {
			writeError(out, http.StatusBadRequest, "invalid snapshot recipient")
			return
		}

		options := handler.router.options
		policy := *handler.config.Sessions
		err = options.Keys.WithSharingOwners(entry, recipient, func(owner, reader string, entries []apikey.Entry) error {
			return policy.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
				if device, ok := req.Context().Value(pairedKey{}).(pairedDevice); ok && (req.Context().Err() != nil || device.match(index, owner) != nil) {
					return false, errDevice
				}
				if grant, ok := req.Context().Value(webChatKey{}).(webChatGrant); ok && !grant.valid(owner, now) {
					return false, errWebChatDenied
				}
				session := index.Sessions[id]
				if session == nil || session.Owner != owner || session.Username != entry.Username || reader == "" {
					return false, errSessionMissing
				}

				chat := session.Conversation
				if chat.Parent != "" {
					return false, errChildReadOnly
				}

				if !sessionMatch(req, chat) {
					return false, errSessionChanged
				}

				if len(chat.Turns) == 0 {
					return false, errApprovalDenied
				}

				change := shareChange{SharedWith: []string{recipient}, Revision: chat.Revision, Turns: len(chat.Turns), Lifetime: policy.Sharing.TTL}
				approval, err := queue.request(entry, "sessions.snapshot", snapshotTarget(id)+recipient, change,
					[]string{owner, reader}, req.Header.Values(approvalHeader), entries)
				if err != nil {
					result = approval
					return false, err
				}

				expires := now.Add(time.Duration(policy.Sharing.TTL))
				if chat.Expires.Before(expires) {
					expires = chat.Expires
				}

				grant := snapshotGrant{ID: rand.Text(), Recipient: recipient, Turns: len(chat.Turns), Expires: expires,
					session: id, owner: owner, author: entry.Username, reader: reader}
				result = grant
				return false, queue.grantSnapshot(grant, policy.Sharing.MaxGrants, now)
			})
		})
	}

	switch {
	case errors.Is(err, errApprovalPending):
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(http.StatusAccepted)
	case errors.Is(err, errApprovalDenied):
		writeError(out, http.StatusForbidden, errApprovalDenied.Error())
		return
	case errors.Is(err, errApprovalFull):
		writeError(out, http.StatusTooManyRequests, "snapshot or approval limit reached")
		return
	case err != nil:
		sessionError(out, err)
		return
	case req.Method == http.MethodDelete:
		out.WriteHeader(http.StatusNoContent)
		return
	default:
		out.Header().Set("Content-Type", "application/json")
	}

	json.NewEncoder(out).Encode(result)
}

func (handler *Handler) readSnapshot(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	grant, turns, err := handler.snapshotTurns(entry, req.PathValue("grant"))
	if err != nil {
		sessionError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(map[string]any{"turns": turns, "expires_at": grant.Expires})
}

func (handler *Handler) snapshotTurns(entry apikey.Entry, id string) (snapshotGrant, []sessionTurn, error) {
	queue := handler.shares
	queue.mu.Lock()
	grant, ok := queue.grants[id]
	queue.mu.Unlock()
	if !ok || grant.Recipient != entry.Username || !grant.Expires.After(time.Now()) {
		return grant, nil, errSessionMissing
	}

	options := handler.router.options
	var turns []sessionTurn
	err := options.Keys.WithSharingOwners(entry, grant.author, func(reader, author string, entries []apikey.Entry) error {
		return handler.config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
			queue.mu.Lock()
			defer queue.mu.Unlock()
			session := index.Sessions[grant.session]
			if queue.grants[grant.ID] != grant || !grant.Expires.After(now) || grant.reader != reader || grant.owner != author ||
				session == nil || session.Owner != author || session.Username != grant.author || len(session.Conversation.Turns) < grant.Turns {
				return false, errSessionMissing
			}

			turns = session.Conversation.Turns[:grant.Turns]
			return false, nil
		})
	})
	return grant, turns, err
}
