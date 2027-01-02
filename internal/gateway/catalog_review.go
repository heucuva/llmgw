package gateway

type CatalogReview struct {
	Previous  *ProviderCatalog `json:"previous,omitempty"`
	Candidate ProviderCatalog  `json:"candidate"`
	Revision  string           `json:"revision"`
	Applied   bool             `json:"applied"`
}
