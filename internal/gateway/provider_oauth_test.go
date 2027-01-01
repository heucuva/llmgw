package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func unlockedOAuthFixture(t *testing.T, origin string) Config {
	t.Helper()
	config := providerOAuthFixture(t, origin)
	account := config.ProviderAccounts["team"]
	account.BaseURL = origin + "/v1"
	config.ProviderAccounts["team"] = account
	config.Model(DefaultName).BaseURL = account.BaseURL
	if err := config.ProviderVault.InitProviders(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.ProviderVault.OpenProviders(nil)
	if err != nil || config.BindProviderStore(store) != nil {
		t.Fatal("cannot open provider vault")
	}

	return config
}

func TestProviderOAuthFailures(t *testing.T) {
	for _, test := range []struct {
		mode  string
		state string
	}{
		{"expired", "expired"}, {"invalid_grant", "missing_key"}, {"rate", "ready"},
		{"redirect", "ready"}, {"scope", "ready"}, {"oversized", "ready"},
		{"remove", "missing_key"}, {"disabled", "disabled"}, {"timeout", "ready"},
	} {
		t.Run(test.mode, func(t *testing.T) {
			var calls atomic.Int32
			var config Config
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/token" || calls.Add(1) != 1 {
					t.Error("unexpected provider call")
					return
				}

				out.Header().Set("Content-Type", "application/json")
				switch test.mode {
				case "rate":
					out.WriteHeader(http.StatusTooManyRequests)
					io.WriteString(out, `{"error":"temporarily_unavailable","error_description":"fixture-private"}`)
				case "invalid_grant":
					out.WriteHeader(http.StatusBadRequest)
					io.WriteString(out, `{"error":"invalid_grant","error_description":"fixture-private"}`)
				case "scope":
					io.WriteString(out, `{"token_type":"Bearer","access_token":"fixture-private","expires_in":60,"scope":"admin"}`)
				case "remove":
					if err := config.SetProviderKey("team", nil); err != nil {
						t.Error(err)
					}

					io.WriteString(out, `{"token_type":"Bearer","access_token":"fixture-private","expires_in":60}`)
				case "redirect":
					http.Redirect(out, req, "/redirect", http.StatusTemporaryRedirect)
				case "oversized":
					fmt.Fprintf(out, `{"token_type":"Bearer","access_token":"%s","expires_in":60}`, strings.Repeat("x", 1024))
				case "timeout":
					io.Copy(io.Discard, req.Body)
					<-req.Context().Done()
				default:
					t.Error("unavailable account contacted issuer")
				}
			}))
			defer server.Close()
			config = unlockedOAuthFixture(t, server.URL)
			config.Runtime.RequestTimeout = units.Duration(time.Second)
			config.Runtime.ReplyBytes = 512
			account := config.ProviderAccounts["team"]
			account.Disabled = test.mode == "disabled"
			config.ProviderAccounts["team"] = account
			refresh := []byte("fixture-refresh")
			if test.mode == "expired" {
				refresh = nil
			}

			if err := config.storeProviderCredential("team", account, []byte("fixture-old"), refresh, time.Now().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}

			policy := config.providerPolicy()
			worker := Endpoint{Target: config.Model(DefaultName).Target, accounts: policy}
			key, err := worker.providerKey(t.Context())
			if key != "" || err == nil || strings.Contains(err.Error(), "fixture-") {
				t.Fatal("failed grant exposed sensitive data or returned an access token")
			}

			policy.refresh()
			if got := policy.state("team", time.Now()); got != test.state {
				t.Fatalf("state %s, want %s", got, test.state)
			}

			if test.mode != "expired" && test.mode != "disabled" && calls.Load() != 1 {
				t.Fatal("missing renewal attempt")
			}
		})
	}
}

func TestProviderOAuthPrompt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		fmt.Fprint(out, `{"device_code":"fixture-private","user_code":"AB-CD","verification_uri":"https://other.example/activate","expires_in":600}`)
	}))
	defer server.Close()
	config := unlockedOAuthFixture(t, server.URL)
	if err := config.LoginProvider(t.Context(), "team", func(string, string) error {
		t.Fatal("untrusted verification link reached the prompt")
		return nil
	}); err == nil || strings.Contains(err.Error(), "fixture-") {
		t.Fatal("invalid device response not rejected safely")
	}
}

