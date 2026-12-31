package documents

import (
	"bytes"
	"cmp"
	"container/list"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

const (
	defaultQuota  = 256 << 20
	defaultLRU    = 80
	latestOnly    = 1
	fullHistory   = "full"
	scratchPrefix = ".compaction-"
	maxMatches    = 8
	PreviewBytes  = 320
)

var (
	ErrMissing   = errors.New("planner document unavailable or expired")
	ErrQuota     = errors.New("planner document exceeds cache quota")
	errRetention = errors.New(`planner_cache.snapshots_per_plan must be a positive integer or "full"`)
)

type SnapshotRetention struct {
	Count int
	Full  bool
}

func (retention SnapshotRetention) valid() bool {
	if retention.Full {
		return retention.Count == 0
	}

	return retention.Count > 0
}

func (retention *SnapshotRetention) UnmarshalJSON(data []byte) error {
	var setting SnapshotRetention
	if data[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil || text != fullHistory {
			return errRetention
		}

		setting.Full = true
	} else if err := json.Unmarshal(data, &setting.Count); err != nil || !setting.valid() {
		return errRetention
	}

	*retention = setting
	return nil
}

func (retention SnapshotRetention) MarshalJSON() ([]byte, error) {
	if !retention.valid() {
		return nil, errRetention
	}

	if retention.Full {
		return json.Marshal(fullHistory)
	}

	return json.Marshal(retention.Count)
}

type Config struct {
	Directory        string             `json:"directory,omitempty"`
	Persistent       *bool              `json:"persistent,omitempty"`
	SnapshotsPerPlan *SnapshotRetention `json:"snapshots_per_plan,omitempty"`
	QuotaBytes       units.ByteSize     `json:"quota_bytes"`
	LRUPercent       int                `json:"lru_percent"`
	IdleTTL          units.Duration     `json:"idle_ttl"`
	MaxMatches       int                `json:"max_matches,omitempty"`
	PreviewSize      units.ByteSize     `json:"preview_bytes,omitempty"`
	LeadPercent      *int               `json:"lead_percent,omitempty"`
	EvictionRetry    units.Duration     `json:"eviction_retry,omitempty"`
}

func (config *Config) WithDefaults() *Config {
	const defaultLead = 25
	if config == nil {
		config = &Config{QuotaBytes: defaultQuota, LRUPercent: defaultLRU, IdleTTL: units.Duration(time.Hour)}
	}

	settings := *config
	if settings.Persistent == nil {
		settings.Persistent = new(false)
	}

	if settings.SnapshotsPerPlan == nil {
		settings.SnapshotsPerPlan = &SnapshotRetention{Count: latestOnly}
	}

	settings.MaxMatches = cmp.Or(settings.MaxMatches, maxMatches)
	settings.PreviewSize = cmp.Or(settings.PreviewSize, PreviewBytes)
	settings.EvictionRetry = cmp.Or(settings.EvictionRetry, units.Duration(time.Second))
	if settings.LeadPercent == nil {
		settings.LeadPercent = new(defaultLead)
	}

	return &settings
}

func (config *Config) Persists() bool {
	return config != nil && config.Persistent != nil && *config.Persistent
}

func (config *Config) Validate() error {
	if config == nil {
		return nil
	}

	if config.Directory != "" && !filepath.IsAbs(config.Directory) {
		return errors.New("planner_cache.directory must be absolute")
	}

	if config.Persists() && config.Directory == "" {
		return errors.New("persistent planner_cache requires a dedicated absolute directory")
	}

	if config.SnapshotsPerPlan != nil && !config.SnapshotsPerPlan.valid() {
		return errRetention
	}

	if config.QuotaBytes <= 0 || config.LRUPercent < 1 || config.LRUPercent > 100 || config.IdleTTL <= 0 {
		return errors.New("planner_cache requires positive quota_bytes and idle_ttl, and lru_percent from 1 to 100")
	}

	if config.MaxMatches < 0 || config.PreviewSize < 0 || config.EvictionRetry < 0 || (config.LeadPercent != nil && (*config.LeadPercent < 0 || *config.LeadPercent > 100)) {
		return errors.New("invalid planner_cache search, preview or retry settings")
	}

	return nil
}

type document struct {
	id, owner     string
	plan          string
	revision      int
	checkpoint    string
	recoveredFrom string
	undelivered   string
	size          int64
	accessed      time.Time
	claimed       bool
	consumed      bool
	files         []FileRange
}

type Cache struct {
	mu         sync.Mutex
	config     Config
	dir        string
	aead       cipher.AEAD
	storage    *storage
	scratch    map[*Scratch]bool
	index      map[string]*list.Element
	recoveries map[string]bool
	recent     list.List
	used       int64
	timer      *time.Timer
}

func New(config *Config) (*Cache, error) {
	config = config.WithDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if config.Persists() {
		return nil, errors.New("persistent planner_cache requires an unlocked vault")
	}

	parent := config.Directory
	if parent == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}

		parent = filepath.Join(base, "llmgw")
	}

	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}

	var key [32]byte
	rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	clear(key[:])
	if err != nil {
		return nil, err
	}

	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp(parent, "planner-*")
	if err != nil {
		return nil, err
	}

	return &Cache{config: *config, dir: dir, aead: aead, index: make(map[string]*list.Element)}, nil
}

