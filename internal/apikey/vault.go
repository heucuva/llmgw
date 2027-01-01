package apikey

import (
	"bytes"
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/awnumar/memguard"
	"github.com/gofrs/flock"
	"github.com/heucuva/llmgw/internal/fileops"
	"github.com/heucuva/llmgw/internal/units"
	"golang.org/x/crypto/argon2"
)

const (
	legacyVersion  = 1
	CurrentVersion = 2
	keySize        = 32
	saltSize       = 16
	minPassBytes   = 12
	fileSlot       = "file"
	passSlot       = "passphrase"
)

type Config struct {
	Vault           string         `json:"vault"`
	UnlockFile      string         `json:"unlock_file,omitempty"`
	DefaultDuration string         `json:"default_duration,omitempty"`
	RetryWindow     units.Duration `json:"retry_window,omitempty"`
	FirstDelay      units.Duration `json:"first_delay,omitempty"`
	MaxDelay        units.Duration `json:"max_delay,omitempty"`
}

func (config Config) replaceRetry() fileops.Retry {
	return fileops.Retry{
		Window:     time.Duration(config.RetryWindow),
		FirstDelay: time.Duration(config.FirstDelay),
		MaxDelay:   time.Duration(config.MaxDelay),
	}
}

func (config Config) WithDefaults() Config {
	retry := config.replaceRetry().WithDefaults()
	config.DefaultDuration = cmp.Or(config.DefaultDuration, DefaultDuration)
	config.RetryWindow = units.Duration(retry.Window)
	config.FirstDelay = units.Duration(retry.FirstDelay)
	config.MaxDelay = units.Duration(retry.MaxDelay)
	return config
}

type Store struct {
	config Config
	key    *memguard.Enclave
}

type document struct {
	Version    int    `json:"version"`
	File       []byte `json:"file,omitempty"`
	Pending    []byte `json:"pending,omitempty"`
	Salt       []byte `json:"salt,omitempty"`
	Passphrase []byte `json:"passphrase,omitempty"`
	Data       []byte `json:"data"`
}

func (config Config) Validate() error {
	config = config.WithDefaults()
	if _, err := ParseLifetime(config.DefaultDuration); err != nil {
		return fmt.Errorf("api_keys.default_duration: %w", err)
	}

	if !config.replaceRetry().Valid() {
		return errors.New("api_keys replacement delays must be positive and first_delay <= max_delay")
	}

	if !filepath.IsAbs(config.Vault) || config.UnlockFile != "" && !filepath.IsAbs(config.UnlockFile) {
		return errors.New("api_keys requires an absolute vault path and an absolute unlock_file if configured")
	}

	for _, path := range []string{config.Vault, config.Vault + ".lock", config.OwnerPath()} {
		if strings.EqualFold(filepath.Clean(config.UnlockFile), filepath.Clean(path)) {
			return errors.New("api_keys.unlock_file must be separate from the vault, lock and owner records")
		}
	}

	return nil
}

func (config Config) locked(write bool, run func() error) error {
	if err := config.Validate(); err != nil {
		return err
	}

	lock := flock.New(config.Vault + ".lock")
	acquire := lock.RLock
	if write {
		acquire = lock.Lock
	}

	if err := acquire(); err != nil {
		return err
	}

	defer lock.Close()
	return run()
}

func (config Config) atomicWrite(path string, data []byte, replace bool) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".llmgw-*")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())
	defer file.Close()
	if err := restrictFile(file.Name()); err != nil {
		return err
	}

	if _, err := file.Write(data); err != nil {
		return err
	}

	if err := file.Sync(); err != nil {
		return err
	}

	if err := file.Close(); err != nil {
		return err
	}

	if !replace {
		return os.Link(file.Name(), path)
	}

	return config.replaceRetry().Rename(file.Name(), path)
}

func (doc *document) dataPurpose() string {
	return fmt.Sprintf("llmgw/api-keys/v%d", doc.Version)
}

func (doc *document) writable() error {
	if doc.Version != CurrentVersion {
		return fmt.Errorf("API key vault v%d is read-only; run 'llmgw keys upgrade' with the matching --config before making changes", doc.Version)
	}

	return nil
}

func (doc *document) save(config Config, replace bool) error {
	if err := doc.writable(); err != nil {
		return err
	}

	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}

	return config.atomicWrite(config.Vault, data, replace)
}

func (config Config) read() (*document, error) {
	data, err := os.ReadFile(config.Vault)
	if err != nil {
		return nil, err
	}

	return parseDocument(data)
}

func (config Config) Version() (int, error) {
	var version int
	err := config.locked(false, func() error {
		doc, err := config.read()
		if err != nil {
			return err
		}

		version = doc.Version
		return nil
	})
	return version, err
}

func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}

	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("unexpected trailing vault data")
	}

	return nil
}

func parseDocument(data []byte) (*document, error) {
	var header struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(data, &header) != nil || header.Version < legacyVersion {
		return nil, errors.New("missing or invalid API key vault version")
	}

	if header.Version != legacyVersion && header.Version != CurrentVersion {
		return nil, fmt.Errorf("unsupported API key vault v%d (this gateway supports v%d and v%d); use a compatible gateway",
			header.Version,
			legacyVersion,
			CurrentVersion)
	}

	var doc document
	if decodeStrict(data, &doc) != nil || len(doc.Data) == 0 {
		return nil, errors.New("invalid API key vault or unsupported vault fields")
	}

	return &doc, nil
}

