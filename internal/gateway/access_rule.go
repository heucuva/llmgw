package gateway

import (
	"slices"
)

type AccessRule struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

func (rule AccessRule) permits(value string) bool {
	return !slices.Contains(rule.Deny, value) && (len(rule.Allow) == 0 || slices.Contains(rule.Allow, value))
}

func (rule AccessRule) valid(known func(string) bool) bool {
	for _, list := range [][]string{rule.Allow, rule.Deny} {
		for i, value := range list {
			if !known(value) || slices.Contains(list[:i], value) {
				return false
			}
		}
	}

	return true
}
