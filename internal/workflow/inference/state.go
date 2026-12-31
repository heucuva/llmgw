package inference

type State struct {
	Rounds            int
	SoftRounds        int
	DelegationRetries int
	UntilDone         bool
	RequireAction     bool
	Adaptive          bool
	Recovering        bool
	Delegated         bool
	Reviewed          bool
	Blocked           bool
	Prepared          bool
	Workers           bool
	Queued            bool
	Pending           bool
	MoreCalls         bool
}
