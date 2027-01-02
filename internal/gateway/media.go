package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	mediaWAV  = "audio/wav"
	mediaPNG  = "image/png"
	mediaJPEG = "image/jpeg"
	mediaMP4  = "video/mp4"
	mediaPDF  = "application/pdf"
	mediaDOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	mediaText = "text/plain"
)

var (
	errMediaType     = errors.New("invalid or unsupported media")
	errMediaLimit    = errors.New("media quota or size exceeded")
	errMediaTool     = errors.New("media processor unavailable")
	errMediaProvider = errors.New("media provider failed")
	errMediaDenied   = errors.New("media operation not permitted")
	errMediaBusy     = errors.New("media capacity reached")
)

type MediaPolicy struct {
	MaxFiles      int                  `json:"max_files"`
	MaxFileBytes  units.ByteSize       `json:"max_file_bytes"`
	MaxBytes      units.ByteSize       `json:"max_bytes"`
	MaxPixels     int                  `json:"max_pixels"`
	MaxPages      int                  `json:"max_pages"`
	MaxDuration   units.Duration       `json:"max_duration"`
	MaxConcurrent int                  `json:"max_concurrent"`
	Timeout       units.Duration       `json:"timeout"`
	TTL           units.Duration       `json:"ttl"`
	Tools         map[string]MediaTool `json:"tools,omitempty"`
	Pools         map[string]MediaPool `json:"pools,omitempty"`
}

func (c Config) validateMedia() error {
	p := c.Sessions.Media
	if p == nil {
		return nil
	}
	limits := c.Runtime.WithDefaults()
	if p.MaxFileBytes > maxRequestSize || int64(p.MaxFileBytes)*4/3+2048 > int64(min(limits.RequestBytes, limits.ReplyBytes)) {
		return errors.New("sessions.media.max_file_bytes needs room for base64 and metadata within both runtime byte limits")
	}

	if p.MaxFiles < 1 || p.MaxFileBytes < 1 || p.MaxBytes < p.MaxFileBytes || p.MaxBytes > c.Sessions.QuotaBytes || p.MaxFileBytes > maxRequestSize ||
		p.MaxPixels < 1 || p.MaxPixels > 40000000 || p.MaxPages < 1 || p.MaxPages > 1000 || p.MaxDuration <= 0 || p.MaxDuration > units.Duration(time.Hour) ||
		p.MaxConcurrent < 1 || p.Timeout <= 0 || p.Timeout > units.Duration(time.Hour) || p.TTL <= 0 {
		return errors.New("sessions.media requires positive quotas, bounded pixels, pages, duration, concurrency, timeout and TTL")
	}
	for name, tool := range p.Tools {
		if !slices.Contains([]string{"pdftotext", "ffmpeg", "ffprobe"}, name) || validatePinnedFile(tool.Path, tool.SHA256) != nil {
			return errors.New("invalid media tool or executable pin")
		}
	}
	_, port, _ := net.SplitHostPort(c.Listen)
	for name, pool := range p.Pools {
		if c.ListenerAccess == nil || !routeName.MatchString(name) || len(pool.Users) == 0 || len(pool.Endpoints) == 0 || pool.Capacity < 1 || pool.Capacity > p.MaxConcurrent ||
			strings.TrimSpace(pool.Model) == "" || pool.KeyEnv != "" && !providerKeyName.MatchString(pool.KeyEnv) ||
			pool.remote() && !c.AllowRemote {
			return fmt.Errorf("invalid or unauthorized media pool %q", name)
		}
		for i, user := range pool.Users {
			if slices.Contains(pool.Users[:i], user) || !slices.Contains(c.ListenerAccess.grantedScopes(user), scopeMediaRead) {
				return errors.New("media pool requires distinct media:read users")
			}
		}
		for _, raw := range pool.Endpoints {
			u := oauthURL(raw, port)
			if u == nil || !net.ParseIP(u.Hostname()).IsLoopback() && !(ResearchSource{URL: raw}).ValidURL() ||
				net.ParseIP(u.Hostname()).IsLoopback() != net.ParseIP(oauthURL(pool.Endpoints[0], port).Hostname()).IsLoopback() {
				return errors.New("media endpoints must share one local or public trust boundary")
			}
		}
		if err := pool.validate(); err != nil {
			return fmt.Errorf("media pool %s: %w", name, err)
		}
	}
	return nil
}

