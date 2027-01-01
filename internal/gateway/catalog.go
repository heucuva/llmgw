package gateway

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/heucuva/llmgw/internal/profile"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

func builtinWorkflows() map[string]WorkflowDefinition {
	chatInputs, chatSteps := inference.Chat[Workload]()
	return map[string]WorkflowDefinition{
		agentWorkflow: {Steps: inference.Agent[Workload]()},
		chatWorkflow:  {Inputs: chatInputs, Steps: chatSteps},
	}
}

// SuggestedWorkflows includes optional built-in routes before enrollment
// filters out pools that setup has not created yet.
func (config Config) SuggestedWorkflows() map[string]WorkflowDefinition {
	definitions := builtinWorkflows()
	for name, definition := range config.Workflows {
		if definition.Disabled || definition.Deleted {
			delete(definitions, name)
		} else {
			definitions[name] = definition
		}
	}

	return definitions
}

func (config Config) enrolledBuiltins() map[string]WorkflowDefinition {
	if config.Endpoints != nil {
		config = config.WithPools()
	}

	definitions := builtinWorkflows()
	for index := range definitions[agentWorkflow].Steps {
		step := &definitions[agentWorkflow].Steps[index]
		switch step.Type {
		case inference.Execute:
			var enrolled map[string]string
			for category, label := range config.Classification.withDefaults().Categories {
				if pool := step.CategoryPool(category); !label.Disabled && config.hasMember(pool, "") {
					if enrolled == nil {
						enrolled = make(map[string]string)
					}

					enrolled[category] = pool
				}
			}

			step.CategoryPools = enrolled
		case inference.Synthesize:
			if config.Planner.FollowupWorkload != "" || !config.hasMember(step.Pool, "") {
				step.Pool = ""
			}
		}
	}

	for key, input := range definitions[chatWorkflow].Inputs {
		input.Options = slices.DeleteFunc(input.Options, func(option inference.Option) bool {
			name := option.PoolName()
			return name != "" && !config.hasMember(name, ChatAPI)
		})
		definitions[chatWorkflow].Inputs[key] = input
	}

	return definitions
}

func (config Config) hasMember(name, api string) bool {
	group := config.Pool(name)
	if group == nil || group.Disabled {
		return false
	}

	for _, member := range group.Members {
		model := config.Model(member.Model)
		if model == nil || member.Disabled || model.Disabled || model.Remote && !config.AllowRemote {
			continue
		}

		if api == "" || slices.Contains(model.APIs, api) {
			return true
		}
	}

	return false
}

type WorkflowEntry struct {
	Name        string              `json:"name"`
	Builtin     bool                `json:"builtin"`
	Overridden  bool                `json:"overridden"`
	Status      string              `json:"status"`
	Definition  WorkflowDefinition  `json:"definition"`
	Effective   WorkflowDefinition  `json:"effective"`
	Permissions WorkflowPermissions `json:"permissions"`
}

type WorkflowPermissions struct {
	View   bool `json:"view"`
	Run    bool `json:"run"`
	Toggle bool `json:"toggle"`
	Manage bool `json:"manage"`
}

func AdminWorkflowPermissions(string) WorkflowPermissions {
	return WorkflowPermissions{View: true, Run: true, Toggle: true, Manage: true}
}

type WorkflowChange struct {
	Name       string              `json:"name"`
	Action     string              `json:"action"`
	Definition *WorkflowDefinition `json:"definition,omitempty"`
}

type WorkflowLibrary struct {
	Entries       []WorkflowEntry `json:"entries"`
	DefaultSteps  []WorkflowStep  `json:"default_steps,omitempty"`
	Revision      string          `json:"revision"`
	SavedRevision string          `json:"-"`
	Enabled       bool            `json:"enabled"`
	Planner       bool            `json:"planner"`
	Create        bool            `json:"create"`
	path          string
	source        []byte
	config        Config
	access        func(string) WorkflowPermissions
}

func WorkflowRevision(data []byte) string {
	return fmt.Sprintf(`"%x"`, sha256.Sum256(data))
}

