// Package rbac resolves user assignments through group membership and roles.
package rbac

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	All       = "*"
	Superuser = "role:superuser"
)

type Policy struct {
	Permissions []string
	Builtins    map[string][]string
	Roles       map[string][]string
	Groups      map[string][]string
}

func (policy Policy) Known(permission string) bool {
	return slices.Contains(policy.Permissions, permission)
}

// Choices are the assignable tokens, not the expanded permission set.
func (policy Policy) Choices() []string {
	choices := []string{All}
	for name := range policy.Builtins {
		choices = append(choices, "role:"+name)
	}

	for name := range policy.Roles {
		choices = append(choices, "role:"+name)
	}

	slices.Sort(choices[1:])
	for _, name := range slices.Sorted(maps.Keys(policy.Groups)) {
		choices = append(choices, "group:"+name)
	}

	return append(choices, policy.Permissions...)
}

func (policy Policy) Validate() error {
	for name, grants := range policy.Roles {
		if !apikey.ValidName(name) || name == "superuser" || policy.Builtins[name] != nil || len(grants) == 0 {
			return fmt.Errorf("roles.%s: expected a distinct, nonempty custom role", name)
		}

		if _, _, err := policy.expand(grants, role); err != nil {
			return fmt.Errorf("roles.%s: %w", name, err)
		}
	}

	for name, grants := range policy.Groups {
		if !apikey.ValidName(name) || len(grants) == 0 {
			return fmt.Errorf("groups.%s: expected a valid name and nonempty grants", name)
		}

		if _, _, err := policy.expand(grants, group); err != nil {
			return fmt.Errorf("groups.%s: %w", name, err)
		}
	}

	return nil
}

// The fixed user -> group -> role -> permission hierarchy cannot form cycles.
type level int

const (
	role level = iota
	group
	user
)

func (policy Policy) Resolve(grants []string) (permissions []string, live bool, err error) {
	return policy.expand(grants, user)
}

func (policy Policy) expand(grants []string, at level) ([]string, bool, error) {
	var result []string
	var live bool
	seen := make(map[string]bool, len(grants))
	included := make(map[string]bool)
	for _, grant := range grants {
		if grant == Superuser {
			grant = All
		}

		if seen[grant] {
			return nil, false, fmt.Errorf("duplicate grant %q", grant)
		}

		seen[grant] = true
		var entries []string
		switch {
		case grant == All && at >= group:
			live = true
		case strings.HasPrefix(grant, "role:") && at >= group:
			name := strings.TrimPrefix(grant, "role:")
			entries = policy.Builtins[name]
			if entries == nil {
				entries = policy.Roles[name]
			}

			if len(entries) == 0 {
				return nil, false, fmt.Errorf("unknown role %q", name)
			}

		case strings.HasPrefix(grant, "group:") && at == user:
			name := strings.TrimPrefix(grant, "group:")
			if len(policy.Groups[name]) == 0 {
				return nil, false, fmt.Errorf("unknown group %q", name)
			}

			resolved, all, err := policy.expand(policy.Groups[name], group)
			if err != nil {
				return nil, false, err
			}

			entries, live = resolved, live || all
		default:
			entries = []string{grant}
		}

		for _, permission := range entries {
			if !policy.Known(permission) {
				return nil, false, fmt.Errorf("unknown permission %q", permission)
			}

			if !included[permission] {
				result = append(result, permission)
				included[permission] = true
			}
		}
	}

	if live {
		return slices.Clone(policy.Permissions), true, nil
	}

	return result, false, nil
}
