package toolmenu

import (
	"slices"
	"strings"
	"unicode"
)

// Selection contains only client tool names. Discovery is a private
// operation handled by the gateway, never a permission to execute a tool.
type Selection struct {
	Names     []string
	Discovery bool
	Reason    string
}

func words(text string) string {
	tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	return " " + strings.Join(tokens, " ") + " "
}

// An unfamiliar MCP tool may not have an operator-defined family. Match
// whole terms in its name, without treating a tool description as instructions.
func search(names []string, available map[string]bool, input string) string {
	var best string
	var score int
	for _, name := range names {
		if !available[name] {
			continue
		}

		matches := 0
		for _, term := range strings.Fields(words(name)) {
			if len(term) > 3 && strings.Contains(input, " "+term+" ") {
				matches++
			}
		}

		if matches > score {
			best, score = name, matches
		}
	}

	return best
}

// Select keeps the original inventory order for a stable schema prefix.
// classify receives only operator-defined family labels, never tool metadata.
func (p Policy) Select(names []string, text, role string, recent []string, chat bool, round int, classify func([]string) string) Selection {
	p = p.WithDefaults()
	if !*p.Enabled {
		return Selection{Names: names, Reason: "off"}
	}

	available := make(map[string]bool, len(names))
	for _, name := range names {
		if !slices.Contains(p.Exclude, name) {
			available[name] = true
		}
	}

	if len(available) < p.MinTools && len(available) <= p.MaxTools {
		return Selection{Names: filter(names, available), Reason: "small"}
	}

	selected := make(map[string]bool)
	add := func(name string) {
		if available[name] && len(selected) < p.MaxTools {
			selected[name] = true
		}
	}

	// Recent calls and fallbacks must not fill the menu with synonyms for
	// a capability already provided by a more relevant tool.
	addDistinct := func(name string) bool {
		if !available[name] || selected[name] || len(selected) >= p.MaxTools {
			return false
		}

		for _, family := range p.Families {
			if slices.Contains(family.Tools, name) && slices.ContainsFunc(family.Tools, func(alias string) bool { return selected[alias] }) {
				return false
			}
		}

		selected[name] = true
		return true
	}

	for _, name := range p.Always {
		add(name)
	}

	pinned := len(selected)
	if chat {
		for _, name := range p.NativeDiscovery {
			if available[name] {
				add(name)
				break
			}
		}
	}

	input := words(text)
	explicit := false
	// "run tests" is a capability request, not a preference for the
	// run_tests alias over the operator's first choice.
	for _, name := range strings.FieldsFunc(text, func(r rune) bool {
		return r != '_' && r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		if available[name] {
			add(name)
			explicit = true
		}
	}

	var choices, matched []string
	preferred := make(map[string]string)
	for _, family := range p.Families {
		for _, name := range family.Tools {
			if !available[name] {
				continue
			}

			if preferred[family.Name] == "" || selected[name] {
				preferred[family.Name] = name
			}
		}

		if preferred[family.Name] == "" {
			continue
		}

		choices = append(choices, family.Name)
		if slices.Contains(family.Roles, role) || strings.Contains(input, words(family.Name)) ||
			slices.ContainsFunc(family.Keywords, func(term string) bool { return strings.Contains(input, words(term)) }) {
			matched = append(matched, family.Name)
		}
	}

	reason := "local"
	if !explicit && len(matched) == 0 {
		if name := search(names, available, input); name != "" {
			add(name)
			explicit = true
		}
	}

	hasRecent := *p.Recent > 0 && slices.ContainsFunc(recent, func(name string) bool { return available[name] })
	if !explicit && len(matched) == 0 && !hasRecent && len(choices) > 1 &&
		classify != nil && *p.ClassifierMin > 0 && len(available) >= *p.ClassifierMin {
		if family := classify(choices); slices.Contains(choices, family) {
			matched = append(matched, family)
			reason = "classifier"
		}
	}

	for _, name := range matched {
		add(preferred[name])
	}

	remaining := *p.Recent
	for _, name := range recent {
		if remaining == 0 {
			break
		}

		if addDistinct(name) {
			remaining--
		}
	}

	for _, family := range p.Families {
		if slices.Contains(matched, family.Name) {
			for _, name := range family.Also {
				addDistinct(preferred[name])
			}
		}
	}

	if !explicit && len(matched) == 0 && !hasRecent {
		reason = "recovery"
		for _, name := range p.Recovery {
			addDistinct(name)
		}
	}

	return Selection{
		Names: filter(names, selected), Reason: reason,
		Discovery: !chat && pinned < p.MaxTools && round < *p.DiscoveryRounds && len(selected) < len(available),
	}
}

// Retain reconstructs the preceding local menu from the supplied chat, not
// from another request's stored schemas or identity. Current matches win.
func (p Policy) Retain(current Selection, names []string, previous string, sizes []int) Selection {
	if p.RetainBytes <= 0 || previous == "" || len(current.Names) >= p.MaxTools {
		return current
	}

	prior := p.Select(names, previous, "", nil, true, 0, nil)
	keep := make(map[string]bool)
	for _, name := range current.Names {
		keep[name] = true
	}

	budget := int64(p.RetainBytes)
	for i, name := range names {
		if len(keep) >= p.MaxTools || keep[name] || !slices.Contains(prior.Names, name) || int64(sizes[i]+1) > budget {
			continue
		}

		if slices.ContainsFunc(p.Families, func(f Family) bool {
			return slices.Contains(f.Tools, name) && slices.ContainsFunc(f.Tools, func(alias string) bool { return keep[alias] })
		}) {
			continue
		}

		keep[name] = true
		budget -= int64(sizes[i] + 1)
	}

	current.Names = filter(names, keep)
	return current
}

func filter(names []string, chosen map[string]bool) []string {
	result := make([]string, 0, len(chosen))
	for _, name := range names {
		if chosen[name] {
			result = append(result, name)
		}
	}

	return result
}
