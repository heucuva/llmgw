package cmd

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/rbac"
)

type grantPicker struct {
	name     string
	choices  []string
	selected []string
	index    int
}

func (s *doctorScreen) startGrants() {
	if s.cfg.APIKeys == nil {
		s.status = "Configure listener keys before assigning permissions."
		return
	}

	s.mapping, s.scroll = true, 0
	s.status = "Only named users receive access. Unassigned keys are denied."
	if s.cfg.ListenerAccess != nil {
		s.status = "Edit a user or add a new one. Other assignments are preserved."
	}
}

func (s *doctorScreen) selectListener(name string) {
	if !apikey.ValidName(name) {
		s.status = "Invalid mapping: enter a case-sensitive username, not a key."
		return
	}

	access := s.cfg.ListenerAccess
	s.picker = &grantPicker{name: name, choices: access.GrantChoices()}
	if access != nil {
		s.picker.selected = slices.Clone(access.Users[name])
	}

	s.status = "Superuser includes future listener permissions. Admin access stays separate."
}

func (picker *grantPicker) assignment() string {
	value := strings.Join(picker.selected, ",")
	if value == "" {
		value = "-"
	}

	return picker.name + "=" + value
}

func (picker *grantPicker) visible(filter string) []string {
	if filter == "" {
		return picker.choices
	}

	filter = strings.ToLower(filter)
	var matches []string
	for _, choice := range picker.choices {
		if strings.Contains(strings.ToLower(grantLabel(choice)), filter) {
			matches = append(matches, choice)
		}
	}

	return matches
}

func grantLabel(choice string) string {
	if choice == rbac.All {
		return "Superuser (*) - all current and future permissions"
	}

	return choice
}

func (picker *grantPicker) selectedIndex(choice string) int {
	if choice == rbac.All && slices.Contains(picker.selected, rbac.Superuser) {
		return slices.Index(picker.selected, rbac.Superuser)
	}

	return slices.Index(picker.selected, choice)
}

func (s *doctorScreen) grantKey(event tea.KeyPressMsg) bool {
	picker := s.picker
	if picker == nil {
		if event.String() != "tab" {
			return false
		}

		if access := s.cfg.ListenerAccess; access != nil && len(access.Users) != 0 {
			names := slices.Sorted(maps.Keys(access.Users))
			next := (slices.Index(names, string(s.input)) + 1) % len(names)
			s.clearInput()
			s.insert(names[next])
		}

		return true
	}

	options := picker.visible(string(s.input))
	switch event.String() {
	case "up", "down", "pgup", "pgdown":
		step := 1
		if event.String() == "pgup" || event.String() == "pgdown" {
			step = max(1, s.height-10)
		}

		if event.String() == "up" || event.String() == "pgup" {
			step = -step
		}

		picker.index = max(0, min(len(options)-1, picker.index+step))
	case "space", " ":
		if picker.index < len(options) {
			choice := options[picker.index]
			if i := picker.selectedIndex(choice); i >= 0 {
				picker.selected = slices.Delete(picker.selected, i, i+1)
			} else {
				picker.selected = append(picker.selected, choice)
			}
		}

	default:
		picker.index = 0
		return false
	}

	return true
}

func (s *doctorScreen) renderGrants(add func(string)) {
	picker := s.picker
	if picker == nil {
		add(terminalTitle.Render("Listener access"))
		add("Enter a username to choose roles, groups or permissions.")
		add("Quick entry: alice=*; monitor=role:monitor")
		if access := s.cfg.ListenerAccess; access != nil {
			for _, name := range slices.Sorted(maps.Keys(access.Users)) {
				add("  " + name + "  " + strings.Join(access.Users[name], ", "))
			}
		}

		return
	}

	add(terminalTitle.Render(fmt.Sprintf("%s  |  %d selected", picker.name, len(picker.selected))))
	options := picker.visible(string(s.input))
	if len(options) == 0 {
		add("No matching grants. Ctrl+U clears the filter.")
	}

	for index, choice := range options {
		mark := "[ ] "
		if picker.selectedIndex(choice) >= 0 {
			mark = "[x] "
		}

		label := mark + grantLabel(choice)
		if index == picker.index {
			add(terminalAccent.Render("> " + label))
		} else {
			add("  " + label)
		}
	}
}