func envelope(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCMWithRandomNonce(block)
}

func seal(key, plain []byte, purpose string) ([]byte, error) {
	box, err := envelope(key)
	if err != nil {
		return nil, err
	}

	return box.Seal(nil, nil, plain, []byte(purpose)), nil
}

func unseal(key, sealed []byte, purpose string) ([]byte, error) {
	box, err := envelope(key)
	if err != nil {
		return nil, err
	}

	return box.Open(nil, nil, sealed, []byte(purpose))
}

func derive(passphrase, salt []byte) []byte {
	return argon2.IDKey(passphrase, salt, 3, 64*1024, 4, keySize)
}

func (doc *document) setPassphrase(key, passphrase []byte) error {
	if len(passphrase) < minPassBytes {
		return fmt.Errorf("use at least %d bytes for the passphrase", minPassBytes)
	}

	doc.Salt = make([]byte, saltSize)
	rand.Read(doc.Salt)
	wrapping := derive(passphrase, doc.Salt)
	defer clear(wrapping)
	var err error
	doc.Passphrase, err = seal(wrapping, key, passSlot)
	return err
}

func (doc *document) unlock(config Config, passphrase []byte) ([]byte, error) {
	if passphrase != nil {
		if len(doc.Salt) != saltSize || len(doc.Passphrase) == 0 {
			return nil, errors.New("no passphrase slot configured")
		}

		wrapping := derive(passphrase, doc.Salt)
		defer clear(wrapping)
		return unseal(wrapping, doc.Passphrase, passSlot)
	}

	if config.UnlockFile == "" || len(doc.File) == 0 {
		return nil, errors.New("no file slot available; use --passphrase")
	}

	wrapping, err := os.ReadFile(config.UnlockFile)
	if err != nil {
		return nil, err
	}

	defer clear(wrapping)
	if len(wrapping) != keySize {
		return nil, errors.New("invalid unlock file")
	}

	key, err := unseal(wrapping, doc.File, fileSlot)
	if err != nil && len(doc.Pending) != 0 {
		return unseal(wrapping, doc.Pending, fileSlot)
	}

	return key, err
}

func (doc *document) setFile(config Config, key []byte) error {
	if config.UnlockFile == "" {
		return errors.New("configure api_keys.unlock_file first")
	}

	wrapping := make([]byte, keySize)
	rand.Read(wrapping)
	defer clear(wrapping)
	next, err := seal(wrapping, key, fileSlot)
	if err != nil {
		return err
	}

	replace := false
	if len(doc.File) != 0 {
		current, err := doc.unlock(config, nil)
		defer clear(current)
		if err == nil && subtle.ConstantTimeCompare(current, key) == 1 {
			replace = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("refusing to overwrite an unrelated unlock file")
		}

		doc.Pending = next
		if err := doc.save(config, true); err != nil {
			return err
		}
	}

	if err := config.atomicWrite(config.UnlockFile, wrapping, replace); err != nil {
		return err
	}

	doc.File, doc.Pending = next, nil
	return nil
}

func (config Config) Init(passphrase []byte) error {
	return config.initialize(passphrase, (*document).dataPurpose)
}

func (config Config) initialize(passphrase []byte, purpose func(*document) string) error {
	return config.locked(true, func() error {
		if _, err := os.Lstat(config.Vault); !errors.Is(err, os.ErrNotExist) {
			return errors.New("vault already exists or cannot be checked")
		}

		key := make([]byte, keySize)
		rand.Read(key)
		defer clear(key)
		doc := document{Version: CurrentVersion}
		data, err := seal(key, []byte("[]"), purpose(&doc))
		if err != nil {
			return err
		}

		doc.Data = data
		if passphrase != nil {
			if err := doc.setPassphrase(key, passphrase); err != nil {
				return err
			}
		}

		if config.UnlockFile != "" || passphrase == nil {
			if err := doc.setFile(config, key); err != nil {
				return err
			}
		}

		return doc.save(config, false)
	})
}

func (config Config) Open(passphrase []byte) (*Store, error) {
	return config.open(passphrase, (*document).validateRecords)
}

func (config Config) open(passphrase []byte, validate func(*document, []byte) error) (*Store, error) {
	store := &Store{config: config}
	err := config.locked(false, func() error {
		doc, err := config.read()
		if err != nil {
			return err
		}

		key, err := doc.unlock(config, passphrase)
		if err != nil {
			return fmt.Errorf("unlock API key vault: %w", err)
		}

		defer clear(key)
		if err := validate(doc, key); err != nil {
			return err
		}

		store.key = memguard.NewEnclave(key)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return store, nil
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

func (doc *document) upgradeV1(key []byte) error {
	plain, err := unseal(key, doc.Data, doc.dataPurpose())
	if err != nil {
		return err
	}

	defer clear(plain)
	doc.Version = 2
	doc.Data, err = seal(key, plain, doc.dataPurpose())
	if err != nil {
		return err
	}

	return doc.validateRecords(key)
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
