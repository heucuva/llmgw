package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

func (config Config) identityPaths() []string {
	var reserved []string
	protect := func(store *apikey.Config) {
		if store != nil {
			reserved = append(reserved, store.Vault, store.Vault+".lock", store.Vault+".workflows", store.Vault+".v1.bak", store.OwnerPath(), store.UnlockFile)
		}
	}
	protect(config.APIKeys)
	if admin := config.Admin; admin != nil {
		protect(admin.Vault)
		reserved = append(reserved, admin.ConsoleSettingsFile, admin.PublicKey, admin.PasskeysFile, admin.PasskeysFile+".lock")
	}

	return reserved
}

func (config Config) validateIndependentVaults() error {
	reserved := config.identityPaths()
	check := func(name string, vault *apikey.Config, extra ...string) error {
		if err := vault.Validate(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}

		for _, path := range append([]string{vault.Vault, vault.Vault + ".lock", vault.UnlockFile}, extra...) {
			for _, other := range reserved {
				if path != "" && other != "" && strings.EqualFold(filepath.Clean(path), filepath.Clean(other)) {
					return fmt.Errorf("%s must use separate vault, state, lock and unlock files", name)
				}
			}

			reserved = append(reserved, path)
		}

		return nil
	}
	if vault := config.ProviderVault; vault != nil {
		if err := check("provider_vault", vault, vault.OAuthLockPath()); err != nil {
			return err
		}
	}

	if vault := config.AssistantVault; vault != nil {
		if err := check("assistant_vault", vault, vault.AssistantStatePath(), vault.AssistantLockPath()); err != nil {
			return err
		}
	}
	if config.Operations != nil {
		vault := &config.Operations.Vault
		return check("operations.vault", vault, vault.AssistantStatePath(), vault.AssistantLockPath())
	}

	return nil
}

func (config Config) CheckArchivePath(path string) error {
	if err := config.checkVaultPath(path); err != nil {
		return err
	}

	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}

	for _, reserved := range config.identityPaths() {
		if reserved != "" && strings.EqualFold(absolute, filepath.Clean(reserved)) {
			return errors.New("archive path conflicts with protected listener or administrator data")
		}
	}

	return nil
}

func (config Config) checkVaultPath(path string) error {
	if config.ProviderVault == nil && config.AssistantVault == nil && config.APIKeys == nil && config.Operations == nil {
		return nil
	}

	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}

	var paths []string
	if config.Operations != nil {
		vault := config.Operations.Vault
		paths = append(paths, vault.Vault, vault.Vault+".lock", vault.AssistantLockPath(), vault.AssistantStatePath(), vault.UnlockFile)
	}
	if vault := config.APIKeys; vault != nil {
		paths = append(paths, vault.OwnerPath())
	}

	if vault := config.ProviderVault; vault != nil {
		paths = append(paths, vault.Vault, vault.Vault+".lock", vault.OAuthLockPath(), vault.UnlockFile)
	}

	if vault := config.AssistantVault; vault != nil {
		paths = append(paths, vault.Vault, vault.Vault+".lock", vault.AssistantStatePath(), vault.AssistantLockPath(), vault.UnlockFile)
	}

	for _, credential := range paths {
		if credential != "" && strings.EqualFold(absolute, filepath.Clean(credential)) {
			return errors.New("profile and archive paths must be distinct from vault files")
		}
	}

	return nil
}

func (config *Config) BindProviderStore(store *apikey.ProviderStore) error {
	if !store.Matches(config.ProviderVault) {
		return errors.New("provider vault has not been unlocked for this profile")
	}

	config.providers = store
	return nil
}

type providerCredential struct {
	Statement *ProviderStatement `json:"statement,omitempty"`
	Name      string             `json:"name"`
	Binding   string             `json:"binding"`
	Key       []byte             `json:"key"`
	Refresh   []byte             `json:"refresh,omitempty"`
	Expiry    time.Time          `json:"expiry,omitzero"`
}

