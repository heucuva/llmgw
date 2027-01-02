package gateway

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ModelPrompts covers gateway-generated text not already owned by a feature policy.
type ModelPrompts struct {
	ToolCallCorrection string            `json:"tool_call_correction,omitempty"`
	RequiredAction     string            `json:"required_action,omitempty"`
	DiscoveryFeedback  string            `json:"discovery_feedback,omitempty"`
	ReadMatches        string            `json:"read_matches,omitempty"`
	ResearchSystem     string            `json:"research_system,omitempty"`
	ResearchPlanning   string            `json:"research_planning,omitempty"`
	ResearchSynthesis  string            `json:"research_synthesis,omitempty"`
	ResearchReview     string            `json:"research_review,omitempty"`
	Decision           string            `json:"decision,omitempty"`
	SkillDraft         string            `json:"skill_draft,omitempty"`
	HostedFlow         string            `json:"hosted_flow,omitempty"`
	WorkContext        string            `json:"work_context,omitempty"`
	TextAttachment     string            `json:"text_attachment,omitempty"`
	MemoryContext      string            `json:"memory_context,omitempty"`
	NoteContext        string            `json:"note_context,omitempty"`
	SkillContext       string            `json:"skill_context,omitempty"`
	WorkspaceContext   string            `json:"workspace_context,omitempty"`
	DoctorContext      string            `json:"doctor_context,omitempty"`
	UserRequestLabel   string            `json:"user_request_label,omitempty"`
	DoctorNotes        map[string]string `json:"doctor_notes,omitempty"`
	WorkflowExamples   []WorkflowExample `json:"workflow_examples,omitzero"`
	ProbePrompt        string            `json:"probe_prompt,omitempty"`
	ProbeToolPrompt    string            `json:"probe_tool_prompt,omitempty"`
	ProbeSchemaPrompt  string            `json:"probe_schema_prompt,omitempty"`
	ProbeEmbedding     string            `json:"probe_embedding,omitempty"`
}

func (gateway *router) configurePrompts(config Config) {
	gateway.prompts = config.modelPrompts()
	gateway.readLoop = config.ReadLoop.withDefaults()
	gateway.readLoop.matches = gateway.prompts.ReadMatches
}

func (config Config) modelPrompts() ModelPrompts {
	p, defaults := config.Prompts, defaultMessages.ModelPrompts
	p.ToolCallCorrection = cmp.Or(p.ToolCallCorrection, defaults.ToolCallCorrection)
	p.RequiredAction = cmp.Or(p.RequiredAction, defaults.RequiredAction)
	p.DiscoveryFeedback = cmp.Or(p.DiscoveryFeedback, defaults.DiscoveryFeedback)
	p.ReadMatches = cmp.Or(p.ReadMatches, defaults.ReadMatches)
	p.ResearchSystem = cmp.Or(p.ResearchSystem, defaults.ResearchSystem)
	p.ResearchPlanning = cmp.Or(p.ResearchPlanning, defaults.ResearchPlanning)
	p.ResearchSynthesis = cmp.Or(p.ResearchSynthesis, defaults.ResearchSynthesis)
	p.ResearchReview = cmp.Or(p.ResearchReview, defaults.ResearchReview)
	p.Decision = cmp.Or(p.Decision, defaults.Decision)
	p.SkillDraft = cmp.Or(p.SkillDraft, defaults.SkillDraft)
	p.HostedFlow = cmp.Or(p.HostedFlow, defaults.HostedFlow)
	p.WorkContext = cmp.Or(p.WorkContext, defaults.WorkContext)
	p.TextAttachment = cmp.Or(p.TextAttachment, defaults.TextAttachment)
	p.MemoryContext = cmp.Or(p.MemoryContext, defaults.MemoryContext)
	p.NoteContext = cmp.Or(p.NoteContext, defaults.NoteContext)
	p.SkillContext = cmp.Or(p.SkillContext, defaults.SkillContext)
	p.WorkspaceContext = cmp.Or(p.WorkspaceContext, defaults.WorkspaceContext)
	p.DoctorContext = cmp.Or(p.DoctorContext, defaults.DoctorContext)
	p.UserRequestLabel = cmp.Or(p.UserRequestLabel, defaults.UserRequestLabel)
	p.ProbePrompt = cmp.Or(p.ProbePrompt, defaults.ProbePrompt)
	p.ProbeToolPrompt = cmp.Or(p.ProbeToolPrompt, defaults.ProbeToolPrompt)
	p.ProbeSchemaPrompt = cmp.Or(p.ProbeSchemaPrompt, defaults.ProbeSchemaPrompt)
	p.ProbeEmbedding = cmp.Or(p.ProbeEmbedding, defaults.ProbeEmbedding)

	p.DoctorNotes = maps.Clone(defaults.DoctorNotes)
	maps.Copy(p.DoctorNotes, config.Prompts.DoctorNotes)
	if p.WorkflowExamples == nil {
		// Custom workflow prompts have historically opted out of the built-in examples.
		if config.Router.WorkflowPrompt == "" || config.Router.WorkflowPrompt == defaultMessages.Router.WorkflowPrompt {
			p.WorkflowExamples = defaults.WorkflowExamples
		} else {
			p.WorkflowExamples = []WorkflowExample{}
		}
	}

	p.WorkflowExamples = slices.Clone(p.WorkflowExamples)
	return p
}