func TestProviderOAuthRefresh(t *testing.T) {
	var refreshes, revocations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		if req.Method != http.MethodPost || req.PostFormValue("client_id") != "fixture-client" || req.Header.Get("Authorization") != "" {
			t.Error("wrong OAuth client")
		}

		switch req.URL.Path {
		case "/token":
			if refreshes.Add(1) != 1 || req.PostFormValue("grant_type") != "refresh_token" || req.PostFormValue("refresh_token") != "original" {
				t.Error("unexpected renewal")
			}

			io.WriteString(out, `{"access_token":"renewed","token_type":"Bearer","refresh_token":"rotated","expires_in":3600}`)
		case "/revoke":
			if req.PostFormValue("token_type_hint") != "refresh_token" || req.PostFormValue("token") != "rotated" {
				t.Error("did not revoke rotated refresh token")
			}

			if revocations.Add(1) == 1 {
				out.WriteHeader(http.StatusServiceUnavailable)
			}
		default:
			t.Error("unexpected contact")
		}
	}))
	defer server.Close()
	config := unlockedOAuthFixture(t, server.URL)
	account := config.ProviderAccounts["team"]
	if err := config.storeProviderCredential("team", account, []byte("old"), []byte("original"), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	if status := handler.Status().ProviderAccounts["team"]; !status.Renewable || status.AccessExpiresAt.After(time.Now()) || refreshes.Load() != 0 {
		t.Fatal("status or startup contacted provider or lost grant details")
	}

	var group sync.WaitGroup
	for range 6 {
		group.Go(func() {
			worker := Endpoint{Target: config.Model(DefaultName).Target, accounts: config.providerPolicy()}
			key, err := worker.providerKey(t.Context())
			if err != nil || key != "renewed" {
				t.Error("concurrent request did not obtain renewed grant")
			}
		})
	}

	group.Wait()
	if refreshes.Load() != 1 || config.RevokeProvider(t.Context(), "team") == nil {
		t.Fatal("missing refresh or failed revocation was accepted")
	}

	if status := handler.Status().ProviderAccounts["team"]; !status.Renewable || !status.AccessExpiresAt.After(time.Now()) {
		t.Fatal("failed revocation discarded the rotated grant")
	}

	if config.RevokeProvider(t.Context(), "team") != nil || revocations.Load() != 2 || handler.Status().ProviderAccounts["team"].State != "missing_key" {
		t.Fatal("revocation did not clear local grant")
	}
}

func TestProviderOAuthLogin(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/v1/models" {
			if req.Header.Get("Authorization") != "Bearer fixture-access" {
				t.Error("missing grant")
			}

			io.WriteString(out, `{"data":[{"id":"fixture"}]}`)
			return
		}

		if req.Method != http.MethodPost || req.URL.RawQuery != "" || req.Header.Get("Authorization") != "" ||
			req.PostFormValue("client_id") != "fixture-client" || req.PostForm.Has("client_secret") {
			t.Error("invalid public client credentials")
		}

		switch req.URL.Path {
		case "/device":
			if req.PostFormValue("scope") != "models:read offline_access" {
				t.Error("missing configured scopes")
			}

			fmt.Fprintf(out, `{"device_code":"fixture-device","user_code":"AB-CD","verification_uri":"http://%s/activate","expires_in":300,"interval":1}`, req.Host)
		case "/token":
			if req.PostFormValue("device_code") != "fixture-device" || req.PostFormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
				t.Error("wrong device grant")
			}

			switch calls.Add(1) {
			case 1:
				out.WriteHeader(http.StatusBadRequest)
				io.WriteString(out, `{"error":"authorization_pending"}`)
			case 2:
				io.WriteString(out, `{"access_token":"fixture-access","token_type":"Bearer","expires_in":3600,"refresh_token":"fixture-refresh","scope":"offline_access models:read"}`)
			default:
				out.WriteHeader(http.StatusBadRequest)
				io.WriteString(out, `{"error":"access_denied","error_description":"fixture-sensitive"}`)
			}
		default:
			t.Error("unexpected provider contact")
		}
	}))
	defer server.Close()
	config := unlockedOAuthFixture(t, server.URL)
	if config.SetProviderKey("team", []byte("dummy")) == nil {
		t.Fatal("OAuth account accepted static key")
	}

	prompt := func(uri, code string) error {
		if uri != server.URL+"/activate" || code != "AB-CD" {
			t.Fatal("unexpected verification prompt")
		}

		return nil
	}
	if err := config.LoginProvider(t.Context(), "team", prompt); err != nil {
		t.Fatal(err)
	}

	if err := config.LoginProvider(t.Context(), "team", prompt); err == nil || !strings.Contains(err.Error(), "denied") || strings.Contains(err.Error(), "fixture-") {
		t.Fatal("unexpected rejection diagnostics")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := config.LoginProvider(ctx, "team", func(string, string) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || calls.Load() != 3 {
		t.Fatal("canceled sign-in attempted to poll")
	}

	data, err := os.ReadFile(config.ProviderVault.Vault)
	if err != nil || bytes.Contains(data, []byte("fixture-")) {
		t.Fatal("unexpected provider vault contents")
	}

	if _, err := config.DiscoverModels(t.Context(), DefaultName); err != nil {
		t.Fatal(err)
	}

	config.ProviderAccounts["team"].OAuth.ClientID = "other-client"
	if _, err := config.DiscoverModels(t.Context(), DefaultName); err == nil {
		t.Fatal("old grant valid for different OAuth settings")
	}
}
