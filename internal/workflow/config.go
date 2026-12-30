package workflow

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/profile"
	"github.com/heucuva/llmgw/internal/units"
)

type Options struct {
	Directory, Profile, Team          string
	ProjectWorkflows, ProjectBackends bool
}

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

type Backend struct {
	Command    string         `json:"command,omitempty"`
	Args       []string       `json:"args,omitempty"`
	Enabled    *bool          `json:"enabled,omitempty"`
	Timeout    units.Duration `json:"timeout,omitempty"`
	MaxRetries int            `json:"max_retries,omitempty"`
	InputCost  *float64       `json:"input_cost_per_million,omitempty"`
	OutputCost *float64       `json:"output_cost_per_million,omitempty"`
}

type Role struct {
	Description string   `json:"description,omitempty"`
	Backends    []string `json:"backends"`
	Execution   string   `json:"execution,omitempty"`
}

type Team struct {
	Detect []string        `json:"detect"`
	Verify string          `json:"verify,omitempty"`
	Roles  map[string]Role `json:"roles,omitempty"`
}

type Ecosystem struct {
	Knowledge []string           `json:"knowledge"`
	Projects  map[string]Project `json:"projects"`
}

type Project struct {
	Path      string   `json:"path"`
	Type      string   `json:"type,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`
}

type Runner struct {
	Options
	Settings
	Runtime            gateway.Runtime
	Models             map[string]gateway.WorkflowModel
	Ecosystem, Project string
	definitions        map[string]string
	profileID          string
	protected          []string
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
	if err != nil {
		return nil, err
	}

	if info, err := os.Stat(options.Directory); err != nil || !info.IsDir() {
		return nil, errors.New("workflow project must be a directory")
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

	if err := runner.selectContext(); err != nil {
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

func (runner *Runner) selectContext() error {
	if runner.Team != "" {
		if _, ok := runner.Teams[runner.Team]; !ok {
			return fmt.Errorf("unknown team %q", runner.Team)
		}
	} else {
		for _, name := range slices.Sorted(maps.Keys(runner.Teams)) {
			for _, pattern := range runner.Teams[name].Detect {
				if !filepath.IsLocal(pattern) {
					return errors.New("team patterns must be relative")
				}

				matches, err := filepath.Glob(filepath.Join(runner.Directory, pattern))
				if err != nil {
					return err
				}

				if len(matches) != 0 {
					runner.Team = name
					break
				}
			}

			if runner.Team != "" {
				break
			}
		}
	}

	for name, ecosystem := range runner.Ecosystems {
		for id, project := range ecosystem.Projects {
			path := project.Path
			if strings.HasPrefix(path, "~/") {
				home, err := os.UserHomeDir()
				if err != nil {
					return err
				}

				path = filepath.Join(home, path[2:])
			}

			if !filepath.IsAbs(path) {
				return fmt.Errorf("ecosystem project %s requires an absolute path", id)
			}

			if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved == runner.Directory {
				if runner.Project != "" {
					return errors.New("ambiguous ecosystem project")
				}

				runner.Project, runner.Ecosystem = id, name
			}
		}
	}

	return nil
}

func (runner *Runner) configureRoles(models []gateway.WorkflowModel) error {
	roles := make(map[string]Role)
	for _, model := range models {
		if _, exists := runner.Models[model.Name]; !exists || model.Pool == "standard" {
			runner.Models[model.Name] = model
		}

		qualified := model.Pool + "/" + model.Name
		runner.Models[qualified] = model
		role := roles[model.Pool]
		role.Backends = append(role.Backends, qualified)
		roles[model.Pool] = role
	}

	for name, backend := range runner.Backends {
		_, model := runner.Models[name]
		if !identifier.MatchString(name) || model == (backend.Command != "") || backend.MaxRetries < 0 || backend.Timeout < 0 ||
			backend.InputCost != nil && *backend.InputCost < 0 || backend.OutputCost != nil && *backend.OutputCost < 0 {
			return fmt.Errorf("invalid or conflicting workflow backend %q", name)
		}
	}

	if role, exists := roles["standard"]; exists {
		roles[defaultRole] = role
	}

	maps.Copy(roles, runner.Roles)
	maps.Copy(roles, runner.Teams[runner.Team].Roles)
	for name, role := range roles {
		if len(role.Backends) == 0 || !validMode(role.Execution) {
			return fmt.Errorf("invalid role %q", name)
		}

		for index, id := range role.Backends {
			if runner.Models[id].Name == "" && runner.Backends[id].Command == "" || slices.Contains(role.Backends[:index], id) {
				return fmt.Errorf("unknown or duplicate backend %q for role %q", id, name)
			}
		}
	}

	runner.Roles = roles
	return nil
}

func (runner *Runner) discover(directory string) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	for _, entry := range entries {
		extension := filepath.Ext(entry.Name())
		if !entry.Type().IsRegular() || !slices.Contains([]string{".json", ".yaml", ".yml"}, extension) {
			continue
		}

		name := strings.TrimSuffix(entry.Name(), extension)
		if !identifier.MatchString(name) || name == Review || runner.definitions[name] != "" {
			return fmt.Errorf("invalid, reserved or ambiguous workflow name %q", name)
		}

		runner.definitions[name] = filepath.Join(directory, entry.Name())
	}

	return nil
}

func (runner *Runner) Names() []string {
	return append([]string{Review}, slices.Sorted(maps.Keys(runner.definitions))...)
}

type Status struct {
	Name       string         `json:"name"`
	Model      string         `json:"model,omitempty"`
	Command    string         `json:"command,omitempty"`
	Args       []string       `json:"args,omitempty"`
	Timeout    units.Duration `json:"timeout,omitempty"`
	MaxRetries int            `json:"max_retries,omitempty"`
	Remote     bool           `json:"remote,omitempty"`
	Problem    string         `json:"problem,omitempty"`
}

func (runner *Runner) backend(id string) Backend {
	if model := runner.Models[id]; model.Name != "" {
		return runner.Backends[model.Name]
	}

	return runner.Backends[id]
}

func (runner *Runner) status(id string) Status {
	model := runner.Models[id]
	backend := runner.backend(id)
	status := Status{Name: id, Model: model.Model, Remote: model.Remote, Command: backend.Command,
		Args: backend.Args, Timeout: cmp.Or(backend.Timeout, runner.Runtime.RequestTimeout), MaxRetries: backend.MaxRetries}
	if backend.Enabled != nil && !*backend.Enabled {
		status.Problem = "disabled"
	} else if backend.Command != "" {
		if _, err := exec.LookPath(backend.Command); err != nil {
			status.Problem = "executable unavailable"
		}
	} else if model.KeyEnv != "" && os.Getenv(model.KeyEnv) == "" {
		status.Problem = "missing " + model.KeyEnv
	}

	return status
}

func (runner *Runner) BackendsStatus() []Status {
	var result []Status
	for _, id := range slices.Sorted(maps.Keys(runner.Models)) {
		if !strings.Contains(id, "/") {
			result = append(result, runner.status(id))
		}
	}

	for _, id := range slices.Sorted(maps.Keys(runner.Backends)) {
		if runner.Backends[id].Command != "" {
			result = append(result, runner.status(id))
		}
	}

	return result
}
