package adminauth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gofrs/flock"
	"github.com/heucuva/go-llmgw/internal/profile"
)

type account struct {
	ID          []byte                `json:"id"`
	Credentials []webauthn.Credential `json:"credentials"`
}

func (user account) WebAuthnID() []byte                         { return user.ID }
func (user account) WebAuthnName() string                       { return "llmgw" }
func (user account) WebAuthnDisplayName() string                { return "llmgw administrator" }
func (user account) WebAuthnCredentials() []webauthn.Credential { return user.Credentials }

type ceremony struct {
	session *webauthn.SessionData
	owner   [sha256.Size]byte
}

func (login *Login) passkey(out http.ResponseWriter, req *http.Request) {
	enroll := strings.HasPrefix(req.URL.Path, "/auth/enroll/")
	reset := req.URL.Path == "/auth/passkey/clear"
	var owner [sha256.Size]byte
	kind := "passkey"
	if enroll || reset {
		key, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok || !login.Authorized(key) {
			denied(out)
			return
		}

		kind, owner = "enroll", sha256.Sum256([]byte(key))
	}

	path := login.config.PasskeysFile
	lock := flock.New(path + ".lock")
	locked, err := lock.TryLock()
	if err != nil || !locked {
		http.Error(out, "Passkey store unavailable", http.StatusServiceUnavailable)
		return
	}

	defer lock.Close()
	var user account
	data, err := os.ReadFile(path)
	fresh := errors.Is(err, os.ErrNotExist)
	if fresh && (enroll || reset) {
		user.ID = []byte(rand.Text())
	} else if err != nil || json.Unmarshal(data, &user) != nil || len(user.ID) == 0 || len(user.Credentials) == 0 {
		http.Error(out, "No enrolled passkey available", http.StatusUnauthorized)
		return
	}

	if reset {
		if !fresh && os.Remove(path) != nil {
			http.Error(out, "Could not remove passkeys", http.StatusInternalServerError)
			return
		}

		respond(out, map[string]bool{"cleared": true})
		return
	}

	ttl := time.Duration(login.config.ChallengeTTL)
	timeout := webauthn.TimeoutConfig{Timeout: ttl, TimeoutUVD: ttl, Enforce: true}
	client, err := webauthn.New(&webauthn.Config{
		RPID: "localhost", RPDisplayName: "llmgw", RPOrigins: []string{login.origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			UserVerification: protocol.VerificationRequired, ResidentKey: protocol.ResidentKeyRequirementRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{Login: timeout, Registration: timeout},
	})
	if err != nil {
		http.Error(out, "Cannot initialize WebAuthn", http.StatusInternalServerError)
		return
	}

	if strings.HasSuffix(req.URL.Path, "/start") {
		var options any
		var session *webauthn.SessionData
		if enroll {
			options, session, err = client.BeginRegistration(user, webauthn.WithExclusions(webauthn.Credentials(user.Credentials).CredentialDescriptors()))
		} else {
			options, session, err = client.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
		}

		if err != nil {
			denied(out)
			return
		}

		if id := login.begin(out, kind, ceremony{session: session, owner: owner}); id != "" {
			respond(out, map[string]any{"id": id, "options": options})
		}
		return
	}

	flow, ok := login.take(kind, req.Header.Get("X-LLMGW-Challenge")).(ceremony)
	if !ok || flow.owner != owner {
		denied(out)
		return
	}

	if fresh {
		user.ID = flow.session.UserID
	}

	var credential *webauthn.Credential
	if enroll {
		credential, err = client.FinishRegistration(user, *flow.session, req)
	} else {
		credential, err = client.FinishLogin(user, *flow.session, req)
	}

	if err != nil || credential.Authenticator.CloneWarning {
		denied(out)
		return
	}

	index := slices.IndexFunc(user.Credentials, func(item webauthn.Credential) bool { return bytes.Equal(item.ID, credential.ID) })
	if enroll && index < 0 {
		user.Credentials = append(user.Credentials, *credential)
	} else if !enroll && index >= 0 {
		user.Credentials[index] = *credential
	} else {
		denied(out)
		return
	}

	document := profile.Document{Settings: user}
	if err := document.Write(path, fresh); err != nil {
		http.Error(out, "Could not save passkey", http.StatusInternalServerError)
		return
	}

	if enroll {
		respond(out, map[string]bool{"enrolled": true})
		return
	}

	login.complete(out)
}
