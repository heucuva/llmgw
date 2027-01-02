package gateway

type ReasoningWeights struct {
	Repetition float64 `json:"repetition"`
	LowNovelty float64 `json:"low_novelty"`
	Cycling    float64 `json:"cycling"`
	Revision   float64 `json:"revision"`
	Budget     float64 `json:"budget"`
}
