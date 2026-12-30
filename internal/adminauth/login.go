package adminauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
)

type transaction struct {
	kind    string
	data    any
	expires time.Time
}

type Login struct {
	config   Config
	primary  *Primary
	origin   string
	limit    int64
	mu       sync.Mutex
	pending  map[string]transaction
	sessions map[[sha256.Size]byte]time.Time
	mux      http.ServeMux
	command  string
	approval string
	approved chan struct{}
}

func NewLogin(config Config, primary *Primary, host string, limit int64) *Login {
	login := &Login{
		config: config.WithDefaults(), primary: primary, origin: "http://" + host, limit: limit,
		pending: make(map[string]transaction), sessions: make(map[[sha256.Size]byte]time.Time),
	}
	login.mux.HandleFunc("GET /auth/info", login.info)
	if config.OIDC != nil {
		login.mux.HandleFunc("POST /auth/oidc/start", login.startOIDC)
		login.mux.HandleFunc("POST /auth/oidc/finish", login.finishOIDC)
	}

	if config.PasskeysFile != "" {
		login.mux.HandleFunc("POST /auth/passkey/start", login.passkey)
		login.mux.HandleFunc("POST /auth/passkey/finish", login.passkey)
		if primary != nil {
			login.mux.HandleFunc("POST /auth/enroll/start", login.passkey)
			login.mux.HandleFunc("POST /auth/enroll/finish", login.passkey)
			login.mux.HandleFunc("POST /auth/passkey/clear", login.passkey)
		}
	}

	if primary != nil {
		login.mux.HandleFunc("POST /auth/login", login.authenticate)
		login.mux.HandleFunc("POST /auth/logout", login.logout)
		if config.Mode == RSA {
			login.mux.HandleFunc("POST /auth/challenge", login.challenge)
		}
	}

	return login
}

func (login *Login) ForCommand(command string) (string, <-chan struct{}) {
	login.command, login.approval = command, rand.Text()
	login.approved = make(chan struct{}, 1)
	return login.origin + "/#approve=" + login.approval, login.approved
}

func (login *Login) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	if login.command != "" && req.Method != http.MethodGet && req.Header.Get("X-LLMGW-CLI") != login.approval {
		denied(out)
		return
	}

	req.Body = http.MaxBytesReader(out, req.Body, login.limit)
	login.mux.ServeHTTP(out, req)
}

func respond(out http.ResponseWriter, value any) {
	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(value)
}

func denied(out http.ResponseWriter) {
	http.Error(out, "Administration sign-in failed or expired", http.StatusUnauthorized)
}

func (login *Login) info(out http.ResponseWriter, req *http.Request) {
	respond(out, map[string]any{
		"mode": login.config.Mode, "cli": login.command,
		"passkeys": login.config.PasskeysFile != "", "oidc": login.config.OIDC != nil,
	})
}

func (login *Login) begin(out http.ResponseWriter, kind string, data any) string {
	login.mu.Lock()
	defer login.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(login.pending, func(_ string, item transaction) bool { return !now.Before(item.expires) })
	if len(login.pending) >= login.config.MaxPending {
		http.Error(out, "Too many pending sign-ins", http.StatusTooManyRequests)
		return ""
	}

	id := rand.Text()
	login.pending[id] = transaction{kind: kind, data: data, expires: now.Add(time.Duration(login.config.ChallengeTTL))}
	return id
}

func (login *Login) take(kind, id string) any {
	login.mu.Lock()
	defer login.mu.Unlock()
	item := login.pending[id]
	delete(login.pending, id)
	if item.kind != kind || !time.Now().Before(item.expires) {
		return nil
	}

	return item.data
}

func (login *Login) challenge(out http.ResponseWriter, req *http.Request) {
	challenge := Challenge()
	if id := login.begin(out, RSA, challenge); id != "" {
		respond(out, map[string]string{"id": id, "challenge": challenge})
	}
}

func (login *Login) authenticate(out http.ResponseWriter, req *http.Request) {
	var input struct{ ID, Proof string }
	if json.NewDecoder(req.Body).Decode(&input) != nil {
		denied(out)
		return
	}

	switch login.config.Mode {
	case Vault:
		if login.primary.Authenticate(input.Proof) {
			login.complete(out)
			return
		}
	case RSA:
		challenge, ok := login.take(RSA, input.ID).(string)
		if ok && login.primary.Verify(challenge, input.Proof) {
			login.complete(out)
			return
		}
	}

	denied(out)
}

func (login *Login) complete(out http.ResponseWriter) {
	if login.command != "" {
		respond(out, map[string]bool{"approved": true})
		select {
		case login.approved <- struct{}{}:
		default:
		}
		return
	}

	key := "session_" + rand.Text()
	login.mu.Lock()
	now := time.Now()
	maps.DeleteFunc(login.sessions, func(_ [sha256.Size]byte, expiry time.Time) bool { return !now.Before(expiry) })
	login.sessions[sha256.Sum256([]byte(key))] = now.Add(time.Duration(login.config.SessionTTL))
	login.mu.Unlock()
	respond(out, map[string]string{"token": key})
}

func (login *Login) Authorized(key string) bool {
	login.mu.Lock()
	defer login.mu.Unlock()
	return time.Now().Before(login.sessions[sha256.Sum256([]byte(key))])
}

func (login *Login) logout(out http.ResponseWriter, req *http.Request) {
	key, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	login.mu.Lock()
	delete(login.sessions, sha256.Sum256([]byte(key)))
	login.mu.Unlock()
	out.WriteHeader(http.StatusNoContent)
}
