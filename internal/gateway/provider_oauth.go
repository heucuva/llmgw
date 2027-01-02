package gateway

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

type ProviderOAuth struct {
	Issuer         string   `json:"issuer"`
	DeviceEndpoint string   `json:"device_endpoint"`
	TokenEndpoint  string   `json:"token_endpoint"`
	RevokeEndpoint string   `json:"revoke_endpoint,omitempty"`
	ClientID       string   `json:"client_id"`
	Scopes         []string `json:"scopes"`
}

var oauthScope = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]+$`)
var oauthBearer = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)

func oauthLoopback(endpoint *url.URL) bool {
	return net.ParseIP(endpoint.Hostname()).IsLoopback() || strings.EqualFold(endpoint.Hostname(), "localhost")
}

func oauthURL(raw, port string) *url.URL {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" ||
		endpoint.ForceQuery || strings.Contains(raw, "#") || endpoint.Port() != "" && !validPort(endpoint.Port()) {
		return nil
	}

	local := oauthLoopback(endpoint)
	if local && port != "" && endpoint.Port() == port || endpoint.Scheme != "https" && !(local && endpoint.Scheme == "http") {
		return nil
	}

	return endpoint
}

func (account ProviderAccount) validateOAuth(port string) error {
	settings := account.OAuth
	target := Target{Protocol: account.Protocol, BaseURL: account.BaseURL}
	bearer := account.Protocol == "" || target.ValidHostedChatURL() && account.Protocol != AzureOpenAIChat && account.Protocol != FoundryChat
	if !account.Vault || !bearer || oauthURL(account.BaseURL, port) == nil {
		return errors.New("requires a vault-backed bearer HTTPS or loopback account")
	}

	issuer := oauthURL(settings.Issuer, port)
	if issuer == nil {
		return errors.New("expected an HTTPS or loopback issuer without credentials, query or fragment")
	}

	endpoints := []string{settings.DeviceEndpoint, settings.TokenEndpoint}
	if settings.RevokeEndpoint != "" {
		endpoints = append(endpoints, settings.RevokeEndpoint)
	}

	for _, raw := range endpoints {
		endpoint := oauthURL(raw, port)
		if endpoint == nil || issuer.Scheme != endpoint.Scheme || !strings.EqualFold(issuer.Host, endpoint.Host) {
			return errors.New("device, token and optional revocation endpoints must use the configured issuer origin")
		}
	}

	if !oauthScope.MatchString(settings.ClientID) || len(settings.Scopes) == 0 {
		return errors.New("expected a public client_id and explicit scopes")
	}

	seen := make(map[string]bool)
	for _, scope := range settings.Scopes {
		if !oauthScope.MatchString(scope) || seen[scope] {
			return errors.New("expected distinct OAuth scope tokens")
		}

		seen[scope] = true
	}

	return nil
}

type oauthTransport struct {
	limit int64
}

func (transport oauthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		return nil, err
	}

	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		response.Body.Close()
		return nil, errUpstreamRedirect
	}

	response.Body = http.MaxBytesReader(nil, response.Body, transport.limit)
	return response, nil
}

func oauthContext(ctx context.Context, runtime Runtime) (context.Context, context.CancelFunc) {
	settings := runtime.WithDefaults()
	bounded := &http.Client{Transport: oauthTransport{limit: int64(settings.ReplyBytes)}}
	return context.WithTimeout(context.WithValue(ctx, oauth2.HTTPClient, bounded), time.Duration(settings.RequestTimeout))
}

func (settings ProviderOAuth) client() oauth2.Config {
	return oauth2.Config{
		ClientID: settings.ClientID, Scopes: settings.Scopes,
		Endpoint: oauth2.Endpoint{
			DeviceAuthURL: settings.DeviceEndpoint, TokenURL: settings.TokenEndpoint,
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}
}

func (settings ProviderOAuth) accepts(token *oauth2.Token) bool {
	if token == nil || !strings.EqualFold(token.TokenType, "Bearer") || !oauthBearer.MatchString(token.AccessToken) ||
		!token.Expiry.After(time.Now()) || token.RefreshToken != "" && !oauthScope.MatchString(token.RefreshToken) {
		return false
	}

	if granted := token.Extra("scope"); granted != nil {
		raw, ok := granted.(string)
		scopes := strings.Split(raw, " ")
		if !ok || len(scopes) != len(settings.Scopes) {
			return false
		}

		for _, required := range settings.Scopes {
			if !slices.Contains(scopes, required) {
				return false
			}
		}
	}

	return true
}

func (config Config) oauthAccount(name string) (ProviderAccount, error) {
	account := config.ProviderAccounts[name]
	if account.OAuth == nil || !config.providers.Matches(config.ProviderVault) {
		return ProviderAccount{}, errors.New("expected an OAuth account and its unlocked provider vault")
	}

	if err := config.Validate(); err != nil {
		return ProviderAccount{}, err
	}

	if !config.AllowRemote && !oauthLoopback(oauthURL(account.OAuth.Issuer, "")) {
		return ProviderAccount{}, errors.New("remote OAuth issuer requires allow_remote")
	}

	return account, nil
}

func oauthError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	var failure *oauth2.RetrieveError
	if errors.As(err, &failure) {
		switch failure.ErrorCode {
		case "access_denied":
			return errors.New("provider sign-in denied")
		case "expired_token":
			return errors.New("provider sign-in expired")
		}
	}

	return errors.New("provider authorization failed")
}

func (config Config) LoginProvider(ctx context.Context, name string, prompt func(string, string) error) error {
	account, err := config.oauthAccount(name)
	if err != nil {
		return err
	}

	if prompt == nil || account.Disabled || account.ExpiresAt != nil && !time.Now().Before(*account.ExpiresAt) {
		return errProviderAccount
	}

	ctx, cancel := oauthContext(ctx, config.Runtime)
	defer cancel()
	settings := account.OAuth
	client := settings.client()
	device, err := client.DeviceAuth(ctx)
	if err != nil {
		return oauthError(ctx, err)
	}

	issuer := oauthURL(settings.Issuer, "")
	verification := oauthURL(device.VerificationURI, "")
	if verification == nil || verification.Scheme != issuer.Scheme || !strings.EqualFold(verification.Host, issuer.Host) ||
		!oauthScope.MatchString(device.UserCode) || device.DeviceCode == "" || !device.Expiry.After(time.Now()) ||
		device.Interval < 0 || device.Interval > int64(time.Until(device.Expiry)/time.Second) {
		return errors.New("invalid device authorization response")
	}

	if err := prompt(verification.String(), device.UserCode); err != nil {
		return err
	}

	token, err := client.DeviceAccessToken(ctx, device)
	if err != nil || !settings.accepts(token) {
		return oauthError(ctx, err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	return config.storeProviderCredential(name, account, []byte(token.AccessToken), []byte(token.RefreshToken), token.Expiry)
}

func (config Config) RevokeProvider(ctx context.Context, name string) error {
	account, err := config.oauthAccount(name)
	if err != nil {
		return err
	}

	if account.OAuth.RevokeEndpoint == "" {
		return errors.New("no provider revocation endpoint configured")
	}

	_, err = config.providerPolicy().exchangeGrant(ctx, name, true)
	return err
}

func (settings ProviderOAuth) revoke(ctx context.Context, record providerCredential) error {
	value, hint := record.Refresh, "refresh_token"
	if len(value) == 0 {
		value, hint = record.Key, "access_token"
	}

	form := url.Values{"client_id": {settings.ClientID}, "token": {string(value)}, "token_type_hint": {hint}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, settings.RevokeEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return errProviderAccount
	}

	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := ctx.Value(oauth2.HTTPClient).(*http.Client).Do(request)
	if err != nil {
		return errors.New("provider revocation failed")
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("provider revocation failed")
	}

	return nil
}

func (policy *providerAccounts) exchangeGrant(ctx context.Context, name string, revoke bool) (string, error) {
	account := policy.accounts[name]
	settings := account.OAuth
	if settings == nil || !policy.remote && !oauthLoopback(oauthURL(settings.Issuer, "")) {
		return "", errProviderAccount
	}

	ctx, cancel := oauthContext(ctx, policy.runtime)
	defer cancel()
	var value string
	err := policy.vault.WithOAuthLock(ctx, func() error {
		var old providerCredential
		err := providerCredentials(policy.vault, false, func(records *[]providerCredential) error {
			for _, record := range *records {
				if record.Name == name && record.Binding == account.binding() && len(record.Key) != 0 {
					old = record
					old.Key, old.Refresh = bytes.Clone(record.Key), bytes.Clone(record.Refresh)
					return nil
				}
			}

			return errProviderAccount
		})
		if err != nil {
			return errProviderAccount
		}

		defer clear(old.Key)
		defer clear(old.Refresh)
		var next *oauth2.Token
		if revoke {
			if err := settings.revoke(ctx, old); err != nil {
				return err
			}
		} else {
			if account.Disabled || account.ExpiresAt != nil && !account.ExpiresAt.After(time.Now()) {
				return errProviderAccount
			}

			if old.Expiry.After(time.Now()) {
				value = string(old.Key)
				return nil
			}

			if len(old.Refresh) == 0 {
				return errProviderAccount
			}

			client := settings.client()
			next, err = client.TokenSource(ctx, &oauth2.Token{RefreshToken: string(old.Refresh)}).Token()
			var failure *oauth2.RetrieveError
			if errors.As(err, &failure) && failure.ErrorCode == "invalid_grant" {
				next = nil
			} else if err != nil || !settings.accepts(next) {
				return errProviderAccount
			}
		}

		return providerCredentials(policy.vault, true, func(records *[]providerCredential) error {
			for index, record := range *records {
				if record.Name != name || record.Binding != old.Binding || !record.Expiry.Equal(old.Expiry) ||
					!bytes.Equal(record.Key, old.Key) || !bytes.Equal(record.Refresh, old.Refresh) {
					continue
				}

				clear(record.Key)
				clear(record.Refresh)
				if next == nil {
					*records = slices.Delete(*records, index, index+1)
					return nil
				}

				value = next.AccessToken
				record.Key, record.Refresh = []byte(value), []byte(next.RefreshToken)
				record.Expiry = next.Expiry
				(*records)[index] = record
				return nil
			}

			return errProviderAccount
		})
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if err != nil || !revoke && (value == "" || account.ExpiresAt != nil && !account.ExpiresAt.After(time.Now())) {
		return "", errProviderAccount
	}

	return value, nil
}
