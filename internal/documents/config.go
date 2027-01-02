package documents

import (
	"cmp"
	"errors"
	"path/filepath"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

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
