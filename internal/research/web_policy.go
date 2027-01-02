package research

type WebPolicy struct {
	Users        map[string]Grant          `json:"users"`
	Providers    map[string]SearchProvider `json:"providers,omitempty"`
	MaxResults   int                       `json:"max_results"`
	MaxRedirects int                       `json:"max_redirects"`
	Reports      *ReportPolicy             `json:"reports,omitempty"`
}
