package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

const prefix = "llmgw_"
const DefaultDuration = "30d"

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,63}$`)

func ValidName(name string) bool {
	return validName.MatchString(name)
}

func ParseLifetime(text string) (time.Duration, error) {
	if text == "forever" {
		return 0, nil
	}

	lifetime, err := units.ParseDuration(text)
	if err != nil || lifetime < time.Second {
		return 0, errors.New("use a duration of at least 1s (e.g. 12h or 30d), or forever")
	}

	return lifetime, nil
}

func (store *Store) DefaultDuration() string {
	return store.config.WithDefaults().DefaultDuration
}

type Entry struct {
	Username string    `json:"username,omitempty"`
	Name     string    `json:"name"`
	ID       string    `json:"id"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires,omitzero"`
}

func (entry Entry) Expired(now time.Time) bool {
	return !entry.Expires.IsZero() && !now.Before(entry.Expires)
}

func (entry Entry) Metadata(now time.Time) Metadata {
	const day = 24 * time.Hour
	info := Metadata{
		Username: entry.Username, Name: entry.Name, Created: entry.Created,
		Duration: "forever", Expires: entry.Expires, Status: "active",
	}
	if !entry.Expires.IsZero() {
		lifetime := entry.Expires.Sub(entry.Created)
		info.Duration = lifetime.String()
		if lifetime%day == 0 {
			info.Duration = fmt.Sprintf("%dd", lifetime/day)
		}

		if entry.Expired(now) {
			info.Status = "expired"
		}
	}

	return info
}

type record struct {
	Entry
	Digest []byte `json:"digest"`
}

func clearRecords(records []record) {
	for _, row := range records {
		clear(row.Digest)
	}
}

func decodeRecords(plain []byte) ([]record, error) {
	var records []record
	if err := decodeStrict(plain, &records); err != nil || records == nil {
		clearRecords(records)
		return nil, errors.New("invalid API key records or unsupported record fields")
	}

	return records, nil
}

func (doc *document) validateRecords(key []byte) error {
	plain, err := unseal(key, doc.Data, doc.dataPurpose())
	if err != nil {
		return err
	}

	defer clear(plain)
	records, err := decodeRecords(plain)
	clearRecords(records)
	return err
}

func (doc *document) readRecords(key []byte) ([]record, error) {
	plain, err := unseal(key, doc.Data, doc.dataPurpose())
	if err != nil {
		return nil, err
	}

	defer clear(plain)
	return decodeRecords(plain)
}

func (store *Store) records(write bool, run func(*[]record) error) error {
	return store.access(write, func(doc *document, key []byte) error {
		records, err := doc.readRecords(key)
		if err != nil {
			return err
		}

		defer func() { clearRecords(records) }()
		if err := run(&records); err != nil || !write {
			return err
		}

		plain, err := json.Marshal(records)
		if err != nil {
			return err
		}

		defer clear(plain)
		doc.Data, err = seal(key, plain, doc.dataPurpose())
		return err
	})
}

func (store *Store) List() ([]Entry, error) {
	return store.list(func(Entry) bool { return true })
}

func (store *Store) ListFor(owner Entry) ([]Entry, error) {
	if owner.ID == "" {
		return nil, errors.New("missing authenticated key")
	}

	return store.list(func(entry Entry) bool {
		if owner.Username == "" {
			return entry.ID == owner.ID
		}

		return entry.Username == owner.Username
	})
}

func (store *Store) list(include func(Entry) bool) ([]Entry, error) {
	var entries []Entry
	err := store.records(false, func(rows *[]record) error {
		for _, row := range *rows {
			if include(row.Entry) {
				entries = append(entries, row.Entry)
			}
		}

		return nil
	})
	return entries, err
}

func find(rows []record, username, name string) int {
	return slices.IndexFunc(rows, func(row record) bool {
		return row.Username == username && row.Name == name
	})
}

func (store *Store) Assign(legacyName, username, name string) error {
	if !validName.MatchString(username) || !validName.MatchString(name) {
		return errors.New("invalid username or key name")
	}

	return store.records(true, func(rows *[]record) error {
		index := find(*rows, "", legacyName)
		if index < 0 {
			return errors.New("unassigned API key not found")
		}

		if find(*rows, username, name) >= 0 {
			return errors.New("API key name already exists for this user")
		}

		if err := store.extendOwner(*rows, username, (*rows)[index].ID, time.Now()); err != nil {
			return err
		}

		(*rows)[index].Username, (*rows)[index].Name = username, name
		return nil
	})
}

