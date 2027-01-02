package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type ProviderAccount struct {
	BaseURL       string         `json:"base_url"`
	Protocol      string         `json:"protocol,omitempty"`
	KeyEnv        string         `json:"key_env,omitempty"`
	Vault         bool           `json:"vault,omitempty"`
	OAuth         *ProviderOAuth `json:"oauth,omitempty"`
	Owner         string         `json:"owner,omitempty"`
	Organization  string         `json:"organization,omitempty"`
	Region        string         `json:"region,omitempty"`
	FallbackGroup string         `json:"fallback_group,omitempty"`
	ExpiresAt     *time.Time     `json:"expires_at,omitempty"`
	Disabled      bool           `json:"disabled,omitempty"`
}

var providerKeyName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var errProviderAccount = errors.New("provider account unavailable")

type providerQuota struct {
	quotaUntil time.Time
}

type providerAccounts struct {
	env      map[string]string
	vault    *apikey.ProviderStore
	ready    atomic.Pointer[map[string]providerStatus]
	runtime  Runtime
	remote   bool
	accounts map[string]ProviderAccount
	shared   string
	users    map[string]string
	quotas   map[string]*providerQuota
}

// BindProviderEnvironment keeps file credentials out of the process environment,
// serialized profiles, and the environments inherited by child processes.
func (config *Config) BindProviderEnvironment(values map[string]string) {
	bound := make(map[string]string)
	for _, model := range config.Models {
		for _, name := range []string{model.KeyEnv, config.ProviderAccounts[model.Account].KeyEnv} {
			if name == "" {
				continue
			}

			if value := config.providerEnv[name]; value != "" {
				bound[name] = value
			} else if values[name] != "" {
				bound[name] = values[name]
			}
		}
	}

	config.providerEnv = bound
}

func (config Config) HasProviderKey(name string) bool {
	return os.Getenv(name) != "" || config.providerEnv[name] != ""
}

func (policy *providerAccounts) environment(name string) string {
	if value := os.Getenv(name); value != "" || policy == nil {
		return value
	}

	return policy.env[name]
}

func (config Config) providerPolicy() *providerAccounts {
	if len(config.ProviderAccounts) == 0 && len(config.providerEnv) == 0 {
		return nil
	}

	policy := &providerAccounts{
		env:     config.providerEnv,
		runtime: config.Runtime, remote: config.AllowRemote,
		accounts: maps.Clone(config.ProviderAccounts), shared: config.DefaultProviderAccount,
		users: maps.Clone(config.UserProviderAccounts), quotas: make(map[string]*providerQuota),
	}
	for name := range policy.accounts {
		policy.quotas[name] = new(providerQuota)
	}

	if config.providers.Matches(config.ProviderVault) {
		policy.vault = config.providers
		policy.refresh()
	}

	return policy
}

func (policy *providerAccounts) assignment(username string) string {
	if policy == nil {
		return ""
	}

	if name, assigned := policy.users[username]; assigned && username != "" {
		return name
	}

	return policy.shared
}

func (account ProviderAccount) matches(target Target) bool {
	return target.NPU == nil && target.KeyEnv == "" && target.Protocol == account.Protocol &&
		strings.TrimRight(target.BaseURL, "/") == strings.TrimRight(account.BaseURL, "/")
}

func (policy *providerAccounts) state(name string, now time.Time) string {
	account := policy.accounts[name]
	switch {
	case account.Disabled:
		return "disabled"
	case account.ExpiresAt != nil && !now.Before(*account.ExpiresAt):
		return "expired"
	case account.Vault:
		ready := policy.ready.Load()
		if ready == nil {
			return "vault_unavailable"
		}

		status, found := (*ready)[name]
		if !found || !status.keyPresent {
			return "missing_key"
		}

		if account.OAuth != nil && !status.AccessExpiresAt.After(now) && !status.Renewable {
			return "expired"
		}

		return "ready"
	case policy.environment(account.KeyEnv) == "":
		return "missing_key"
	default:
		return "ready"
	}
}

func (worker Endpoint) accountAllowed(username string) bool {
	policy := worker.accounts
	name := policy.assignment(username)
	if worker.Account == "" {
		return name == "" || !worker.Remote && (worker.KeyEnv == "" || worker.IsClassifier())
	}

	if name == "" {
		return false
	}

	account, ok := policy.accounts[worker.Account]
	return ok && account.matches(worker.Target) && (account.Owner == "" || account.Owner == username) &&
		(name == worker.Account || account.sameGroup(policy.accounts[name]))
}

func (worker Endpoint) accountReady(username string, now time.Time) bool {
	if !worker.accountAllowed(username) {
		return false
	}

	if worker.Account == "" {
		return true
	}

	policy := worker.accounts
	primary := policy.assignment(username)
	if primary != worker.Account {
		state := policy.state(primary, now)
		if state == "vault_unavailable" || state == "ready" && !now.Before(policy.quotas[primary].quotaUntil) {
			return false
		}
	}

	return policy.state(worker.Account, now) == "ready"
}

