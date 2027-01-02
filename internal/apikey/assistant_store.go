package apikey

import (
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/gofrs/flock"
)

const assistantDataPurpose = "llmgw/assistant-data/v1"

var ErrAssistantQuota = errors.New("encrypted assistant state exceeds the configured byte limit")

type AssistantStore struct {
	store *Store
}

func (config Config) AssistantStatePath() string {
	return config.Vault + ".state"
}

func (config Config) AssistantLockPath() string {
	return config.AssistantStatePath() + ".lock"
}

func (assistant *AssistantStore) LockSessions() (io.Closer, error) {
	lock := flock.New(assistant.store.config.AssistantLockPath())
	ok, err := lock.TryLock()
	if err != nil || !ok {
		lock.Close()
		if err != nil {
			return nil, err
		}

		return nil, errors.New("assistant sessions already in use; stop the listener before changing stored state")
	}

	return lock, nil
}

func (doc *document) assistantPurpose() string {
	return fmt.Sprintf("llmgw/assistant-vault/v%d", doc.Version)
}

func (doc *document) validateAssistant(key []byte) error {
	if doc.Version != CurrentVersion {
		return errors.New("unsupported assistant vault version")
	}

	data, err := unseal(key, doc.Data, doc.assistantPurpose())
	defer clear(data)
	if err != nil || string(data) != "[]" {
		return errors.New("cannot authenticate assistant vault")
	}

	return nil
}

func (config Config) InitAssistant(passphrase []byte) error {
	if _, err := os.Lstat(config.AssistantStatePath()); !errors.Is(err, os.ErrNotExist) {
		return errors.New("assistant state already exists or cannot be checked; restore its original vault")
	}

	return config.initialize(passphrase, (*document).assistantPurpose)
}

func (config Config) OpenAssistant(passphrase []byte) (*AssistantStore, error) {
	store, err := config.open(passphrase, (*document).validateAssistant)
	if err != nil {
		return nil, err
	}

	return &AssistantStore{store: store}, nil
}

func (assistant *AssistantStore) Matches(config *Config) bool {
	return assistant != nil && assistant.store != nil && config != nil && assistant.store.config.WithDefaults() == config.WithDefaults()
}

func (assistant *AssistantStore) Slot(slot string, passphrase []byte, remove bool) error {
	return assistant.store.slot(slot, passphrase, remove, (*document).validateAssistant)
}

func (assistant *AssistantStore) dataCipher() (cipher.AEAD, error) {
	return assistant.store.deriveCipher(assistantDataPurpose)
}

func (assistant *AssistantStore) SessionArchiveCipher() (cipher.AEAD, error) {
	return assistant.store.deriveCipher("llmgw/session-archive/v1")
}

func (assistant *AssistantStore) transaction(exclusive bool, limit int64, visit func(Config, cipher.AEAD) error) error {
	return assistant.store.lockedAccess(exclusive, false, func(doc *document, key []byte) error {
		if err := doc.validateAssistant(key); err != nil {
			return err
		}

		box, err := assistant.dataCipher()
		if err != nil {
			return err
		}

		if limit <= int64(box.Overhead()) || limit >= math.MaxInt {
			return errors.New("invalid encrypted assistant state byte limit")
		}

		return visit(assistant.store.config, box)
	})
}

func readSnapshot(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("assistant snapshot must be a regular file within the configured limit")
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.New("could not read a consistent assistant snapshot")
	}

	return data, nil
}

func openSnapshot(box cipher.AEAD, sealed []byte) ([]byte, error) {
	plain, err := box.Open(nil, nil, sealed, []byte(assistantDataPurpose))
	if err != nil {
		return nil, errors.New("cannot authenticate assistant snapshot with this vault")
	}

	return plain, nil
}

func (assistant *AssistantStore) CreateState(limit int64, data []byte) error {
	return assistant.transaction(true, limit, func(config Config, box cipher.AEAD) error {
		return config.writeSnapshot(box, limit, data, false)
	})
}

