package research

import (
	"net/url"
	"slices"
	"strings"
)

type Grant struct {
	Hosts     []string `json:"hosts,omitempty"`
	Public    bool     `json:"public,omitempty"`
	Providers []string `json:"providers,omitempty"`
}

func (grant Grant) Allows(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || strings.ContainsAny(raw, "#\\") || u.User != nil || u.Scheme != "https" {
		return false
	}

	u.RawQuery, u.ForceQuery = "", false
	return (Source{URL: u.String()}).ValidURL() && (grant.Public || slices.Contains(grant.Hosts, strings.ToLower(u.Hostname())))
}
