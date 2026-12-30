package adminauth

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
)

const testHost = "localhost:8081"

func post(t *testing.T, login *Login, path string, data any, headers map[string]string, want int) map[string]any {
	t.Helper()
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, login.origin+"/auth/"+path, bytes.NewReader(body))
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	out := httptest.NewRecorder()
	login.ServeHTTP(out, req)
	if out.Code != want {
		t.Fatalf("%s: got %d, want %d", path, out.Code, want)
	}

	var result map[string]any
	if want == http.StatusOK {
		if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}

	return result
}

func TestOIDC(t *testing.T) {
	private, err := rsa.GenerateKey(rand.Reader, minRSABits)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: private}, nil)
	if err != nil {
		t.Fatal(err)
	}

	const clientID = "llmgw-test"
	type grant struct{ nonce, challenge, subject string }
	issued := make(chan grant, 1)
	provider := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		issuer := "https://" + req.Host
		switch req.URL.Path {
		case "/.well-known/openid-configuration":
			respond(out, map[string]string{
				"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
				"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
			})
		case "/keys":
			respond(out, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &private.PublicKey, Use: "sig"}}})
		case "/token":
			current := <-issued
			if req.FormValue("code") != "test-code" || oauth2.S256ChallengeFromVerifier(req.FormValue("code_verifier")) != current.challenge {
				t.Error("authorization code or PKCE mismatch")
			}

			signed, err := jwt.Signed(signer).Claims(map[string]any{
				"iss": issuer, "aud": clientID, "sub": current.subject,
				"nonce": current.nonce, "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(),
			}).Serialize()
			if err != nil {
				t.Error(err)
			}

			respond(out, map[string]string{"access_token": "test", "token_type": "Bearer", "id_token": signed})
		default:
			http.NotFound(out, req)
		}
	}))
	defer provider.Close()
	config := Config{Mode: RSA, OIDC: &Provider{Issuer: provider.URL, ClientID: clientID, Subjects: []string{"operator"}}}
	login := NewLogin(config, &Primary{}, testHost, 4096)
	ctx := oidc.ClientContext(t.Context(), provider.Client())
	request := func(path string, input any, want int) map[string]string {
		t.Helper()
		body, _ := json.Marshal(input)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, login.origin+"/auth/oidc/"+path, bytes.NewReader(body))
		out := httptest.NewRecorder()
		login.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("OIDC %s: got %d, want %d", path, out.Code, want)
		}

		var result map[string]string
		if want == http.StatusOK {
			if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}

		return result
	}
	for _, subject := range []string{"operator", "unlisted"} {
		start := request("start", nil, http.StatusOK)
		address, err := url.Parse(start["url"])
		if err != nil {
			t.Fatal(err)
		}

		query := address.Query()
		if query.Get("redirect_uri") != login.origin+Callback || query.Get("code_challenge_method") != "S256" || query.Get("nonce") == "" || query.Get("state") != start["state"] {
			t.Fatal("unexpected authorization request")
		}

		issued <- grant{nonce: query.Get("nonce"), challenge: query.Get("code_challenge"), subject: subject}
		input := map[string]string{"state": start["state"], "code": "test-code"}
		if subject == "operator" {
			result := request("finish", input, http.StatusOK)
			if !login.Authorized(result["token"]) {
				t.Fatal("expected admin session")
			}
		} else {
			request("finish", input, http.StatusUnauthorized)
		}

		request("finish", input, http.StatusUnauthorized)
	}
}
