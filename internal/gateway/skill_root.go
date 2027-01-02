package gateway

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

type SkillRoot struct {
	Source    string              `json:"source"`
	Directory string              `json:"directory"`
	Users     []string            `json:"users"`
	Agents    []string            `json:"agents,omitempty"`
	Project   string              `json:"project,omitempty"`
	Pins      map[string]SkillPin `json:"pins"`
}

func (root SkillRoot) inspect(name string, limit int64) skillView {
	v := skillView{Name: name, Source: root.Source, skillReference: skillReference{ID: root.Source + ":" + name}}
	pin, ok := root.Pins[name]
	if !ok {
		v.Reason = "unreviewed"
		return v
	}
	if len(pin.Platforms) > 0 && !slices.Contains(pin.Platforms, runtime.GOOS) {
		v.Reason = "unsupported platform"
		return v
	}
	for path, digest := range pin.Dependencies {
		if _, err := readPinnedFile(path, digest, limit); err != nil {
			v.Reason = "missing or changed dependency"
			return v
		}
	}
	base := filepath.Join(root.Directory, name)
	if _, err := runtimePath(base, true); err != nil {
		v.Reason = "missing or linked directory"
		return v
	}
	path := filepath.Join(base, skillFilename)
	data, err := readPinnedFile(path, pin.SHA256, limit)
	if err != nil {
		v.Reason = "missing, oversized or changed SKILL.md"
		return v
	}
	report, err := inspectSkillBytes(path, pin.SHA256, data)
	if err != nil || len(report.Unsupported) > 0 || len(report.Unchecked) > 0 {
		v.Reason = "unsupported metadata, requirements or malformed skill"
		return v
	}
	limit -= int64(len(data))
	resources := make(map[string]string)
	for file, digest := range pin.Resources {
		path := filepath.Join(base, filepath.FromSlash(file))
		if _, err := runtimePath(path, false); err != nil {
			v.Reason = "missing or linked resource"
			return v
		}
		value, err := readPinnedFile(path, digest, limit)
		if err != nil || !utf8.Valid(value) || strings.ContainsRune(string(value), 0) {
			v.Reason = "invalid or changed resource"
			return v
		}
		limit -= int64(len(value))
		resources[file] = string(value)
	}
	v.Revision = workDigest([]any{root.Source, root.Project, root.Directory, root.Users, root.Agents, name, pin})
	v.Text, v.Resources = string(data), resources
	v.description = report.Description
	return v
}
