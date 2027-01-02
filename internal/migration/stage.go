package migration

type Stage struct {
	Version int      `json:"version"`
	Format  string   `json:"format"`
	Records []Record `json:"records"`
}
