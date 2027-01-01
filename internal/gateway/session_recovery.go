package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type SessionRecovery struct {
	Children int       `json:"children_removed,omitempty"`
	ID       string    `json:"id"`
	Created  time.Time `json:"created_at"`
	Updated  time.Time `json:"updated_at"`
	Expires  time.Time `json:"expires_at"`
	Revision string    `json:"revision"`
	Applied  bool      `json:"applied"`
}

func (config Config) RelinkSession(store *apikey.AssistantStore, keys *apikey.Store, username, selected, revision string) ([]SessionRecovery, error) {
	if config.Sessions == nil || !store.Matches(config.AssistantVault) || keys == nil || config.ListenerAccess == nil ||
		!slices.Contains(config.ListenerAccess.effectiveScopes(username), scopeSessionRead) {
		return nil, errors.New("relink requires unlocked vaults and a named sessions:read user")
	}

	apply := revision != ""
	if apply != (selected != "") {
		return nil, errors.New("select one session ID together with --apply REVISION")
	}

	if apply {
		lock, err := store.LockSessions()
		if err != nil {
			return nil, err
		}

		defer lock.Close()
	}

	items := make([]SessionRecovery, 0)
	err := keys.WithRecoveryOwner(username, apply, func(owner string, active []string) error {
		return store.State(int64(config.Sessions.QuotaBytes), apply, func(data []byte) ([]byte, error) {
			now := time.Now().UTC()
			index, _, err := config.Sessions.decode(data, now)
			if err != nil {
				return nil, err
			}

			type childState struct {
				Revision string
				Receipt  *sessionReceipt
			}
			byParent := make(map[string]map[string]childState)
			for id, session := range index.Sessions {
				if parent := session.Conversation.Parent; parent != "" {
					if byParent[parent] == nil {
						byParent[parent] = make(map[string]childState)
					}

					byParent[parent][id] = childState{Revision: session.Conversation.Revision, Receipt: session.Receipt}
				}
			}

			for id, session := range index.Sessions {
				if session.Conversation.Parent != "" || session.Username != username || session.Owner == owner || apply && selected != id {
					continue
				}

				chat := &session.Conversation
				children := byParent[id]
				binding := sha256.Sum256(planJSON([]any{"sessions.relink", username, active, session.Owner, id, chat.Revision, chat.Expires, children}))
				review := SessionRecovery{ID: id, Children: len(children), Created: chat.Created, Updated: chat.Updated, Expires: chat.Expires,
					Revision: hex.EncodeToString(binding[:]), Applied: apply}
				items = append(items, review)
				if apply && review.Revision == revision {
					index.removeChildren(id)
					session.Owner = owner
					session.ResponseID = ""
					session.NoteDigests = nil
					session.Recalls = nil
					session.Receipt = nil
					session.Pending = nil
					session.Followups = nil
					session.ForkRequest = ""
					session.Thread = nil
					session.ToolHistory = nil
					session.Draft = nil
					chat.Revision = rand.Text()
					return json.Marshal(index)
				}
			}

			if apply {
				return nil, errors.New("session or destination changed; preview the recovery link again")
			}

			return nil, nil
		})
	})
	if err != nil {
		return nil, err
	}

	slices.SortFunc(items, func(left, right SessionRecovery) int { return strings.Compare(left.ID, right.ID) })
	return items, nil
}
