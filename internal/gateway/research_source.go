package gateway

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

type ResearchSource struct {
	URL   string   `json:"url"`
	Users []string `json:"users"`
}

const maxDNSNameLength = 253

var researchHost = regexp.MustCompile(`(?i)^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (source ResearchSource) validURL() bool {
	page, err := url.Parse(source.URL)
	if err != nil || page.Scheme != "https" || page.User != nil || page.Opaque != "" || strings.ContainsAny(source.URL, "?#\\") || strings.IndexFunc(page.Path, unicode.IsControl) >= 0 {
		return false
	}

	host := page.Hostname()
	if len(host) > maxDNSNameLength || !researchHost.MatchString(host) || page.Host != host && page.Host != host+":443" {
		return false
	}

	host = strings.ToLower(host)
	return !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local") && !strings.HasSuffix(host, ".internal")
}
