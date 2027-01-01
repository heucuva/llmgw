package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type NotificationPolicy struct {
	CodeTTL     units.Duration `json:"code_ttl"`
	GrantTTL    units.Duration `json:"grant_ttl"`
	MaxClients  int            `json:"max_clients"`
	MaxMessages int            `json:"max_messages"`
	TextBytes   units.ByteSize `json:"text_bytes"`
}

func (policy NotificationPolicy) validate(access *ListenerAccess) error {
	if access == nil || policy.CodeTTL <= 0 || policy.GrantTTL <= 0 || policy.MaxClients < 1 || policy.MaxMessages < 1 || policy.TextBytes < 1 {
		return errors.New("notifications requires listener_access and positive code_ttl, grant_ttl, max_clients, max_messages and text_bytes")
	}

	return nil
}

var (
	errNotifyFull    = errors.New("notification capacity reached")
	errNotifyName    = errors.New("notification client name already in use")
	errNotifyDenied  = errors.New("notification authorization required")
	errNotifyMissing = errors.New("notification client or message unavailable")
	errNotifyLarge   = errors.New("notification exceeds text_bytes")
)

type notificationHub struct {
	requests sync.Mutex
	policy   NotificationPolicy
	clients  map[string]*notificationClient
}

type notificationClient struct {
	notificationInfo
	entry  apikey.Entry
	digest [sha256.Size]byte
	inbox  []notificationMessage
}

type notificationInfo struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Paired  bool      `json:"paired"`
	Expires time.Time `json:"expires_at"`
}

type notificationMessage struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created_at"`
	Text    string    `json:"text"`
}

func newNotificationHub(policy NotificationPolicy) *notificationHub {
	return &notificationHub{policy: policy, clients: make(map[string]*notificationClient)}
}

func (hub *notificationHub) prune(active map[string]apikey.Entry, now time.Time) {
	maps.DeleteFunc(hub.clients, func(_ string, client *notificationClient) bool {
		entry, ok := active[client.entry.ID]
		return !ok || entry.Username != client.entry.Username || entry.Expired(now) || !now.Before(client.Expires)
	})
}

func (client *notificationClient) authorize(now time.Time, ttl units.Duration) string {
	client.Expires = now.Add(time.Duration(ttl))
	if expires := client.entry.Expires; !expires.IsZero() && expires.Before(client.Expires) {
		client.Expires = expires
	}

	secret := rand.Text()
	client.digest = sha256.Sum256([]byte(secret))
	return secret
}

func (hub *notificationHub) list(entry apikey.Entry) []notificationInfo {
	items := make([]notificationInfo, 0)
	for _, client := range hub.clients {
		if client.entry.ID == entry.ID {
			items = append(items, client.notificationInfo)
		}
	}

	slices.SortFunc(items, func(left, right notificationInfo) int { return strings.Compare(left.Name, right.Name) })
	return items
}

func (hub *notificationHub) issue(entry apikey.Entry, name string, now time.Time) (notificationInfo, string, error) {
	if entry.Username == "" || entry.ID == "" || entry.Expired(now) {
		return notificationInfo{}, "", errNotifyDenied
	}

	items := hub.list(entry)
	for _, item := range items {
		if item.Name == name {
			return notificationInfo{}, "", errNotifyName
		}
	}

	if len(items) >= hub.policy.MaxClients {
		return notificationInfo{}, "", errNotifyFull
	}

	client := &notificationClient{entry: entry, notificationInfo: notificationInfo{ID: rand.Text(), Name: name}}
	code := client.authorize(now, hub.policy.CodeTTL)
	hub.clients[client.ID] = client
	return client.notificationInfo, code, nil
}

func (hub *notificationHub) lookup(secret string, paired bool) *notificationClient {
	digest := sha256.Sum256([]byte(secret))
	for _, client := range hub.clients {
		if client.Paired == paired && client.digest == digest {
			return client
		}
	}

	return nil
}

func (hub *notificationHub) redeem(code string, now time.Time) (notificationInfo, string, error) {
	client := hub.lookup(code, false)
	if client == nil || !now.Before(client.Expires) {
		return notificationInfo{}, "", errNotifyDenied
	}

	client.Paired = true
	grant := client.authorize(now, hub.policy.GrantTTL)
	return client.notificationInfo, grant, nil
}

func (hub *notificationHub) send(entry apikey.Entry, id, text string, now time.Time) (string, error) {
	client := hub.clients[id]
	if client == nil || client.entry.ID != entry.ID || !client.Paired || !now.Before(client.Expires) {
		return "", errNotifyMissing
	}

	if units.ByteSize(len(text)) > hub.policy.TextBytes {
		return "", errNotifyLarge
	}

	if len(client.inbox) >= hub.policy.MaxMessages {
		return "", errNotifyFull
	}

	item := notificationMessage{ID: rand.Text(), Created: now, Text: text}
	client.inbox = append(client.inbox, item)
	return item.ID, nil
}

func (client *notificationClient) acknowledge(id string) error {
	for index, item := range client.inbox {
		if item.ID == id {
			client.inbox = slices.Delete(client.inbox, index, index+1)
			return nil
		}
	}

	return errNotifyMissing
}
