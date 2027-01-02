package gateway

import (
	"errors"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/extension"
)

type ExtensionRule struct {
	Publisher  string                     `json:"publisher"`
	Feed       string                     `json:"feed"`
	Capability string                     `json:"capability"`
	Users      []string                   `json:"users"`
	Events     []string                   `json:"events,omitempty"`
	Executable string                     `json:"executable,omitempty"`
	SHA256     string                     `json:"sha256,omitempty"`
	Args       []string                   `json:"args,omitempty"`
	Versions   map[string]ExtensionBinary `json:"versions,omitempty"`
	Model      string                     `json:"model,omitempty"`
}

func (rule ExtensionRule) validateBinaries() error {
	fixed := rule.Executable != "" || rule.SHA256 != "" || rule.Args != nil
	if !extension.Native(rule.Capability) {
		if fixed || rule.Versions != nil {
			return errors.New("WASI extension cannot select a native executable")
		}

		return nil
	}

	if rule.Versions == nil {
		if !(ExtensionBinary{rule.Executable, rule.SHA256, rule.Args}).valid() {
			return errors.New("native extension requires a separately installed pinned executable")
		}

		return nil
	}

	if fixed || len(rule.Versions) == 0 {
		return errors.New("choose either a single executable pin or a nonempty versions mapping")
	}

	for key, binary := range rule.Versions {
		revision, err := strconv.ParseUint(key, 10, 64)
		if err != nil || revision == 0 || strconv.FormatUint(revision, 10) != key || !binary.valid() {
			return errors.New("expected a positive extension revision and a pinned local binary")
		}
	}

	return nil
}

// Resolve exclusively from operator settings, never from paths in a package.
func (rule ExtensionRule) binary(m extension.Manifest) (ExtensionBinary, error) {
	binary := ExtensionBinary{rule.Executable, rule.SHA256, rule.Args}
	if rule.Versions != nil {
		binary = rule.Versions[strconv.FormatUint(m.Revision, 10)]
	}

	if binary.Executable == "" || !strings.EqualFold(binary.SHA256, m.Digest) {
		return ExtensionBinary{}, errors.New("extension revision does not match an installed binary pin")
	}

	return binary, nil
}
