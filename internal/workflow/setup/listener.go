package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func (s *session) prepareListener() (*apikey.Store, error) {
	keys := s.Config.APIKeys
	for _, path := range []string{s.Path, s.Destination} {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}

		for _, credential := range []string{keys.Vault, keys.Vault + ".lock", keys.UnlockFile} {
			if strings.EqualFold(absolute, filepath.Clean(credential)) {
				return nil, errors.New("the profile, vault, lock and unlock file must use distinct paths")
			}
		}
	}

	info, err := os.Lstat(keys.Vault)
	create := os.IsNotExist(err)
	if err != nil && !create {
		return nil, err
	}

	if !create && !info.Mode().IsRegular() {
		return nil, errors.New("the listener vault must be a regular file")
	}

	var passphrase []byte
	if keys.UnlockFile == "" {
		if s.ReadPassphrase == nil {
			return nil, errors.New("passphrase-only listener vaults require a terminal; run llmgw setup or llmgw setup --web")
		}

		passphrase, err = s.ReadPassphrase(create)
		defer clear(passphrase)
		if err != nil {
			return nil, err
		}

		if len(passphrase) == 0 {
			return nil, errors.New("listener vault passphrase required")
		}
	} else if create {
		if _, err := os.Lstat(keys.UnlockFile); err == nil {
			return nil, errors.New("vault missing but unlock file already exists; restore the matching vault or choose a new pair of paths")
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}

	if create {
		for _, path := range []string{keys.Vault, keys.UnlockFile} {
			if path != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					return nil, err
				}
			}
		}

		if err := keys.Init(passphrase); err != nil {
			return nil, err
		}
	}

	store, err := keys.Open(passphrase)
	if err != nil {
		return nil, fmt.Errorf("cannot open listener vault; check the vault and its matching unlock file or passphrase: %w", err)
	}

	return store, nil
}

func initialKey(store *apikey.Store) (string, []byte, error) {
	entries, err := store.List()
	if err != nil {
		return "", nil, err
	}

	now := time.Now()
	used := make(map[string]bool)
	for _, entry := range entries {
		if !entry.Expired(now) {
			return "", nil, nil
		}

		if entry.Username == "" {
			used[entry.Name] = true
		}
	}

	const base = "setup"
	name := base
	for suffix := 2; used[name]; suffix++ {
		name = fmt.Sprintf("%s-%d", base, suffix)
	}

	lifetime, err := apikey.ParseLifetime(store.DefaultDuration())
	if err != nil {
		return "", nil, err
	}

	token, err := store.Issue(name, lifetime, false)
	return name, token, err
}
