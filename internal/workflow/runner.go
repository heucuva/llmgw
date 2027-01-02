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
)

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

func (runner *Runner) selectContext(missingProject bool) error {
	if runner.Team != "" {
		if _, ok := runner.Teams[runner.Team]; !ok {
			return fmt.Errorf("unknown team %q", runner.Team)
		}
	} else if !missingProject {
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

	if missingProject {
		return nil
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
	} else if model.MissingCredential() {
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
