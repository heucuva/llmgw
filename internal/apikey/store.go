package apikey

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/awnumar/memguard"
)

type Store struct {
	config Config
	key    *memguard.Enclave
}

func (store *Store) PlannerCipher() (cipher.AEAD, error) {
	return store.deriveCipher("llmgw/planner-cache/v1")
}

func (store *Store) WorkflowCipher() (cipher.AEAD, error) {
	return store.deriveCipher("llmgw/workflow-history/v1")
}

func (store *Store) WorkflowDefinitions(write bool, visit func([]byte) ([]byte, error)) error {
	return store.workflowDefinitions(write, func(data []byte, entries []Entry) ([]byte, error) {
		return visit(data)
	}, false)
}

func (store *Store) EditWorkflowDefinitions(visit func([]byte, []Entry) ([]byte, error)) error {
	return store.workflowDefinitions(true, visit, true)
}

func (store *Store) workflowDefinitions(write bool, visit func([]byte, []Entry) ([]byte, error), includeEntries bool) error {
	const purpose = "llmgw/workflow-definitions/v1"
	return store.config.locked(write, func() error {
		box, err := store.deriveCipher(purpose)
		if err != nil {
			return err
		}

		path := store.config.Vault + ".workflows"
		sealed, err := os.ReadFile(path)
		var plain []byte
		if err == nil {
			plain, err = box.Open(nil, nil, sealed, []byte(purpose))
			if err != nil {
				return errors.New("cannot authenticate workflow definitions")
			}

			defer clear(plain)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		var entries []Entry
		if includeEntries {
			doc, err := store.config.read()
			if err != nil {
				return err
			}

			key, err := store.key.Open()
			if err != nil {
				return err
			}

			records, err := doc.readRecords(key.Bytes())
			key.Destroy()
			if err != nil {
				return err
			}

			for _, row := range records {
				entries = append(entries, row.Entry)
			}

			clearRecords(records)
		}

		next, err := visit(plain, entries)
		if err != nil || !write {
			return err
		}

		defer clear(next)
		return store.config.atomicWrite(path, box.Seal(nil, nil, next, []byte(purpose)), true)
	})
}

func (store *Store) deriveCipher(purpose string) (cipher.AEAD, error) {
	key, err := store.key.Open()
	if err != nil {
		return nil, err
	}

	defer key.Destroy()
	derived, err := hkdf.Key(sha256.New, key.Bytes(), nil, purpose, keySize)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(derived)
	clear(derived)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCMWithRandomNonce(block)
}

func (store *Store) access(write bool, run func(*document, []byte) error) error {
	return store.lockedAccess(write, write, run)
}

func (store *Store) lockedAccess(exclusive, write bool, run func(*document, []byte) error) error {
	return store.config.locked(exclusive, func() error {
		doc, err := store.config.read()
		if err != nil {
			return err
		}

		if write {
			if err := doc.writable(); err != nil {
				return err
			}
		}

		key, err := store.key.Open()
		if err != nil {
			return err
		}

		defer key.Destroy()
		if err := run(doc, key.Bytes()); err != nil || !write {
			return err
		}

		return doc.save(store.config, true)
	})
}

func (store *Store) Upgrade() (string, error) {
	var backup string
	err := store.config.locked(true, func() error {
		path := store.config.Vault
		original, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		doc, err := parseDocument(original)
		if err != nil {
			return err
		}

		key, err := store.key.Open()
		if err != nil {
			return err
		}

		defer key.Destroy()
		if doc.Version == CurrentVersion {
			return doc.validateRecords(key.Bytes())
		}

		if doc.Version != legacyVersion {
			return fmt.Errorf("no migration from API key vault v%d", doc.Version)
		}

		backup = fmt.Sprintf("%s.v%d.bak", path, doc.Version)
		if strings.EqualFold(filepath.Clean(backup), filepath.Clean(store.config.UnlockFile)) {
			return errors.New("vault backup path conflicts with the unlock file")
		}

		if err := doc.upgradeV1(key.Bytes()); err != nil {
			return err
		}

		if err := doc.writable(); err != nil {
			return err
		}

		if err := store.config.atomicWrite(backup, original, false); err != nil {
			return fmt.Errorf("create vault backup %q (will not overwrite): %w", backup, err)
		}

		copied, err := os.ReadFile(backup)
		if err != nil || !bytes.Equal(original, copied) {
			return errors.New("vault backup verification failed; original vault unchanged")
		}

		return doc.save(store.config, true)
	})
	if err != nil {
		return "", err
	}

	return backup, nil
}

func (store *Store) Slot(slot string, passphrase []byte, remove bool) error {
	return store.slot(slot, passphrase, remove, (*document).validateRecords)
}

func (store *Store) slot(slot string, passphrase []byte, remove bool, validate func(*document, []byte) error) error {
	return store.access(true, func(doc *document, key []byte) error {
		if err := validate(doc, key); err != nil {
			return err
		}

		switch slot {
		case fileSlot:
			if !remove {
				return doc.setFile(store.config, key)
			}

			doc.File, doc.Pending = nil, nil

		case passSlot:
			if !remove {
				return doc.setPassphrase(key, passphrase)
			}

			doc.Passphrase, doc.Salt = nil, nil

		default:
			return errors.New("expected file or passphrase")
		}

		if len(doc.File)+len(doc.Passphrase) == 0 {
			return errors.New("cannot remove the last unlock slot")
		}

		return nil
	})
}