func (cache *Cache) Close() error {
	if cache == nil {
		return nil
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.aead == nil {
		return nil
	}

	if cache.timer != nil {
		cache.timer.Stop()
	}

	var cleanup error
	for file := range cache.scratch {
		cleanup = errors.Join(cleanup, file.remove())
	}

	defer func() {
		cache.aead, cache.index = nil, nil
		cache.recoveries = nil
		cache.recent.Init()
		cache.used = 0
	}()
	if cache.storage != nil {
		return errors.Join(cleanup, cache.persist(), cache.storage.lock.Close())
	}

	return errors.Join(cleanup, os.RemoveAll(cache.dir))
}

type Scratch struct {
	cache *Cache
	entry document
}

func (cache *Cache) NewScratch(owner string, data []byte) (*Scratch, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.aead == nil {
		return nil, os.ErrClosed
	}

	file := &Scratch{cache: cache, entry: document{owner: owner + ":" + rand.Text(), id: scratchPrefix + rand.Text()}}
	if err := file.write(data, os.O_CREATE|os.O_EXCL); err != nil {
		return nil, err
	}

	if cache.scratch == nil {
		cache.scratch = make(map[*Scratch]bool)
	}

	cache.scratch[file] = true
	return file, nil
}

func (file *Scratch) write(data []byte, flags int) error {
	cache := file.cache
	size := int64(len(data)) + int64(cache.aead.Overhead())
	if size > int64(cache.config.QuotaBytes)-(cache.used-file.entry.size) {
		return ErrQuota
	}

	path := filepath.Join(cache.dir, file.entry.id)
	out, err := os.OpenFile(path, os.O_WRONLY|flags, 0600)
	if err != nil {
		return err
	}

	sealed := cache.aead.Seal(nil, nil, data, []byte(file.entry.owner+":"+file.entry.id))
	_, err = out.Write(sealed)
	if err := errors.Join(err, out.Close()); err != nil {
		os.Remove(path)
		return err
	}

	cache.used += size - file.entry.size
	file.entry.size = size
	return nil
}

func (file *Scratch) Replace(data []byte) error {
	file.cache.mu.Lock()
	defer file.cache.mu.Unlock()
	if !file.cache.scratch[file] {
		return ErrMissing
	}

	return file.write(data, os.O_TRUNC)
}

func (file *Scratch) Read() ([]byte, error) {
	file.cache.mu.Lock()
	defer file.cache.mu.Unlock()
	if !file.cache.scratch[file] {
		return nil, ErrMissing
	}

	return file.cache.decrypt(&file.entry)
}

func (file *Scratch) Close() error {
	file.cache.mu.Lock()
	defer file.cache.mu.Unlock()
	return file.remove()
}

func (file *Scratch) remove() error {
	cache := file.cache
	if !cache.scratch[file] {
		return nil
	}

	if err := os.Remove(filepath.Join(cache.dir, file.entry.id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	cache.used -= file.entry.size
	delete(cache.scratch, file)
	file.entry.owner = ""
	return nil
}

func (cache *Cache) remove(element *list.Element) error {
	entry := element.Value.(*document)
	if err := os.Remove(filepath.Join(cache.dir, entry.id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	cache.used -= entry.size
	delete(cache.index, entry.id)
	delete(cache.recoveries, entry.recoveredFrom)
	cache.recent.Remove(element)
	return nil
}

func (cache *Cache) trimSnapshots() error {
	retention := cache.config.SnapshotsPerPlan
	if retention.Full {
		return nil
	}

	keep := retention.Count
	var latest map[string]int
	if keep > latestOnly {
		latest = make(map[string]int)
		for _, element := range cache.index {
			entry := element.Value.(*document)
			latest[entry.plan] = max(latest[entry.plan], entry.revision)
		}
	}

	for _, element := range cache.index {
		entry := element.Value.(*document)
		if !entry.consumed || entry.recoveredFrom != "" {
			continue
		}

		if keep == latestOnly || latest[entry.plan]-entry.revision >= keep {
			if err := cache.remove(element); err != nil {
				return err
			}
		}
	}

	return nil
}

func (cache *Cache) evict(limit int64) error {
	cutoff := time.Now().Add(-time.Duration(cache.config.IdleTTL))
	for oldest := cache.recent.Back(); oldest != nil; oldest = cache.recent.Back() {
		entry := oldest.Value.(*document)
		if limit >= 0 && cache.used <= limit && entry.accessed.After(cutoff) {
			break
		}

		if err := cache.remove(oldest); err != nil {
			return err
		}
	}

	return nil
}

func (cache *Cache) expire() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.timer = nil
	if cache.aead == nil {
		return
	}

	before := cache.used
	err := cache.trimSnapshots()
	if err == nil {
		err = cache.evict(int64(cache.config.QuotaBytes))
	}

	if before != cache.used && err == nil {
		err = cache.persist()
	}
	if oldest := cache.recent.Back(); oldest != nil {
		delay := time.Until(oldest.Value.(*document).accessed.Add(time.Duration(cache.config.IdleTTL)))
		if err != nil {
			delay = time.Duration(cache.config.EvictionRetry)
		}

		cache.timer = time.AfterFunc(delay, cache.expire)
	}
}

func (cache *Cache) Put(owner string, value any) (string, error) {
	return cache.PutCheckpoint(owner, value, "")
}

func (cache *Cache) PutCheckpoint(owner string, value any, checkpoint string) (string, error) {
	return cache.SaveTurn(owner, value, checkpoint, "", "")
}

func (cache *Cache) SaveTurn(owner string, value any, checkpoint, previous, recoveredFrom string) (string, error) {
	if owner == "" {
		return "", ErrMissing
	}

	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}

	defer clear(data)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.aead == nil {
		return "", os.ErrClosed
	}

	var prior *document
	if previous != "" {
		element := cache.index[previous]
		if element == nil {
			return "", ErrMissing
		}

		prior = element.Value.(*document)
		if prior.owner != owner || !prior.claimed || prior.consumed {
			return "", ErrMissing
		}
	}

	size := int64(len(data) + cache.aead.Overhead())
	limit := int64(cache.config.QuotaBytes)
	var reserved int64
	for file := range cache.scratch {
		reserved += file.entry.size
	}

	if size > limit-reserved || cache.used > limit {
		return "", ErrQuota
	}

	id := rand.Text()
	sealed := cache.aead.Seal(nil, nil, data, []byte(owner+":"+id))
	path := filepath.Join(cache.dir, id)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}

	_, err = file.Write(sealed)
	if err == nil && cache.storage != nil {
		err = file.Sync()
	}

	if err := errors.Join(err, file.Close()); err != nil {
		os.Remove(path)
		return "", err
	}

	entry := &document{id: id, owner: owner, plan: id, checkpoint: checkpoint, recoveredFrom: recoveredFrom, size: size, accessed: time.Now()}
	if prior != nil {
		entry.plan, entry.revision = prior.plan, prior.revision+1
		entry.recoveredFrom = cmp.Or(recoveredFrom, prior.recoveredFrom)
		prior.recoveredFrom = ""
		prior.consumed = true
	}

	cache.index[id] = cache.recent.PushFront(entry)
	cache.used += size
	if err := cache.persist(); err != nil {
		if prior != nil {
			prior.consumed = false
			if recoveredFrom == "" {
				prior.recoveredFrom = entry.recoveredFrom
			}
		}

		cache.recent.Remove(cache.index[id])
		delete(cache.index, id)
		cache.used -= size
		os.Remove(path)
		return "", err
	}

	if retention := cache.config.SnapshotsPerPlan; prior != nil && !retention.Full {
		if retention.Count == latestOnly {
			err = cache.remove(cache.index[previous])
		} else {
			err = cache.trimSnapshots()
		}
	}

	if cache.used > limit {
		percent := int64(cache.config.LRUPercent)
		limit = max(size+reserved, limit/100*percent+(limit%100)*percent/100)
	}

	if err == nil {
		err = cache.evict(limit)
	}

	if err != nil {
		if cache.timer != nil {
			cache.timer.Stop()
		}

		cache.timer = time.AfterFunc(time.Duration(cache.config.EvictionRetry), cache.expire)
	} else if cache.timer == nil {
		cache.timer = time.AfterFunc(time.Duration(cache.config.IdleTTL), cache.expire)
	}

	return id, nil
}

func (cache *Cache) decrypt(entry *document) ([]byte, error) {
	file, err := os.Open(filepath.Join(cache.dir, entry.id))
	if err != nil {
		return nil, ErrMissing
	}

	defer file.Close()
	sealed, err := io.ReadAll(io.LimitReader(file, entry.size+1))
	if err != nil || int64(len(sealed)) != entry.size {
		return nil, ErrMissing
	}

	data, err := cache.aead.Open(nil, nil, sealed, []byte(entry.owner+":"+entry.id))
	if err != nil {
		return nil, ErrMissing
	}

	return data, nil
}

func (cache *Cache) touch(element *list.Element) {
	element.Value.(*document).accessed = time.Now()
	cache.recent.MoveToFront(element)
}

func (cache *Cache) Checkpoint(owner, fingerprint string) (string, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	var found string
	for _, element := range cache.index {
		entry := element.Value.(*document)
		if entry.owner != owner || entry.checkpoint != fingerprint || entry.claimed || time.Since(entry.accessed) >= time.Duration(cache.config.IdleTTL) {
			continue
		}

		if found != "" {
			return "", errors.New("ambiguous checkpoint; supply the X-LLMGW-Resume handle")
		}

		found = entry.id
	}

	if found == "" || fingerprint == "" {
		return "", ErrMissing
	}

	return found, nil
}

func (cache *Cache) BeginRecovery(id string) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if id == "" || cache.aead == nil || cache.index[id] != nil || cache.recoveries[id] {
		return false
	}

	if cache.recoveries == nil {
		cache.recoveries = make(map[string]bool)
	}

	cache.recoveries[id] = true
	return true
}

func (cache *Cache) EndRecovery(id, replacement string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry := cache.index[replacement]; entry != nil && cache.recoveries[id] {
		entry.Value.(*document).recoveredFrom = id
	} else {
		delete(cache.recoveries, id)
	}
}

func (cache *Cache) SetClaimed(owner, id string, claimed bool) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	element := cache.index[id]
	if element == nil {
		return false
	}

	entry := element.Value.(*document)
	if entry.owner != owner || entry.consumed || entry.claimed == claimed {
		return false
	}

	entry.claimed = claimed
	return true
}

