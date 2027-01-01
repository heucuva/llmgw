package apikey

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"time"
)

const ownerPurpose = "llmgw/assistant-owners/v1"

type ownerLink struct {
	ID   string   `json:"id"`
	Keys []string `json:"keys"`
}

func (config Config) OwnerPath() string {
	return config.Vault + ".owners"
}

func (store *Store) ownerLinks() (map[string]ownerLink, error) {
	data, err := os.ReadFile(store.config.OwnerPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	box, err := store.deriveCipher(ownerPurpose)
	if err != nil {
		return nil, err
	}

	plain, err := box.Open(nil, nil, data, []byte(ownerPurpose))
	defer clear(plain)
	var links map[string]ownerLink
	if err != nil || decodeStrict(plain, &links) != nil || links == nil {
		return nil, errors.New("cannot authenticate assistant ownership records")
	}

	return links, nil
}

func (store *Store) saveOwners(links map[string]ownerLink, replace bool) error {
	box, err := store.deriveCipher(ownerPurpose)
	if err != nil {
		return err
	}

	plain, err := json.Marshal(links)
	if err != nil {
		return err
	}

	defer clear(plain)
	return store.config.atomicWrite(store.config.OwnerPath(), box.Seal(nil, nil, plain, []byte(ownerPurpose)), replace)
}

func activeOwnerKeys(rows []record, username string, now time.Time) []string {
	var keys []string
	for _, row := range rows {
		if row.Username == username && row.ID != "" && !row.Expired(now) {
			keys = append(keys, row.ID)
		}
	}

	return keys
}

func (link ownerLink) matches(keys []string) bool {
	return link.ID != "" && slices.ContainsFunc(keys, func(id string) bool {
		return slices.Contains(link.Keys, id)
	})
}

func (store *Store) extendOwner(rows []record, username, id string, now time.Time) error {
	if username == "" {
		return nil
	}

	links, err := store.ownerLinks()
	if err != nil || links == nil {
		return err
	}

	link := links[username]
	keys := activeOwnerKeys(rows, username, now)
	if !link.matches(keys) {
		return nil
	}

	link.Keys = append(keys, id)
	links[username] = link
	return store.saveOwners(links, true)
}

type resolvedOwner struct {
	id        string
	keys      []string
	recipient string
	entries   []Entry
}

func (store *Store) WithOwner(entry Entry, visit func(string) error) error {
	if entry.Username == "" || entry.ID == "" {
		return errors.New("assistant ownership requires a named listener key")
	}

	return store.withOwner(entry, true, "", func(owner resolvedOwner) error { return visit(owner.id) })
}

func (store *Store) WithSharingOwners(entry Entry, recipient string, visit func(string, string, []Entry) error) error {
	if entry.Username == "" || entry.ID == "" || !ValidName(recipient) || recipient == entry.Username {
		return errors.New("sharing requires distinct named listener identities")
	}

	return store.withOwner(entry, true, recipient, func(owner resolvedOwner) error {
		return visit(owner.id, owner.recipient, owner.entries)
	})
}

func (store *Store) WithRecoveryOwner(username string, apply bool, visit func(string, []string) error) error {
	if !ValidName(username) {
		return errors.New("invalid recovery username")
	}

	return store.withOwner(Entry{Username: username}, apply, "", func(owner resolvedOwner) error {
		return visit(owner.id, owner.keys)
	})
}

func (store *Store) withOwner(entry Entry, create bool, recipient string, visit func(resolvedOwner) error) error {
	return store.config.locked(true, func() error {
		doc, err := store.config.read()
		if err != nil {
			return err
		}

		key, err := store.key.Open()
		if err != nil {
			return err
		}

		rows, err := doc.readRecords(key.Bytes())
		key.Destroy()
		if err != nil {
			return err
		}

		clearRecords(rows)
		now := time.Now()
		keys := activeOwnerKeys(rows, entry.Username, now)
		if len(keys) == 0 || entry.ID != "" && !slices.Contains(keys, entry.ID) {
			return errors.New("no active listener key for assistant owner")
		}

		links, err := store.ownerLinks()
		if err != nil {
			return err
		}

		replace := links != nil
		changed := false
		resolve := func(username string, active []string) string {
			if link := links[username]; link.matches(active) {
				return link.ID
			}

			if !create || len(active) == 0 {
				return ""
			}

			if links == nil {
				links = make(map[string]ownerLink)
			}

			link := ownerLink{ID: rand.Text(), Keys: active}
			links[username] = link
			changed = true
			return link.ID
		}
		owner := resolvedOwner{id: resolve(entry.Username, keys), keys: keys}
		if recipient != "" {
			owner.recipient = resolve(recipient, activeOwnerKeys(rows, recipient, now))
			for _, row := range rows {
				owner.entries = append(owner.entries, row.Entry)
			}
		}

		if changed {
			if err := store.saveOwners(links, replace); err != nil {
				return err
			}
		}

		return visit(owner)
	})
}
