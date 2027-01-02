package compaction

type Defaults struct {
	Omission, OverflowMessage, CheckpointLabel string
	SummaryPrompt, SummaryLabel, SummaryMarker string
	SpecialistPool, EditProtocol               string
}
