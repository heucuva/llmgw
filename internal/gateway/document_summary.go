package gateway

type DocumentSummary struct {
	Kind              string `json:"kind"`
	API               string `json:"api"`
	Rounds            int    `json:"rounds"`
	Messages          int    `json:"messages"`
	ComponentMessages int    `json:"component_messages"`
	Components        int    `json:"components"`
	Completed         int    `json:"completed"`
	Pending           int    `json:"pending"`
	Lookups           int    `json:"lookups"`
}