func (p ModelPrompts) fragments() map[string]string {
	fields := map[string]string{
		"tool_call_correction": p.ToolCallCorrection, "discovery_feedback": p.DiscoveryFeedback,
		"required_action": p.RequiredAction,
		"read_matches":    p.ReadMatches, "decision": p.Decision, "skill_draft": p.SkillDraft,
		"research_system": p.ResearchSystem, "research_planning": p.ResearchPlanning,
		"research_synthesis": p.ResearchSynthesis, "research_review": p.ResearchReview,
		"hosted_flow": p.HostedFlow, "work_context": p.WorkContext, "text_attachment": p.TextAttachment,
		"memory_context": p.MemoryContext, "note_context": p.NoteContext, "skill_context": p.SkillContext,
		"workspace_context": p.WorkspaceContext, "doctor_context": p.DoctorContext, "user_request_label": p.UserRequestLabel,
		"probe_prompt": p.ProbePrompt, "probe_tool_prompt": p.ProbeToolPrompt,
		"probe_schema_prompt": p.ProbeSchemaPrompt, "probe_embedding": p.ProbeEmbedding,
	}
	for topic, text := range p.DoctorNotes {
		fields["doctor_notes."+topic] = text
	}

	for i, example := range p.WorkflowExamples {
		fields[fmt.Sprintf("workflow_examples[%d].task", i)] = example.Task
		fields[fmt.Sprintf("workflow_examples[%d].workload", i)] = example.Workload
	}

	return fields
}

// OversizedPrompt identifies a single fragment that leaves no room for a request.
// Never return the contents of a private profile in the diagnostic.
func (config Config) OversizedPrompt() string {
	limit := int(config.Runtime.WithDefaults().RequestBytes)
	fields := config.modelPrompts().fragments()
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if len(fields[name]) >= limit {
			return "prompts." + name
		}
	}

	return ""
}

func (p ModelPrompts) validate() error {
	for name := range p.DoctorNotes {
		if _, known := defaultMessages.DoctorNotes[name]; !known {
			return fmt.Errorf("prompts.doctor_notes: unknown topic %q", name)
		}
	}

	for name, value := range p.fragments() {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("prompts.%s must be nonblank", name)
		}
	}

	for _, field := range []struct {
		name, text string
		required   []string
	}{
		{"hosted_flow", p.HostedFlow, []string{"{prompt}", "{data}", "{outputs}"}},
		{"work_context", p.WorkContext, []string{"{data}", "{goal}"}},
		{"read_matches", p.ReadMatches, []string{"{tool}", "{ttl}", "{times}"}},
	} {
		for _, token := range field.required {
			if strings.Count(field.text, token) != 1 {
				return fmt.Errorf("prompts.%s requires exactly one %s", field.name, token)
			}
		}
	}

	return nil
}

func (p ModelPrompts) requestSeparator() string {
	return "\n\n" + p.UserRequestLabel + "\n"
}

func (p ModelPrompts) context(header, data, request string) string {
	return header + "\n" + data + p.requestSeparator() + request
}
