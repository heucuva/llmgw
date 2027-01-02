package accounting

type Summary struct {
	Totals
	Held float64 `json:"held"`
}

func (s *Summary) record(r Receipt) {
	s.Add(r.Totals)
	s.Held += r.Held
}