type storedMedia struct {
	Owner string    `json:"owner"`
	User  string    `json:"user"`
	Info  MediaInfo `json:"info"`
	Data  []byte    `json:"data"`
}

func (index *sessionIndex) initMedia(now time.Time) (bool, error) {
	if index.Media == nil {
		index.Media = make(map[string]*storedMedia)
	}
	changed := false
	for id, file := range index.Media {
		if file == nil || file.Info.ID != id || !apikey.ValidName(id) || !apikey.ValidName(file.Owner) || !apikey.ValidName(file.User) || file.Info.Bytes != len(file.Data) ||
			len(file.Data) == 0 || !validAttachmentName(file.Info.Name) || !file.Info.Expires.After(file.Info.Created) {
			return false, errors.New("invalid encrypted media record")
		}
		if !file.Info.Expires.After(now) {
			delete(index.Media, id)
			changed = true
			continue
		}

		sum := sha256.Sum256(file.Data)
		if hex.EncodeToString(sum[:]) != file.Info.SHA256 {
			return false, errors.New("invalid encrypted media digest")
		}
	}
	return changed, nil
}

func (file *storedMedia) owned(owner, user string) bool {
	return file != nil && file.Owner == owner && file.User == user
}

func (index sessionIndex) mediaSpace(p *MediaPolicy, owner, user string, amount int) bool {
	files, size := 1, int64(amount)
	for _, file := range index.Media {
		if file.owned(owner, user) {
			size += int64(file.Info.Bytes)
			files++
		}
	}
	return files <= p.MaxFiles && size <= int64(p.MaxBytes) && amount <= int(p.MaxFileBytes)
}

func (index sessionIndex) storeMedia(p *MediaPolicy, owner, user string, now time.Time, info MediaInfo, data []byte) (MediaInfo, error) {
	if !index.mediaSpace(p, owner, user, len(data)) {
		return MediaInfo{}, errMediaLimit
	}

	sum := sha256.Sum256(data)
	info.ID, info.Bytes, info.SHA256 = rand.Text(), len(data), hex.EncodeToString(sum[:])
	info.Created, info.Expires = now, now.Add(time.Duration(p.TTL))
	index.Media[info.ID] = &storedMedia{Owner: owner, User: user, Info: info, Data: data}
	return info, nil
}

type mediaRuntime struct {
	// Live operations are registered under Handler.mu, including during admission.
	live   map[chan struct{}]context.CancelFunc
	closed bool
	mu     sync.Mutex
	active int
	stats  map[string]MediaStats
}

func (m *mediaRuntime) acquire(p *MediaPolicy, name string) (string, func(*MediaCharge), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stats == nil {
		m.stats = make(map[string]MediaStats)
	}
	pool := p.Pools[name]
	stats := m.stats[name]
	if m.active >= p.MaxConcurrent || name != "" && stats.Active >= pool.Capacity {
		return "", nil, errMediaBusy
	}
	m.active++
	var endpoint string
	if name != "" {
		endpoint = pool.Endpoints[stats.Calls%int64(len(pool.Endpoints))]
		stats.Calls++
		stats.Active++
		stats.Operation, stats.Unit = pool.Operation, pool.Unit
		m.stats[name] = stats
	}
	return endpoint, func(charge *MediaCharge) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.active--
		if name == "" {
			return
		}
		current := m.stats[name]
		current.Active--
		if charge == nil {
			current.Failed++
		} else {
			current.Quantity += charge.Quantity
		}
		m.stats[name] = current
	}, nil
}
