package accounting

type CostReport struct {
	CostTotals
	Accounts      map[string]CostTotals `json:"accounts,omitempty"`
	Currency      string                `json:"currency"`
	MonthlyBudget float64               `json:"monthly_budget"`
	Since         int64                 `json:"since"`
	Models        []ModelCost           `json:"models"`
}
