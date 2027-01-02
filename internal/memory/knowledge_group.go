package memory

type KnowledgeGroup struct {
	Readers []string `json:"readers"`
	Editors []string `json:"editors"`
}