func (worker Endpoint) providerKey(ctx context.Context) (string, error) {
	entry, _ := ctx.Value(identityKey{}).(apikey.Entry)
	if !worker.accountAllowed(entry.Username) {
		return "", errProviderAccount
	}

	if worker.Account != "" {
		account := worker.accounts.accounts[worker.Account]
		if worker.accounts.state(worker.Account, time.Now()) != "ready" {
			return "", errProviderAccount
		}

		if account.Vault {
			return worker.accounts.vaultKey(ctx, worker.Account)
		}

		worker.KeyEnv = account.KeyEnv
	}

	if worker.KeyEnv == "" {
		return "", nil
	}

	key := worker.accounts.environment(worker.KeyEnv)
	if key == "" {
		return "", fmt.Errorf("%w %s", errMissingUpstreamKey, worker.KeyEnv)
	}

	return key, nil
}

func (account ProviderAccount) sameGroup(other ProviderAccount) bool {
	return account.FallbackGroup != "" && account.FallbackGroup == other.FallbackGroup &&
		account.Owner == other.Owner && account.Organization == other.Organization &&
		account.Region == other.Region && account.Protocol == other.Protocol
}

func nativeGeneration(protocol string) bool {
	return protocol == AnthropicMessages || protocol == GeminiGenerateContent
}

func (target Target) providerHeaders(header http.Header, key string) {
	switch target.Protocol {
	case AzureOpenAIChat, FoundryChat:
		if key != "" {
			header.Set("Api-Key", key)
		}

	case AnthropicMessages:
		header.Set("Anthropic-Version", anthropicVersion)
		if key != "" {
			header.Set("X-Api-Key", key)
		}

	case GeminiGenerateContent:
		if key != "" {
			header.Set("X-Goog-Api-Key", key)
		}

	default:
		if key != "" {
			header.Set("Authorization", "Bearer "+key)
		}
	}
}

func (config Config) validateProviderAccounts(port string) error {
	groups := make(map[string]ProviderAccount)
	for name, account := range config.ProviderAccounts {
		hosted := Target{Protocol: account.Protocol, BaseURL: account.BaseURL}
		if !routeName.MatchString(name) || account.Vault && (config.ProviderVault == nil || account.KeyEnv != "") ||
			!account.Vault && !providerKeyName.MatchString(account.KeyEnv) ||
			account.Protocol != "" && !nativeGeneration(account.Protocol) && !hosted.ValidHostedChatURL() {
			return errors.New("provider_accounts requires a valid name, protocol and either key_env or vault: true with provider_vault")
		}

		if account.Owner != "" && (config.APIKeys == nil || !apikey.ValidName(account.Owner)) {
			return fmt.Errorf("provider_accounts.%s: owner requires a listener username and api_keys", name)
		}

		target := Target{BaseURL: account.BaseURL, Model: name}
		if err := target.validate(true, port); err != nil {
			return fmt.Errorf("provider_accounts.%s: %w",
				name,
				err)
		}

		if account.OAuth != nil {
			if err := account.validateOAuth(port); err != nil {
				return fmt.Errorf("provider_accounts.%s.oauth: %w", name, err)
			}
		}

		if group := account.FallbackGroup; group != "" {
			if !routeName.MatchString(group) || strings.TrimSpace(account.Region) == "" || strings.TrimSpace(account.Organization) == "" {
				return fmt.Errorf("provider_accounts.%s: fallback_group requires a valid group, organization and region", name)
			}

			if first, ok := groups[group]; ok && !account.sameGroup(first) {
				return fmt.Errorf("provider_accounts: fallback group %q crosses an owner, organization, region or protocol boundary", group)
			}

			groups[group] = account
		}
	}

	if name := config.DefaultProviderAccount; name != "" {
		if account, ok := config.ProviderAccounts[name]; !ok || account.Owner != "" {
			return errors.New("default_provider_account must name a shared provider account")
		}
	}

	for username, name := range config.UserProviderAccounts {
		account, ok := config.ProviderAccounts[name]
		if !ok || config.APIKeys == nil || !apikey.ValidName(username) || account.Owner != "" && account.Owner != username {
			return errors.New("user_provider_accounts requires api_keys and a shared or user-owned account for each username")
		}
	}

	for _, model := range config.Models {
		if model.Account == "" {
			continue
		}

		account, ok := config.ProviderAccounts[model.Account]
		if !ok || !account.matches(model.Target) {
			return fmt.Errorf("model %q: account requires its registered base_url and protocol, without key_env or npu", model.Name)
		}
	}

	return nil
}
