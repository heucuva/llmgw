package gateway

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/checkedfile"
	"github.com/heucuva/llmgw/internal/units"
)

const wasmPageBytes = 1 << 16

type ManagedToolPolicy struct {
	Worktrees       *WorktreePolicy        `json:"worktrees,omitempty"`
	Processes       *ProcessPolicy         `json:"processes,omitempty"`
	MaxProgramSteps int                    `json:"max_program_steps,omitempty"`
	MCPResources    bool                   `json:"mcp_resources,omitempty"`
	MaxConcurrent   int                    `json:"max_concurrent"`
	ModuleBytes     units.ByteSize         `json:"module_bytes"`
	MemoryBytes     units.ByteSize         `json:"memory_bytes"`
	InputBytes      units.ByteSize         `json:"input_bytes"`
	OutputBytes     units.ByteSize         `json:"output_bytes"`
	Timeout         units.Duration         `json:"timeout"`
	Tools           map[string]ManagedTool `json:"tools"`
}

type WorktreePolicy struct {
	Projects map[string]TreeProject `json:"projects"`
	MaxTrees int                    `json:"max_trees"`
	MaxBytes units.ByteSize         `json:"max_bytes"`
}

type TreeProject struct {
	Root  string            `json:"root"`
	Files map[string]string `json:"files"`
}

type ProcessPolicy struct {
	MaxHandles int            `json:"max_handles"`
	TTL        units.Duration `json:"ttl"`
}

const (
	treeOpen        = "tree.open"
	treeRead        = "tree.read"
	treeSearch      = "tree.search"
	treeWrite       = "tree.write"
	treePatch       = "tree.patch"
	treeDiff        = "tree.diff"
	treePublish     = "tree.publish"
	treeDrop        = "tree.drop"
	toolProgram     = "program"
	maxProgramSteps = 128
)

func (policy ManagedToolPolicy) validateRegistration(name string, tool ManagedTool, access *ListenerAccess) error {
	var project TreeProject
	if tool.Project != "" {
		if policy.Worktrees == nil || policy.Worktrees.Projects[tool.Project].Root == "" {
			return errors.New("unknown managed project")
		}

		project = policy.Worktrees.Projects[tool.Project]
	}

	if tool.Kind != "" && (tool.Module != "" || tool.SHA256 != "" || tool.Command != nil) || tool.Verify != "" && tool.Kind != treePublish {
		return errors.New("unexpected module or verifier")
	}

	switch tool.Kind {
	case "":
		if err := validatePinnedFile(tool.Module, tool.SHA256); err != nil {
			return err
		}

		cmd := tool.Command
		if cmd == nil {
			if tool.Project != "" {
				return errors.New("project requires command mounts")
			}

			return nil
		}

		if (len(cmd.Mounts) > 0) != (tool.Project != "") || cmd.Background && policy.Processes == nil {
			return errors.New("command needs explicit mount and process policies")
		}

		for i, alias := range cmd.Mounts {
			if project.Files[alias] == "" || slices.Contains(cmd.Mounts[:i], alias) {
				return errors.New("invalid command mount")
			}
		}

		for key, value := range cmd.Env {
			if !providerKeyName.MatchString(key) || strings.ContainsRune(value, 0) {
				return errors.New("invalid fixed environment")
			}
		}

		for _, arg := range cmd.Args {
			if strings.ContainsRune(arg, 0) {
				return errors.New("invalid fixed argument")
			}
		}
	case toolProgram:
		if policy.MaxProgramSteps == 0 || tool.Project != "" {
			return errors.New("program requires max_program_steps and no project")
		}
	case treeOpen, treeRead, treeSearch, treeWrite, treePatch, treeDiff, treePublish, treeDrop:
		if tool.Project == "" {
			return errors.New("tree tool requires a project")
		}

		if tool.Kind == treePublish {
			if access.Identity == nil || access.Identity.Tools[name] == "" {
				return errors.New("publication requires independent action approval")
			}

			if tool.Verify != "" {
				verify, ok := policy.Tools[tool.Verify]
				if !ok || verify.Kind != "" || verify.Project != "" || access.Identity.Tools[tool.Verify] != "" {
					return errors.New("verification requires an independently callable, unmounted WASI filter")
				}
			}
		}
	default:
		return errors.New("unknown managed tool kind")
	}

	return nil
}

func validateWASIMemory(size int64) error {
	if size < wasmPageBytes || size > 1<<32 || size%wasmPageBytes != 0 {
		return errors.New("managed_tools.memory_bytes must be a multiple of 65536 from 65536 to 4294967296")
	}

	return nil
}

func (policy ManagedToolPolicy) validate(access *ListenerAccess) error {
	if access == nil || len(policy.Tools) == 0 {
		return errors.New("managed_tools requires listener_access and at least one tool")
	}

	if policy.MaxConcurrent < 1 || policy.Timeout <= 0 {
		return errors.New("managed_tools requires positive max_concurrent and timeout")
	}

	if err := validateWASIMemory(int64(policy.MemoryBytes)); err != nil {
		return err
	}

	for _, size := range []units.ByteSize{policy.ModuleBytes, policy.InputBytes, policy.OutputBytes} {
		if size <= 0 || size >= math.MaxInt {
			return errors.New("managed_tools requires positive, representable module_bytes, input_bytes and output_bytes")
		}
	}

	if policy.MaxProgramSteps < 0 || policy.MaxProgramSteps > maxProgramSteps ||
		policy.Processes != nil && (policy.Processes.MaxHandles < 1 || policy.Processes.TTL <= 0) {
		return errors.New("invalid managed program or process limits")
	}

	if trees := policy.Worktrees; trees != nil {
		if trees.MaxBytes <= 0 || trees.MaxBytes >= math.MaxInt || trees.MaxTrees < 1 || len(trees.Projects) == 0 {
			return errors.New("worktrees require positive tree and byte limits and projects")
		}

		for name, project := range trees.Projects {
			if !routeName.MatchString(name) || ValidateLocalPath(project.Root) != nil || len(project.Files) == 0 {
				return errors.New("worktrees require named local roots and files")
			}

			for alias, path := range project.Files {
				if !routeName.MatchString(alias) || !checkedfile.Valid(path) {
					return errors.New("invalid worktree file alias or relative path")
				}
			}
		}
	}

	for name, tool := range policy.Tools {
		if !routeName.MatchString(name) || len(tool.Users) == 0 || strings.TrimSpace(tool.Description) == "" {
			return errors.New("managed_tools.tools requires valid names, users and descriptions")
		}

		if err := policy.validateRegistration(name, tool, access); err != nil {
			return fmt.Errorf("managed_tools.tools.%s: %w",
				name,
				err)
		}

		for index, username := range tool.Users {
			if slices.Contains(tool.Users[:index], username) || !slices.Contains(access.Users[username], scopeToolsRead) {
				return fmt.Errorf("managed_tools.tools.%s requires distinct listener users with tools:read", name)
			}
		}
	}

	return nil
}