func (account ProviderAccount) binding() string {
	fields := []string{account.BaseURL, account.Protocol, account.Owner, account.Organization, account.Region}
	if account.OAuth != nil {
		fields = append(fields, string(planJSON(account.OAuth)))
	}

	return string(planJSON(fields))
}

func providerCredentials(store *apikey.ProviderStore, write bool, visit func(*[]providerCredential) error) error {
	if store == nil {
		return errProviderAccount
	}

	return store.Credentials(write, func(plain []byte) ([]byte, error) {
		var records []providerCredential
		defer func() {
			for _, record := range records {
				clear(record.Key)
				clear(record.Refresh)
			}
		}()
		if codec.Decode(plain, &records) != nil || records == nil {
			return nil, errors.New("invalid provider credential records")
		}

		if err := visit(&records); err != nil || !write {
			return nil, err
		}

		return json.Marshal(records)
	})
}

func (policy *providerAccounts) refresh() {
	if policy == nil || policy.vault == nil {
		return
	}

	ready := make(map[string]providerStatus)
	err := providerCredentials(policy.vault, false, func(records *[]providerCredential) error {
		for _, record := range *records {
			account := policy.accounts[record.Name]
			if account.Vault && record.Binding == account.binding() && len(record.Key) > 0 {
				ready[record.Name] = providerStatus{keyPresent: true, AccessExpiresAt: record.Expiry, Renewable: len(record.Refresh) != 0}
			}
		}

		for _, record := range *records {
			if s := record.Statement; s != nil && record.Name == statementPrefix+s.Account {
				account, exists := policy.accounts[s.Account]
				if exists && record.Binding == account.statementBinding() {
					status := ready[s.Account]
					status.Statement = s
					ready[s.Account] = status
				}
			}
		}

		return nil
	})
	if err != nil {
		policy.ready.Store(nil)
		return
	}

	policy.ready.Store(&ready)
}

func (policy *providerAccounts) vaultKey(ctx context.Context, name string) (string, error) {
	var value string
	account := policy.accounts[name]
	err := providerCredentials(policy.vault, false, func(records *[]providerCredential) error {
		for _, record := range *records {
			if record.Name == name && record.Binding == account.binding() && len(record.Key) > 0 {
				if account.OAuth == nil || record.Expiry.After(time.Now()) {
					value = string(record.Key)
				}

				return nil
			}
		}

		return errProviderAccount
	})
	if err != nil {
		return "", errProviderAccount
	}

	if value == "" {
		return policy.exchangeGrant(ctx, name, false)
	}

	return value, nil
}

func (config Config) SetProviderKey(name string, key []byte) error {
	account, ok := config.ProviderAccounts[name]
	if !config.providers.Matches(config.ProviderVault) || !ok || !account.Vault {
		return errors.New("expected an unlocked provider vault and a vault-backed account")
	}

	if key != nil && account.OAuth != nil {
		return errors.New("OAuth accounts require provider sign-in instead of an API key")
	}

	if key != nil && (len(key) == 0 || bytes.IndexFunc(key, func(value rune) bool { return value < 33 || value > 126 }) >= 0) {
		return errors.New("expected a nonempty provider key without spaces or control characters")
	}

	return config.storeProviderCredential(name, account, bytes.Clone(key), nil, time.Time{})
}

func (config Config) storeProviderCredential(name string, account ProviderAccount, key, refresh []byte, expiry time.Time) error {
	defer clear(key)
	defer clear(refresh)
	return providerCredentials(config.providers, true, func(records *[]providerCredential) error {
		index := slices.IndexFunc(*records, func(record providerCredential) bool { return record.Name == name })
		if index >= 0 {
			clear((*records)[index].Key)
			clear((*records)[index].Refresh)
			*records = slices.Delete(*records, index, index+1)
		} else if key == nil {
			return errors.New("no stored credential for provider account")
		}

		if key != nil {
			*records = append(*records, providerCredential{Name: name, Binding: account.binding(), Key: key, Refresh: refresh, Expiry: expiry})
		}

		return nil
	})
}
