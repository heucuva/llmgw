package gateway

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/heucuva/llmgw/internal/units"
)

const (
	extensionVersion = "llmgw.extension.v1"
	textFilter       = "wasi-text-filter"
)

type ExtensionInspection struct {
	Manifest      string
	Module        string
	SHA256        string
	ManifestBytes int64
	ModuleBytes   int64
	MemoryBytes   int64
}

func (inspection ExtensionInspection) Inspect(ctx context.Context) (*ExtensionPreview, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := validateWASIMemory(inspection.MemoryBytes); err != nil {
		return nil, err
	}

	data, err := readPinnedFile(inspection.Manifest, inspection.SHA256, inspection.ManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("extension manifest: %w", err)
	}

	var manifest extensionManifest
	if err := json.Unmarshal(data, &manifest, json.RejectUnknownMembers(true)); err != nil {
		return nil, errors.New("expected a single strict JSON extension manifest")
	}

	if manifest.APIVersion != extensionVersion || manifest.Capability != textFilter {
		return nil, errors.New("unsupported extension API version or capability")
	}

	if !routeName.MatchString(manifest.Name) || manifest.Revision == 0 || strings.TrimSpace(manifest.Description) == "" ||
		strings.IndexFunc(manifest.Description, func(char rune) bool { return !unicode.IsPrint(char) }) >= 0 {
		return nil, errors.New("expected a valid tool name, positive revision and printable description")
	}

	tool := ManagedTool{
		Module: inspection.Module, SHA256: strings.ToLower(manifest.ModuleSHA256),
		Description: manifest.Description, Users: []string{},
	}
	policy := ManagedToolPolicy{
		ModuleBytes: units.ByteSize(inspection.ModuleBytes), MemoryBytes: units.ByteSize(inspection.MemoryBytes),
		Tools: map[string]ManagedTool{manifest.Name: tool},
	}
	tools, err := newManagedRuntime(ctx, policy)
	if err != nil {
		return nil, err
	}

	if err := tools.close(); err != nil {
		return nil, err
	}

	return &ExtensionPreview{Manifest: manifest, ManifestSHA256: strings.ToLower(inspection.SHA256), Tools: policy.Tools}, nil
}
