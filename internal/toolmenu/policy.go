// Package toolmenu selects names from an already authorized inventory.
// It never supplies a schema, grants permission, or executes a client tool.
package toolmenu

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/routing"
	"github.com/heucuva/llmgw/internal/units"
)

//go:embed prompts/classifier.md
var classifierPrompt string

//go:embed prompts/discovery.md
var discoveryPrompt string

type Policy struct {
	Enabled           *bool          `json:"enabled,omitempty"`
	MinTools          int            `json:"min_tools,omitempty"`
	MaxTools          int            `json:"max_tools,omitempty"`
	Recent            *int           `json:"recent,omitempty"`
	RetainBytes       units.ByteSize `json:"retain_bytes,omitempty"`
	Always            []string       `json:"always,omitempty"`
	Exclude           []string       `json:"exclude,omitempty"`
	Recovery          []string       `json:"recovery,omitzero"`
	NativeDiscovery   []string       `json:"native_discovery,omitzero"`
	DiscoveryRounds   *int           `json:"discovery_rounds,omitempty"`
	DiscoveryPrompt   string         `json:"discovery_prompt,omitempty"`
	ClassifierMin     *int           `json:"classifier_min_tools,omitempty"`
	ClassifierTimeout units.Duration `json:"classifier_timeout,omitempty"`
	ClassifierPrompt  string         `json:"classifier_prompt,omitempty"`
	Families          []Family       `json:"families,omitzero"`
	Rules             []Rule         `json:"rules,omitempty"`
}

func (p Policy) WithDefaults() Policy {
	p.Enabled = cmp.Or(p.Enabled, new(true))
	p.MinTools = cmp.Or(p.MinTools, 5)
	p.MaxTools = cmp.Or(p.MaxTools, 6)
	p.Recent = cmp.Or(p.Recent, new(2))
	p.DiscoveryRounds = cmp.Or(p.DiscoveryRounds, new(2))
	p.ClassifierMin = cmp.Or(p.ClassifierMin, new(12))
	p.ClassifierTimeout = cmp.Or(p.ClassifierTimeout, units.Duration(4*time.Second))
	p.ClassifierPrompt = cmp.Or(p.ClassifierPrompt, strings.Trim(classifierPrompt, "\r\n"))
	p.DiscoveryPrompt = cmp.Or(p.DiscoveryPrompt, strings.Trim(discoveryPrompt, "\r\n"))
	if p.Families == nil {
		p.Families = defaults()
	}

	if p.Recovery == nil {
		p.Recovery = []string{"read_file", "readFile", "view", "grep_search", "rg", "semantic_search", "file_search"}
	}

	if p.NativeDiscovery == nil {
		p.NativeDiscovery = []string{"tool_search", "tool_search_tool", "search_tools", "searchTools", "discover_tools"}
	}

	return p
}

func (p Policy) DiscoveryPinned() bool {
	full := func(policy Policy) bool {
		pins := 0
		for _, name := range policy.Always {
			if !slices.Contains(policy.Exclude, name) {
				pins++
			}
		}

		return *policy.Enabled && *policy.DiscoveryRounds > 0 && pins >= policy.MaxTools
	}

	if full(p.WithDefaults()) {
		return true
	}

	for _, rule := range p.Rules {
		if rule.Stage != "chat" && full(p.For(rule.Workflow, rule.Stage, rule.Role, rule.Model)) {
			return true
		}
	}

	return false
}

func (p Policy) Validate() error {
	p = p.WithDefaults()
	if p.MinTools < 1 || p.MaxTools < 1 || p.RetainBytes < 0 || *p.Recent < 0 || *p.ClassifierMin < 0 || *p.DiscoveryRounds < 0 {
		return errors.New("invalid tool selection limits")
	}

	if p.ClassifierTimeout <= 0 || !strings.Contains(p.ClassifierPrompt, "{families}") || strings.TrimSpace(p.DiscoveryPrompt) == "" {
		return errors.New("expected positive classifier_timeout, classifier_prompt with {families}, and nonblank discovery_prompt")
	}

	names := make(map[string]bool)
	for _, family := range p.Families {
		if !routing.Name.MatchString(family.Name) || family.Name == "none" || names[family.Name] || len(family.Tools) == 0 {
			return fmt.Errorf("invalid, empty or duplicate tool family %q", family.Name)
		}

		names[family.Name] = true
		if err := validateLists(family.Tools, family.Roles, family.Keywords); err != nil {
			return fmt.Errorf("family %q: %w", family.Name, err)
		}
	}

	for _, family := range p.Families {
		for _, name := range family.Also {
			if !names[name] || name == family.Name {
				return fmt.Errorf("family %q has invalid supporting family %q", family.Name, name)
			}
		}
	}

	for i, rule := range p.Rules {
		if !slices.Contains([]string{"", "chat", "coordinator", "worker"}, rule.Stage) || rule.MinTools < 0 || rule.MaxTools < 0 ||
			rule.Recent != nil && *rule.Recent < 0 || rule.ClassifierMin != nil && *rule.ClassifierMin < 0 ||
			rule.DiscoveryRounds != nil && *rule.DiscoveryRounds < 0 {
			return fmt.Errorf("rules[%d]: invalid stage or limit", i)
		}

		if err := validateLists(rule.Always, rule.Exclude, rule.Recovery); err != nil {
			return fmt.Errorf("rules[%d]: %w", i, err)
		}
	}

	return validateLists(p.Always, p.Exclude, p.NativeDiscovery, p.Recovery)
}

func validateLists(lists ...[]string) error {
	for _, list := range lists {
		seen := make(map[string]bool)
		for _, value := range list {
			if value == "" || strings.TrimSpace(value) != value || seen[value] || strings.HasPrefix(value, "llmgw_") {
				return fmt.Errorf("blank, duplicate or reserved entry %q", value)
			}

			seen[value] = true
		}
	}

	return nil
}