func (config Config) writeSnapshot(box cipher.AEAD, limit int64, data []byte, replace bool) error {
	if int64(len(data)) > limit-int64(box.Overhead()) {
		return ErrAssistantQuota
	}

	return config.atomicWrite(config.AssistantStatePath(), box.Seal(nil, nil, data, []byte(assistantDataPurpose)), replace)
}

func (assistant *AssistantStore) State(limit int64, write bool, visit func([]byte) ([]byte, error)) error {
	return assistant.transaction(write, limit, func(config Config, box cipher.AEAD) error {
		sealed, err := readSnapshot(config.AssistantStatePath(), limit)
		if err != nil {
			return err
		}

		plain, err := openSnapshot(box, sealed)
		if err != nil {
			return err
		}

		defer clear(plain)
		next, err := visit(plain)
		defer clear(next)
		if err != nil || !write || next == nil {
			return err
		}

		return config.writeSnapshot(box, limit, next, true)
	})
}

func (assistant *AssistantStore) Backup(limit int64, destination string, validate func([]byte) error) error {
	return assistant.transaction(false, limit, func(config Config, box cipher.AEAD) error {
		sealed, err := readSnapshot(config.AssistantStatePath(), limit)
		if err != nil {
			return err
		}

		plain, err := openSnapshot(box, sealed)
		if err != nil {
			return err
		}

		defer clear(plain)
		if err := validate(plain); err != nil {
			return err
		}

		return config.atomicWrite(destination, sealed, false)
	})
}

func (assistant *AssistantStore) Restore(limit int64, source, revision, rollback string, validate func([]byte) error) (string, bool, error) {
	return assistant.RestoreFiltered(limit, source, revision, rollback, func(data []byte) ([]byte, error) { return nil, validate(data) })
}

// RestoreFiltered can omit non-transferable grants before atomically replacing the live state.
func (assistant *AssistantStore) RestoreFiltered(limit int64, source, revision, rollback string, validate func([]byte) ([]byte, error)) (string, bool, error) {
	if revision != "" {
		lock, err := assistant.LockSessions()
		if err != nil {
			return "", false, err
		}

		defer lock.Close()
	}

	var preview string
	var replace bool
	err := assistant.transaction(revision != "", limit, func(config Config, box cipher.AEAD) error {
		sealed, err := readSnapshot(source, limit)
		if err != nil {
			return err
		}

		plain, err := openSnapshot(box, sealed)
		if err != nil {
			return err
		}

		defer clear(plain)
		filtered, err := validate(plain)
		defer clear(filtered)
		if err != nil {
			return err
		}

		live, err := readSnapshot(config.AssistantStatePath(), limit)
		replace = err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		archiveID, liveID := sha256.Sum256(sealed), sha256.Sum256(live)
		binding := sha256.New()
		binding.Write(archiveID[:])
		binding.Write(liveID[:])
		fmt.Fprintf(binding, "%t:%s", replace, config.AssistantStatePath())
		preview = hex.EncodeToString(binding.Sum(nil))
		if revision == "" {
			return nil
		}

		if revision != preview {
			return errors.New("assistant restore changed; preview again")
		}

		if replace {
			if rollback == "" {
				return errors.New("restore over existing assistant state requires a new rollback file")
			}

			if err := config.atomicWrite(rollback, live, false); err != nil {
				return fmt.Errorf("save assistant rollback: %w", err)
			}

			verified, err := readSnapshot(rollback, limit)
			if err != nil || sha256.Sum256(verified) != liveID {
				return errors.New("cannot verify rollback; assistant state unchanged")
			}
		}

		if filtered != nil {
			return config.writeSnapshot(box, limit, filtered, replace)
		}
		return config.atomicWrite(config.AssistantStatePath(), sealed, replace)
	})
	return preview, replace, err
}
