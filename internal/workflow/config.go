package workflow

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/profile"
	"github.com/heucuva/llmgw/internal/units"
)

type Settings struct {
	Backends     map[string]Backend   `json:"backends,omitempty"`
	Roles        map[string]Role      `json:"roles,omitempty"`
	Teams        map[string]Team      `json:"teams,omitempty"`
	Ecosystems   map[string]Ecosystem `json:"ecosystems,omitempty"`
	Environment  []string             `json:"environment,omitempty"`
	MaxItems     int                  `json:"max_items,omitempty"`
	DiffBytes    units.ByteSize       `json:"diff_bytes,omitempty"`
	ReviewPrompt string               `json:"review_prompt,omitempty"`
	PatchPrompt  string               `json:"patch_prompt,omitempty"`
}

func loadSettings(base string) (Settings, error) {
	var settings Settings
	found := false
	for _, extension := range []string{".yaml", ".yml", ".json"} {
		path := base + extension
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return settings, err
		}

		if found {
			return settings, fmt.Errorf("multiple settings files for %s", base)
		}

		found = true
		if err := profile.Read(path, &settings); err != nil {
			return settings, err
		}
	}

	return settings, nil
}

func Open(options Options, config gateway.Config, models []gateway.WorkflowModel) (*Runner, error) {
	const defaultMaxItems = 256
	root, err := filepath.Abs(options.Directory)
	if err != nil {
		return nil, err
	}

	options.Directory, err = filepath.EvalSymlinks(root)
	missingProject := errors.Is(err, os.ErrNotExist) && options.OnMissingProject != nil
	switch {
	case missingProject:
		options.OnMissingProject(root)
		options.Directory = root
		options.ProjectWorkflows, options.ProjectBackends = false, false

	case err != nil:
		return nil, err

	default:
		if info, err := os.Stat(options.Directory); err != nil || !info.IsDir() {
			return nil, errors.New("workflow project must be a directory")
		}
	}

	settings, err := loadSettings(options.Profile + ".workflows")
	if err != nil {
		return nil, err
	}

	projectDir := filepath.Join(options.Directory, ".llmgw")
	if options.ProjectBackends {
		local, err := loadSettings(filepath.Join(projectDir, "config"))
		if err != nil {
			return nil, err
		}

		if settings.Backends == nil {
			settings.Backends = make(map[string]Backend)
		}
		if settings.Roles == nil {
			settings.Roles = make(map[string]Role)
		}

		maps.Copy(settings.Backends, local.Backends)
		maps.Copy(settings.Roles, local.Roles)
	}

	runner := &Runner{Options: options, Settings: settings, Runtime: config.Runtime.WithDefaults(),
		Models: make(map[string]gateway.WorkflowModel), definitions: make(map[string]string), profileID: config.Fingerprint()}
	runner.protected = []string{options.Profile}
	if keys := config.APIKeys; keys != nil {
		runner.protected = append(runner.protected, keys.Vault, keys.UnlockFile)
	}

	runner.MaxItems = cmp.Or(runner.MaxItems, defaultMaxItems)
	runner.DiffBytes = cmp.Or(runner.DiffBytes, runner.Runtime.RequestBytes)
	runner.ReviewPrompt = cmp.Or(runner.ReviewPrompt, defaultReviewPrompt)
	runner.PatchPrompt = cmp.Or(runner.PatchPrompt, defaultPatchPrompt)
	if runner.MaxItems < 1 || runner.DiffBytes < 1 || runner.DiffBytes > runner.Runtime.RequestBytes {
		return nil, errors.New("max_items and diff_bytes must be positive; diff_bytes cannot exceed runtime.request_bytes")
	}

	if err := runner.selectContext(missingProject); err != nil {
		return nil, err
	}

	if err := runner.configureRoles(models); err != nil {
		return nil, err
	}

	if err := runner.discover(filepath.Join(filepath.Dir(options.Profile), "workflows")); err != nil {
		return nil, err
	}

	if options.ProjectWorkflows {
		if err := runner.discover(filepath.Join(projectDir, "workflows")); err != nil {
			return nil, err
		}
	}

	return runner, nil
}
