package accounting

type Report struct {
	Currency  string             `json:"currency"`
	Day       Summary            `json:"day"`
	Month     Summary            `json:"month"`
	Alerts    []int              `json:"alerts,omitempty"`
	Users     map[string]Summary `json:"users,omitempty"`
	Providers map[string]Summary `json:"providers,omitempty"`
	Receipts  []Receipt          `json:"receipts,omitempty"`
}
