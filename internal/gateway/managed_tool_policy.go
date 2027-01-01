package gateway

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/units"
)

const wasmPageBytes = 1 << 16

type ManagedToolPolicy struct {
	MCPResources  bool                   `json:"mcp_resources,omitempty"`
	MaxConcurrent int                    `json:"max_concurrent"`
	ModuleBytes   units.ByteSize         `json:"module_bytes"`
	MemoryBytes   units.ByteSize         `json:"memory_bytes"`
	InputBytes    units.ByteSize         `json:"input_bytes"`
	OutputBytes   units.ByteSize         `json:"output_bytes"`
	Timeout       units.Duration         `json:"timeout"`
	Tools         map[string]ManagedTool `json:"tools"`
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

	for name, tool := range policy.Tools {
		if !routeName.MatchString(name) || len(tool.Users) == 0 || strings.TrimSpace(tool.Description) == "" {
			return errors.New("managed_tools.tools requires valid names, users and descriptions")
		}

		if err := validatePinnedFile(tool.Module, tool.SHA256); err != nil {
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
