package documents

import (
	"container/list"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const (
	indexName    = "index.enc"
	indexPurpose = "llmgw/planner-index/v1"
)

type storage struct {
	lock     *flock.Flock
	session  string
	bindings map[string]string
}

type catalog struct {
	Session   string
	Bindings  map[string]string
	Documents []storedDocument
}

type storedDocument struct {
	ID, Owner                 string
	Checkpoint, RecoveredFrom string
	Undelivered               string `json:",omitempty"`
	Plan                      string `json:",omitempty"`
	Revision                  int    `json:",omitempty"`
	Size                      int64
	Accessed                  time.Time
	Consumed                  bool
}

func OpenPersistent(config *Config, aead cipher.AEAD, bindings map[string]string) (*Cache, error) {
	config = config.WithDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if !config.Persists() || aead == nil {
		return nil, errors.New("persistent planner_cache requires encryption")
	}

	dir := filepath.Join(config.Directory, "planner-v1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	lock := flock.New(filepath.Join(dir, "store.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, err
	}

	if !locked {
		return nil, errors.New("persistent planner_cache is already in use")
	}

	cache := &Cache{
		config: *config, dir: dir, aead: aead, index: make(map[string]*list.Element), recoveries: make(map[string]bool),
		storage: &storage{lock: lock, session: rand.Text(), bindings: bindings},
	}
	if err := cache.restore(); err != nil {
		lock.Close()
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		lock.Close()
		return nil, err
	}

	for _, entry := range entries {
		id, scratch := strings.CutPrefix(entry.Name(), scratchPrefix)
		if scratch && len(id) == len(cache.storage.session) && entry.Type().IsRegular() {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				lock.Close()
				return nil, err
			}
		}
	}

	if oldest := cache.recent.Back(); oldest != nil {
		delay := time.Until(oldest.Value.(*document).accessed.Add(time.Duration(config.IdleTTL)))
		cache.timer = time.AfterFunc(delay, cache.expire)
	}

	return cache, nil
}

func (cache *Cache) Session() string {
	return cache.storage.session
}

func (cache *Cache) restore() error {
	sealed, err := os.ReadFile(filepath.Join(cache.dir, indexName))
	if errors.Is(err, os.ErrNotExist) {
		entries, err := os.ReadDir(cache.dir)
		if err != nil {
			return err
		}

		if len(entries) != 1 || entries[0].Name() != "store.lock" {
			return errors.New("persistent planner_cache is missing its encrypted index")
		}

		return cache.persist()
	}

	if err != nil {
		return err
	}

	data, err := cache.aead.Open(nil, nil, sealed, []byte(indexPurpose))
	if err != nil {
		return errors.New("cannot authenticate planner_cache index; check the vault and directory")
	}

	defer clear(data)
	var saved catalog
	if json.Unmarshal(data, &saved) != nil || len(saved.Session) != len(cache.storage.session) {
		return errors.New("invalid persistent planner_cache index")
	}

	cache.storage.session = saved.Session
	limit := int64(cache.config.QuotaBytes)
	for name, binding := range saved.Bindings {
		if cache.storage.bindings[name] != binding {
			limit = -1
			break
		}
	}

	for _, item := range saved.Documents {
		if !filepath.IsLocal(item.ID) || filepath.Base(item.ID) != item.ID || len(item.ID) != len(saved.Session) || item.Owner == "" || cache.index[item.ID] != nil {
			return errors.New("invalid persistent planner_cache document")
		}

		info, err := os.Lstat(filepath.Join(cache.dir, item.ID))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil || !info.Mode().IsRegular() || info.Size() != item.Size {
			return errors.New("cannot restore persistent planner_cache document")
		}

		if item.Plan == "" {
			item.Plan = item.ID
		}

		entry := &document{
			id: item.ID, owner: item.Owner, checkpoint: item.Checkpoint, recoveredFrom: item.RecoveredFrom,
			undelivered: item.Undelivered,
			plan:        item.Plan, revision: item.Revision,
			size: item.Size, accessed: item.Accessed, claimed: item.Consumed, consumed: item.Consumed,
		}
		cache.index[entry.id] = cache.recent.PushBack(entry)
		cache.used += entry.size
		if entry.recoveredFrom != "" {
			cache.recoveries[entry.recoveredFrom] = true
		}
	}

	if err := cache.trimSnapshots(); err != nil {
		return err
	}

	if err := cache.evict(limit); err != nil {
		return err
	}

	return cache.persist()
}

func (cache *Cache) persist() error {
	if cache.storage == nil {
		return nil
	}

	saved := catalog{Session: cache.storage.session, Bindings: cache.storage.bindings}
	for element := cache.recent.Front(); element != nil; element = element.Next() {
		entry := element.Value.(*document)
		saved.Documents = append(saved.Documents, storedDocument{
			ID: entry.id, Owner: entry.owner, Checkpoint: entry.checkpoint, RecoveredFrom: entry.recoveredFrom,
			Undelivered: entry.undelivered,
			Plan:        entry.plan, Revision: entry.revision,
			Size: entry.size, Accessed: entry.accessed, Consumed: entry.consumed,
		})
	}

	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}

	sealed := cache.aead.Seal(nil, nil, data, []byte(indexPurpose))
	clear(data)
	file, err := os.CreateTemp(cache.dir, ".index-*")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())
	if _, err = file.Write(sealed); err == nil {
		err = file.Sync()
	}

	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}

	return os.Rename(file.Name(), filepath.Join(cache.dir, indexName))
}
