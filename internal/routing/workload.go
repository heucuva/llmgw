package routing

type Workload string

const (
	Classification Workload = "classification"
	Simple         Workload = "simple"
	Standard       Workload = "standard"
	Complex        Workload = "complex"
)
