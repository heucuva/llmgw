package apikey

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/flock"
)

type ProviderStore struct {
	store *Store
}

func (config Config) OAuthLockPath() string {
	return config.Vault + ".oauth.lock"
}

func (store *ProviderStore) WithOAuthLock(ctx context.Context, run func() error) error {
	config := store.store.config.WithDefaults()
	lock := flock.New(config.OAuthLockPath())
	defer lock.Close()
	ok, err := lock.TryLockContext(ctx, time.Duration(config.FirstDelay))
	if err != nil {
		return err
	}

	if !ok {
		return errors.New("provider authorization busy")
	}

	return run()
}

func (doc *document) providerPurpose() string {
	return fmt.Sprintf("llmgw/provider-credentials/v%d", doc.Version)
}

func (config Config) InitProviders(passphrase []byte) error {
	return config.initialize(passphrase, (*document).providerPurpose)
}

func (doc *document) providerData(key []byte) ([]byte, error) {
	if doc.Version != CurrentVersion {
		return nil, errors.New("unsupported provider vault version")
	}

	data, err := unseal(key, doc.Data, doc.providerPurpose())
	if err != nil {
		return nil, errors.New("cannot authenticate provider credentials")
	}

	return data, nil
}

func (config Config) OpenProviders(passphrase []byte) (*ProviderStore, error) {
	store, err := config.open(passphrase, func(doc *document, key []byte) error {
		data, err := doc.providerData(key)
		clear(data)
		return err
	})
	if err != nil {
		return nil, err
	}

	return &ProviderStore{store: store}, nil
}

func (store *ProviderStore) Matches(config *Config) bool {
	return store != nil && store.store != nil && config != nil && store.store.config.WithDefaults() == config.WithDefaults()
}

func (store *ProviderStore) Credentials(write bool, visit func([]byte) ([]byte, error)) error {
	return store.store.access(write, func(doc *document, key []byte) error {
		plain, err := doc.providerData(key)
		if err != nil {
			return err
		}

		defer clear(plain)
		next, err := visit(plain)
		defer clear(next)
		if err != nil || !write {
			return err
		}

		doc.Data, err = seal(key, next, doc.providerPurpose())
		return err
	})
}