func (cache *Cache) MarkUndelivered(owner, id, request string) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	element := cache.index[id]
	if element == nil || request == "" {
		return ErrMissing
	}

	entry := element.Value.(*document)
	if entry.owner != owner || entry.claimed || entry.consumed {
		return ErrMissing
	}

	entry.undelivered = request
	return cache.persist()
}

func (cache *Cache) TakeUndelivered(owner, request string) (string, []byte, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if request == "" {
		return "", nil, ErrMissing
	}

	for _, element := range cache.index {
		entry := element.Value.(*document)
		if entry.owner != owner || entry.undelivered != request || entry.claimed || entry.consumed || time.Since(entry.accessed) >= time.Duration(cache.config.IdleTTL) {
			continue
		}

		data, err := cache.decrypt(entry)
		if err != nil {
			return "", nil, err
		}

		entry.undelivered = ""
		if err := cache.persist(); err != nil {
			entry.undelivered = request
			clear(data)
			return "", nil, err
		}

		cache.touch(element)
		return entry.id, data, nil
	}

	return "", nil, ErrMissing
}

func (cache *Cache) Get(owner, id string) ([]byte, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	element := cache.index[id]
	if element == nil {
		return nil, ErrMissing
	}

	entry := element.Value.(*document)
	if entry.owner != owner || time.Since(entry.accessed) >= time.Duration(cache.config.IdleTTL) {
		return nil, ErrMissing
	}

	data, err := cache.decrypt(entry)
	if err == nil {
		cache.touch(element)
	}

	return data, err
}