func OpenWorkflowLibrary(path string, access func(string) WorkflowPermissions) (*WorkflowLibrary, error) {
	if access == nil {
		return nil, os.ErrPermission
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	config, err := decodeConfig(path, data)
	if err != nil {
		return nil, err
	}

	planner := config.Pool(plannerPool)
	library := &WorkflowLibrary{
		path: path, source: data, config: config, access: access,
		Revision: WorkflowRevision(data), Create: access("").Manage,
		Enabled: config.Router.Enabled == nil || *config.Router.Enabled,
		Planner: planner != nil && !planner.Disabled && len(planner.Members) > 0,
		Entries: []WorkflowEntry{},
	}
	if library.Create {
		library.DefaultSteps = config.enrolledBuiltins()[agentWorkflow].Steps
	}

	for _, entry := range config.WorkflowCatalog() {
		entry.Permissions = access(entry.Name)
		if entry.Permissions.View {
			library.Entries = append(library.Entries, entry)
		}
	}

	return library, nil
}

var ErrWorkflowConflict = errors.New("profile changed; refresh and review before saving")

func (library *WorkflowLibrary) Save(revision string, change WorkflowChange) (string, error) {
	permissions := library.access(change.Name)
	allowed := permissions.Manage
	if change.Action == "enable" || change.Action == "disable" {
		allowed = permissions.Toggle
	}
	if !allowed || change.Action == "create" && !library.Create {
		return "", os.ErrPermission
	}
	if revision != library.Revision {
		return "", ErrWorkflowConflict
	}

	config, err := library.config.ChangeWorkflow(change.Name, change.Action, change.Definition)
	if err != nil {
		return "", err
	}

	var value any
	if definition, exists := config.Workflows[change.Name]; exists {
		value = definition
	}

	data, err := profile.ReplaceEntry(library.path, library.source, "workflows", change.Name, value, config.Runtime.WithDefaults().ProfileIndent)
	if err != nil {
		return "", err
	}
	check, err := decodeConfig(library.path, data)
	if err != nil {
		return "", err
	}
	if config.Fingerprint() != check.Fingerprint() {
		return "", errors.New("profile conversion would change unrelated settings")
	}

	path := library.path
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("only regular profiles can be replaced")
	}
	staged, err := os.CreateTemp(filepath.Dir(path), ".llmgw-workflows-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(staged.Name())
	_, err = staged.Write(data)
	if err = errors.Join(err, staged.Close()); err != nil {
		return "", err
	}

	backup, err := profile.VerifiedBackup(path, "workflows", library.source)
	if err != nil {
		return "", err
	}

	if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, library.source) {
		return "", ErrWorkflowConflict
	}

	if err := os.Rename(staged.Name(), path); err != nil {
		return "", err
	}
	library.SavedRevision = WorkflowRevision(data)
	return backup, nil
}

func (config Config) WorkflowCatalog() []WorkflowEntry {
	builtins := config.enrolledBuiltins()
	preview := config
	preview.Workflows = maps.Clone(config.Workflows)
	for name, definition := range preview.Workflows {
		if !definition.Disabled {
			continue
		}

		if original, builtin := builtins[name]; builtin && len(definition.Steps) == 0 {
			definition = original
		}

		definition.Disabled = false
		preview.Workflows[name] = definition
	}

	_, effective := preview.workflowDefaults()
	entries := make([]WorkflowEntry, 0, len(effective))
	for _, name := range slices.Sorted(maps.Keys(effective)) {
		original, builtin := builtins[name]
		definition, saved := config.Workflows[name]
		entry := WorkflowEntry{Name: name, Builtin: builtin, Status: "enabled", Effective: effective[name]}
		entry.Effective.Disabled = definition.Disabled
		entry.Effective.Deleted = definition.Deleted
		if program, err := inference.Compile(name, entry.Effective.Steps, entry.Effective.Roles); err == nil && len(program.Stages) > 0 {
			entry.Effective.Steps = slices.Concat(program.Queries, program.Stages)
		}

		switch {
		case definition.Deleted:
			entry.Status = "deleted"
		case definition.Disabled:
			entry.Status = "disabled"
		}

		entry.Overridden = builtin && saved && len(definition.Steps) != 0
		if builtin && !entry.Overridden {
			definition = original
		}
		entry.Definition = definition
		entries = append(entries, entry)
	}

	return entries
}

func (config Config) ChangeWorkflow(name, action string, input *WorkflowDefinition) (Config, error) {
	_, builtin := builtinWorkflows()[name]
	current, saved := config.Workflows[name]
	exists := (builtin || saved) && !current.Deleted
	if action != "create" && action != "restore" && !exists {
		return Config{}, fmt.Errorf("unknown workflow %q", name)
	}

	config.Workflows = maps.Clone(config.Workflows)
	if config.Workflows == nil {
		config.Workflows = make(map[string]WorkflowDefinition)
	}

	switch action {
	case "create", "edit":
		if action == "create" && (exists || builtin) {
			return Config{}, errors.New("workflow already exists or is a reserved built-in")
		}
		if input == nil || input.Deleted || len(input.Steps) == 0 {
			return Config{}, errors.New("expected a workflow definition with steps")
		}

		definition := *input
		definition.Disabled = false
		config.Workflows[name] = definition
		if err := config.Validate(); err != nil {
			return Config{}, err
		}

		definition.Disabled = current.Disabled
		config.Workflows[name] = definition
	case "disable":
		current.Disabled = true
		config.Workflows[name] = current
	case "enable":
		if builtin && len(current.Steps) == 0 {
			delete(config.Workflows, name)
		} else {
			current.Disabled = false
			config.Workflows[name] = current
		}
	case "delete":
		if builtin {
			config.Workflows[name] = WorkflowDefinition{Disabled: true, Deleted: true}
		} else {
			delete(config.Workflows, name)
		}
	case "restore":
		if !builtin {
			return Config{}, errors.New("only a built-in workflow can be restored")
		}
		delete(config.Workflows, name)
	default:
		return Config{}, errors.New("unknown workflow action")
	}

	return config, config.Validate()
}