func (store *Store) Delete(name string) error {
	return store.DeleteFor("", name)
}

func (store *Store) DeleteFor(username, name string) error {
	return store.deleteFor(username, name, "")
}

func (store *Store) deleteFor(username, name, id string) error {
	return store.records(true, func(rows *[]record) error {
		index := find(*rows, username, name)
		if id != "" && (index < 0 || (*rows)[index].ID != id) {
			// A concurrent deletion or rotation already revoked this key.
			return nil
		}

		if index < 0 {
			return errors.New("API key not found")
		}

		clear((*rows)[index].Digest)
		*rows = slices.Delete(*rows, index, index+1)
		return nil
	})
}

func (store *Store) Issue(name string, lifetime time.Duration, rotate bool) ([]byte, error) {
	return store.IssueFor("", name, lifetime, rotate)
}

func (store *Store) IssueFor(username, name string, lifetime time.Duration, rotate bool) ([]byte, error) {
	return store.issueFor(username, name, lifetime, rotate, rand.Text())
}

func (store *Store) WithProbeKey(username string, probe func([]byte)) (err error) {
	const lifetime = time.Minute
	if username == "" || probe == nil {
		return errors.New("expected a named probe user and callback")
	}

	name, id := "doctor-probe-"+rand.Text(), rand.Text()
	token, err := store.issueFor(username, name, lifetime, false, id)
	if err != nil {
		return errors.New("could not issue a temporary listener key")
	}

	defer func() {
		clear(token)
		if revokeErr := store.deleteFor(username, name, id); revokeErr != nil {
			err = fmt.Errorf("could not revoke %s for %s; the key expires after one minute", name, username)
		}
	}()
	probe(token)
	return nil
}

func (store *Store) issueFor(username, name string, lifetime time.Duration, rotate bool, id string) ([]byte, error) {
	if username != "" && !validName.MatchString(username) || !validName.MatchString(name) || lifetime < 0 {
		return nil, errors.New("expected 1-64 character names (letters, digits, ., _, @, -; alphanumeric first) and nonnegative lifetime")
	}

	var token []byte
	err := store.records(true, func(rows *[]record) error {
		index := find(*rows, username, name)
		if rotate && index < 0 {
			return errors.New("API key not found")
		}

		if !rotate && index >= 0 {
			return errors.New("API key name already exists")
		}

		now := time.Now().UTC()
		entry := Entry{Username: username, Name: name, ID: id, Created: now}
		if lifetime > 0 {
			entry.Expires = now.Add(lifetime)
		}

		if rotate {
			previous := (*rows)[index].Entry
			if previous.Expired(now) {
				return errors.New("API key expired; delete it and issue a new one")
			}

			entry.Created, entry.Expires = previous.Created, previous.Expires
			clear((*rows)[index].Digest)
		} else {
			index = len(*rows)
			*rows = append(*rows, record{})
		}

		if err := store.extendOwner(*rows, username, entry.ID, now); err != nil {
			return err
		}

		var secret [keySize]byte
		rand.Read(secret[:])
		token = base64.RawURLEncoding.AppendEncode([]byte(prefix), secret[:])
		clear(secret[:])
		digest := sha256.Sum256(token)
		(*rows)[index] = record{Entry: entry, Digest: digest[:]}
		return nil
	})
	if err != nil {
		clear(token)
		return nil, err
	}

	return token, nil
}

func (store *Store) Authenticate(token string) (Entry, error) {
	if len(token) != len(prefix)+base64.RawURLEncoding.EncodedLen(keySize) || !strings.HasPrefix(token, prefix) {
		return Entry{}, nil
	}

	digest := sha256.Sum256([]byte(token))
	defer clear(digest[:])
	var entry Entry
	err := store.records(false, func(rows *[]record) error {
		now := time.Now()
		for _, row := range *rows {
			if subtle.ConstantTimeCompare(row.Digest, digest[:]) == 1 && !row.Expired(now) {
				entry = row.Entry
			}
		}

		return nil
	})
	return entry, err
}
