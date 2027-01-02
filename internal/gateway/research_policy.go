package gateway

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

type ResearchPolicy struct {
	Web           *WebResearchPolicy        `json:"web,omitempty"`
	MaxConcurrent int                       `json:"max_concurrent"`
	Timeout       units.Duration            `json:"timeout"`
	ResponseBytes units.ByteSize            `json:"response_bytes"`
	TextBytes     units.ByteSize            `json:"text_bytes"`
	Sources       map[string]ResearchSource `json:"sources,omitempty"`
}

func (policy ResearchPolicy) validate(access *ListenerAccess) error {
	if access == nil || len(policy.Sources) == 0 && policy.Web == nil {
		return errors.New("research requires listener_access and at least one source")
	}

	if policy.MaxConcurrent < 1 || policy.Timeout <= 0 {
		return errors.New("research requires positive max_concurrent and timeout")
	}

	if policy.ResponseBytes <= 0 || policy.ResponseBytes >= math.MaxInt || policy.TextBytes <= 0 || policy.TextBytes >= math.MaxInt {
		return errors.New("research requires positive, representable response_bytes and text_bytes")
	}

	for name, source := range policy.Sources {
		if !routeName.MatchString(name) || len(source.Users) == 0 || !source.validURL() {
			return errors.New("research.sources requires valid names, users and fixed HTTPS pages without credentials, query or fragment")
		}

		for index, username := range source.Users {
			if slices.Contains(source.Users[:index], username) || !slices.Contains(access.Users[username], scopeResearchRead) {
				return fmt.Errorf("research.sources.%s requires distinct listener users with research:read", name)
			}
		}
	}

	return nil
}

type WebResearchPolicy struct {
	Users        map[string]ResearchGrant  `json:"users"`
	Providers    map[string]SearchProvider `json:"providers,omitempty"`
	MaxResults   int                       `json:"max_results"`
	MaxRedirects int                       `json:"max_redirects"`
	Reports      *ReportPolicy             `json:"reports,omitempty"`
}

type ResearchGrant struct {
	Hosts     []string `json:"hosts,omitempty"`
	Public    bool     `json:"public,omitempty"`
	Providers []string `json:"providers,omitempty"`
}

type SearchProvider struct {
	Kind       string   `json:"kind"`
	Endpoint   string   `json:"endpoint"`
	KeyEnv     string   `json:"key_env,omitempty"`
	Model      string   `json:"model,omitempty"`
	USDPerCall *float64 `json:"usd_per_call,omitempty"`
}

type ReportPolicy struct {
	MaxJobs     int            `json:"max_jobs"`
	MaxSources  int            `json:"max_sources"`
	MaxFollow   int            `json:"max_follow"`
	MaxBytes    units.ByteSize `json:"max_bytes"`
	Timeout     units.Duration `json:"timeout"`
	Retention   units.Duration `json:"retention"`
	ModelTokens int            `json:"model_tokens,omitempty"`
}

func (p SearchProvider) native() bool {
	return p.Kind == "openai" || p.Kind == "anthropic"
}

func (c Config) validateWebResearch() error {
	p := c.Research.Web
	if p == nil {
		return nil
	}

	if len(p.Users) == 0 || p.MaxResults < 1 || p.MaxResults > 20 || p.MaxRedirects < 0 || p.MaxRedirects > 8 ||
		c.Research.TextBytes > c.Research.ResponseBytes || c.Research.ResponseBytes > maxRequestSize || c.Research.Timeout > units.Duration(time.Minute*5) {
		return errors.New("research.web requires users, 1-20 results, 0-8 redirects, text <= response <= 16 MiB and timeout <= 5m")
	}

	if r := p.Reports; r != nil && (c.Sessions == nil || r.MaxJobs < 1 || r.MaxSources < 1 || r.MaxSources > 64 ||
		r.MaxFollow < 0 || r.MaxFollow > r.MaxSources || r.MaxBytes < c.Research.TextBytes || r.MaxBytes > c.Sessions.QuotaBytes || r.MaxBytes > maxRequestSize ||
		r.Timeout <= 0 || r.Timeout > units.Duration(24*time.Hour) || r.Retention <= 0 || r.ModelTokens < 0 || r.ModelTokens > 65536) {
		return errors.New("research.web.reports requires sessions and bounded job, source, byte, retention, timeout and model limits")
	}

	_, port, _ := net.SplitHostPort(c.Listen)
	for name, provider := range p.Providers {
		u := oauthURL(provider.Endpoint, port)
		if !routeName.MatchString(name) || u == nil || !slices.Contains([]string{"searxng", "brave", "tavily", "exa", "parallel", "firecrawl", "openai", "anthropic"}, provider.Kind) ||
			(provider.Kind != "searxng" || provider.KeyEnv != "") && !providerKeyName.MatchString(provider.KeyEnv) ||
			provider.native() != (provider.Model != "") || strings.TrimSpace(provider.Model) != provider.Model ||
			!net.ParseIP(u.Hostname()).IsLoopback() && (!c.AllowRemote || !(ResearchSource{URL: provider.Endpoint}).validURL()) {
			return fmt.Errorf("research provider %q requires a supported kind, fixed HTTPS or numeric loopback endpoint, credentials and a model only for native search", name)
		}

		if price := provider.USDPerCall; price != nil && (*price < 0 || math.IsNaN(*price) || math.IsInf(*price, 0)) {
			return errors.New("invalid research provider cost")
		}
	}

	for user, grant := range p.Users {
		scopes := c.ListenerAccess.Users[user]
		if !slices.Contains(scopes, scopeResearchWeb) || grant.Public && len(grant.Hosts) != 0 {
			return errors.New("research.web users need research:web and either exact hosts or public access")
		}

		for _, host := range grant.Hosts {
			if host != strings.ToLower(host) || !researchHost.MatchString(host) || !(ResearchSource{URL: "https://" + host}).validURL() {
				return errors.New("research hosts must be lower-case public DNS names")
			}
		}

		for _, name := range grant.Providers {
			if p.Providers[name].Endpoint == "" {
				return errors.New("unknown search provider")
			}
		}
	}

	return nil
}

func (grant ResearchGrant) allows(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || strings.ContainsAny(raw, "#\\") || u.User != nil || u.Scheme != "https" {
		return false
	}

	u.RawQuery, u.ForceQuery = "", false
	return (ResearchSource{URL: u.String()}).validURL() && (grant.Public || slices.Contains(grant.Hosts, strings.ToLower(u.Hostname())))
}
