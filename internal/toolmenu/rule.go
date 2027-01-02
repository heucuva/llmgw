package toolmenu

// Rule matches an intersection of optional filters. Later rules override
// earlier settings, so a model can specialize just one worker role.
type Rule struct {
	Workflow        string   `json:"workflow,omitempty"`
	Stage           string   `json:"stage,omitempty"`
	Role            string   `json:"role,omitempty"`
	Model           string   `json:"model,omitempty"`
	Enabled         *bool    `json:"enabled,omitempty"`
	MaxTools        int      `json:"max_tools,omitempty"`
	MinTools        int      `json:"min_tools,omitempty"`
	Recent          *int     `json:"recent,omitempty"`
	ClassifierMin   *int     `json:"classifier_min_tools,omitempty"`
	DiscoveryRounds *int     `json:"discovery_rounds,omitempty"`
	Always          []string `json:"always,omitzero"`
	Exclude         []string `json:"exclude,omitzero"`
	Recovery        []string `json:"recovery,omitzero"`
}

func (p Policy) For(workflow, stage, role, model string) Policy {
	p = p.WithDefaults()
	for _, rule := range p.Rules {
		if rule.Workflow != "" && rule.Workflow != workflow || rule.Stage != "" && rule.Stage != stage ||
			rule.Role != "" && rule.Role != role || rule.Model != "" && rule.Model != model {
			continue
		}

		if rule.Enabled != nil {
			p.Enabled = rule.Enabled
		}
		if rule.MaxTools != 0 {
			p.MaxTools = rule.MaxTools
		}
		if rule.MinTools != 0 {
			p.MinTools = rule.MinTools
		}
		if rule.Recent != nil {
			p.Recent = rule.Recent
		}
		if rule.ClassifierMin != nil {
			p.ClassifierMin = rule.ClassifierMin
		}
		if rule.DiscoveryRounds != nil {
			p.DiscoveryRounds = rule.DiscoveryRounds
		}
		if rule.Always != nil {
			p.Always = rule.Always
		}
		if rule.Exclude != nil {
			p.Exclude = rule.Exclude
		}
		if rule.Recovery != nil {
			p.Recovery = rule.Recovery
		}
	}

	return p
}
