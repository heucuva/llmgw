package adminauth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const Callback = "/auth/callback"

type authorization struct {
	client   oauth2.Config
	provider *oidc.Provider
	nonce    string
	verifier string
}

func (login *Login) Callback(req *http.Request) bool {
	return login.config.OIDC != nil && req.Method == http.MethodGet && req.URL.Path == Callback
}

func (login *Login) startOIDC(out http.ResponseWriter, req *http.Request) {
	settings := login.config.OIDC
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(login.config.ChallengeTTL))
	defer cancel()
	provider, err := oidc.NewProvider(ctx, settings.Issuer)
	if err != nil {
		http.Error(out, "Identity provider unavailable", http.StatusBadGateway)
		return
	}

	endpoint := provider.Endpoint()
	var metadata struct {
		Keys string `json:"jwks_uri"`
	}
	if provider.Claims(&metadata) != nil || !strings.HasPrefix(endpoint.AuthURL, "https://") || !strings.HasPrefix(endpoint.TokenURL, "https://") || !strings.HasPrefix(metadata.Keys, "https://") {
		http.Error(out, "Expected HTTPS identity provider endpoints", http.StatusBadGateway)
		return
	}

	if settings.SecretEnv == "" {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	} else if os.Getenv(settings.SecretEnv) == "" {
		http.Error(out, "Identity provider client secret unavailable", http.StatusServiceUnavailable)
		return
	}

	flow := authorization{
		client: oauth2.Config{
			ClientID: settings.ClientID, Endpoint: endpoint, Scopes: []string{oidc.ScopeOpenID},
			RedirectURL: login.origin + Callback,
		},
		provider: provider, nonce: rand.Text(), verifier: oauth2.GenerateVerifier(),
	}
	if state := login.begin(out, "oidc", flow); state != "" {
		address := flow.client.AuthCodeURL(state, oidc.Nonce(flow.nonce), oauth2.S256ChallengeOption(flow.verifier))
		respond(out, map[string]string{"url": address, "state": state})
	}
}

func (login *Login) finishOIDC(out http.ResponseWriter, req *http.Request) {
	var input struct{ State, Code string }
	if json.NewDecoder(req.Body).Decode(&input) != nil || input.Code == "" {
		denied(out)
		return
	}

	flow, ok := login.take("oidc", input.State).(authorization)
	if !ok {
		denied(out)
		return
	}

	settings := login.config.OIDC
	if settings.SecretEnv != "" {
		flow.client.ClientSecret = os.Getenv(settings.SecretEnv)
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(login.config.ChallengeTTL))
	defer cancel()
	token, err := flow.client.Exchange(ctx, input.Code, oauth2.VerifierOption(flow.verifier))
	if err != nil {
		denied(out)
		return
	}

	raw, _ := token.Extra("id_token").(string)
	verifier := flow.provider.VerifierContext(ctx, &oidc.Config{ClientID: settings.ClientID})
	identity, err := verifier.Verify(ctx, raw)
	if err != nil || identity.Nonce != flow.nonce || !slices.Contains(settings.Subjects, identity.Subject) {
		denied(out)
		return
	}

	login.complete(out)
}
