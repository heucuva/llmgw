package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"maps"
	"net/netip"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type WebChatPolicy struct {
	Listen    string         `json:"listen"`
	CodeTTL   units.Duration `json:"code_ttl"`
	GrantTTL  units.Duration `json:"grant_ttl"`
	MaxCodes  int            `json:"max_codes"`
	MaxGrants int            `json:"max_grants"`
}

func (policy WebChatPolicy) validate(listener string) error {
	address, err := netip.ParseAddrPort(policy.Listen)
	primary, _ := netip.ParseAddrPort(listener)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.String() != policy.Listen ||
		address.Port() == 0 || address.Port() == primary.Port() {
		return errors.New("sessions.webchat.listen must be a numeric loopback address with a separate port")
	}

	if policy.CodeTTL <= 0 || policy.GrantTTL <= 0 || policy.MaxCodes < 1 || policy.MaxGrants < 1 {
		return errors.New("sessions.webchat requires positive code_ttl, grant_ttl, max_codes and max_grants")
	}

	return nil
}

type webChatAccess struct {
	mu     sync.Mutex
	policy WebChatPolicy
	codes  map[[sha256.Size]byte]webChatIdentity
	grants map[[sha256.Size]byte]webChatGrant
}

type webChatIdentity struct {
	entry   apikey.Entry
	owner   string
	expires time.Time
}

type webChatGrant struct {
	webChatIdentity
	ctx    context.Context
	cancel context.CancelFunc
}

func (grant webChatGrant) valid(owner string, now time.Time) bool {
	return owner == grant.owner && grant.ctx.Err() == nil && now.Before(grant.expires)
}

var (
	errWebChatFull   = errors.New("webchat capacity reached")
	errWebChatDenied = errors.New("webchat sign-in required")
)

func newWebChatAccess(policy WebChatPolicy) *webChatAccess {
	return &webChatAccess{policy: policy, codes: make(map[[sha256.Size]byte]webChatIdentity), grants: make(map[[sha256.Size]byte]webChatGrant)}
}

func (access *webChatAccess) prune(now time.Time) {
	maps.DeleteFunc(access.codes, func(_ [sha256.Size]byte, identity webChatIdentity) bool {
		return !now.Before(identity.expires)
	})
	for digest, grant := range access.grants {
		if !now.Before(grant.expires) {
			grant.cancel()
			delete(access.grants, digest)
		}
	}
}

func (access *webChatAccess) issue(entry apikey.Entry, owner string, now time.Time) (string, time.Time, error) {
	if entry.Expired(now) || entry.ID == "" || owner == "" {
		return "", time.Time{}, errWebChatDenied
	}

	access.mu.Lock()
	defer access.mu.Unlock()
	access.prune(now)
	if len(access.codes) >= access.policy.MaxCodes {
		return "", time.Time{}, errWebChatFull
	}

	expires := now.Add(time.Duration(access.policy.CodeTTL))
	if !entry.Expires.IsZero() && entry.Expires.Before(expires) {
		expires = entry.Expires
	}

	code := rand.Text()
	access.codes[sha256.Sum256([]byte(code))] = webChatIdentity{entry: entry, owner: owner, expires: expires}
	return code, expires, nil
}

func (access *webChatAccess) redeem(code string, now time.Time) (string, webChatGrant, error) {
	access.mu.Lock()
	defer access.mu.Unlock()
	access.prune(now)
	digest := sha256.Sum256([]byte(code))
	identity, found := access.codes[digest]
	if !found {
		return "", webChatGrant{}, errWebChatDenied
	}

	if len(access.grants) >= access.policy.MaxGrants {
		return "", webChatGrant{}, errWebChatFull
	}

	delete(access.codes, digest)
	identity.expires = now.Add(time.Duration(access.policy.GrantTTL))
	if expiry := identity.entry.Expires; !expiry.IsZero() && expiry.Before(identity.expires) {
		identity.expires = expiry
	}

	ctx, cancel := context.WithDeadline(context.Background(), identity.expires)
	grant := webChatGrant{webChatIdentity: identity, ctx: ctx, cancel: cancel}
	token := rand.Text()
	access.grants[sha256.Sum256([]byte(token))] = grant
	return token, grant, nil
}

func (access *webChatAccess) lookup(token string) (webChatGrant, bool) {
	access.mu.Lock()
	defer access.mu.Unlock()
	digest := sha256.Sum256([]byte(token))
	grant, ok := access.grants[digest]
	if !ok {
		return webChatGrant{}, false
	}

	if grant.ctx.Err() != nil || !time.Now().Before(grant.expires) {
		grant.cancel()
		delete(access.grants, digest)
		return webChatGrant{}, false
	}

	return grant, true
}

func (access *webChatAccess) revoke(token string) {
	access.mu.Lock()
	defer access.mu.Unlock()
	digest := sha256.Sum256([]byte(token))
	if grant, ok := access.grants[digest]; ok {
		grant.cancel()
		delete(access.grants, digest)
	}
}

func (access *webChatAccess) reset() {
	access.mu.Lock()
	defer access.mu.Unlock()
	for _, grant := range access.grants {
		grant.cancel()
	}

	clear(access.codes)
	clear(access.grants)
}