type Match struct {
	ID      string `json:"id"`
	Preview string `json:"preview"`
}

type Usage struct {
	Documents  int   `json:"documents"`
	Bytes      int64 `json:"bytes"`
	Quota      int64 `json:"quota"`
	Persistent bool  `json:"persistent"`
}

func (cache *Cache) Usage() Usage {
	if cache == nil {
		return Usage{}
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	return Usage{Documents: len(cache.index) + len(cache.scratch), Bytes: cache.used, Quota: int64(cache.config.QuotaBytes), Persistent: cache.config.Persists()}
}

type DocumentInfo struct {
	ID         string `json:"-"`
	Owner      string `json:"-"`
	Bytes      int64
	Accessed   time.Time
	Expires    time.Time
	Checkpoint bool
	Claimed    bool
	Consumed   bool
}

type FileRange struct {
	Path    string    `json:"path"`
	Start   int       `json:"start"`
	End     int       `json:"end"`
	Fetched time.Time `json:"fetched"`
	Bytes   int       `json:"bytes"`
	Saved   bool      `json:"saved"`
}

func (cache *Cache) Inventory(owner string) []DocumentInfo {
	if cache == nil {
		return nil
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	var items []DocumentInfo
	for element := cache.recent.Front(); element != nil; element = element.Next() {
		entry := element.Value.(*document)
		expires := entry.accessed.Add(time.Duration(cache.config.IdleTTL))
		if !now.Before(expires) || owner != "" && entry.owner != owner {
			continue
		}

		items = append(items, DocumentInfo{
			ID: entry.id, Owner: entry.owner, Bytes: entry.size, Accessed: entry.accessed, Expires: expires,
			Checkpoint: entry.checkpoint != "", Claimed: entry.claimed || entry.consumed, Consumed: entry.consumed,
		})
	}

	return items
}

func (cache *Cache) retained(item DocumentInfo) *document {
	element := cache.index[item.ID]
	if element == nil {
		return nil
	}

	entry := element.Value.(*document)
	if entry.owner != item.Owner || time.Since(entry.accessed) >= time.Duration(cache.config.IdleTTL) {
		return nil
	}

	return entry
}

func (cache *Cache) available(item DocumentInfo) *document {
	entry := cache.retained(item)
	if entry == nil || entry.claimed || entry.consumed {
		return nil
	}

	return entry
}

func (cache *Cache) Describe(item DocumentInfo, summary any) error {
	cache.mu.Lock()
	entry := cache.retained(item)
	if entry == nil {
		cache.mu.Unlock()
		return ErrMissing
	}

	data, err := cache.decrypt(entry)
	cache.mu.Unlock()
	if err != nil {
		return err
	}
	defer clear(data)

	return json.Unmarshal(data, summary)
}

func (cache *Cache) Inspect(item DocumentInfo) ([]byte, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.available(item)
	if entry == nil {
		return nil, ErrMissing
	}

	return cache.decrypt(entry)
}

func (cache *Cache) FileRanges(item DocumentInfo, extract func([]byte) ([]FileRange, error)) ([]FileRange, error) {
	cache.mu.Lock()
	entry := cache.available(item)
	if entry == nil {
		cache.mu.Unlock()
		return nil, ErrMissing
	}

	if entry.files != nil {
		files := entry.files
		cache.mu.Unlock()
		return files, nil
	}

	data, err := cache.decrypt(entry)
	cache.mu.Unlock()
	if err != nil {
		return nil, err
	}

	defer clear(data)
	files, err := extract(data)
	if err != nil {
		return nil, err
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.available(item) != entry {
		return nil, ErrMissing
	}

	entry.files = files
	return files, nil
}

func (cache *Cache) PreviewLimit() int {
	return int(cache.config.PreviewSize)
}

func (cache *Cache) Search(owner, query string) []Match {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	matches := []Match{}
	var hits []*list.Element
	width, percent := cache.PreviewLimit(), *cache.config.LeadPercent
	lead := width/100*percent + width%100*percent/100
	for element := cache.recent.Front(); element != nil && len(matches) < cache.config.MaxMatches; element = element.Next() {
		entry := element.Value.(*document)
		if entry.owner != owner || time.Since(entry.accessed) >= time.Duration(cache.config.IdleTTL) {
			continue
		}

		data, err := cache.decrypt(entry)
		if err != nil {
			continue
		}

		if index := bytes.Index(data, []byte(query)); index >= 0 {
			start := max(0, index-min(lead, max(0, width-len(query))))
			end := start + min(len(data)-start, width)
			matches = append(matches, Match{ID: entry.id, Preview: string(data[start:end])})
			hits = append(hits, element)
		}

		clear(data)
	}

	for index := len(hits) - 1; index >= 0; index-- {
		cache.touch(hits[index])
	}

	return matches
}
