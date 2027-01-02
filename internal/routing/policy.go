package routing

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

const (
	labelPlaceholder    = "{labels}"
	categoryPlaceholder = "{categories}"
)

var Name = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

type Policy struct {
	MediaPlaceholder string             `json:"media_placeholder,omitempty"`
	ToolPlaceholder  string             `json:"tool_placeholder,omitempty"`
	Prompt           string             `json:"prompt,omitempty"`
	Labels           map[Workload]Label `json:"labels,omitempty"`
	CategoryPrompt   string             `json:"category_prompt,omitempty"`
	Categories       map[string]Label   `json:"categories,omitzero"`
	RetryPool        string             `json:"retry_pool,omitempty"`
}

func (policy Policy) WithDefaults(defaults Defaults) Policy {
	if policy.Prompt == "" && len(policy.Labels) == 0 {
		policy.Prompt = defaults.Prompt
		policy.Labels = maps.Clone(defaults.Labels)
		for _, example := range defaults.Examples {
			label := policy.Labels[example.Work]
			label.Examples = append(label.Examples, example.Task)
			policy.Labels[example.Work] = label
		}
	}

	policy.MediaPlaceholder = cmp.Or(policy.MediaPlaceholder, defaults.MediaPlaceholder)
	policy.ToolPlaceholder = cmp.Or(policy.ToolPlaceholder, defaults.ToolPlaceholder)
	policy.CategoryPrompt = cmp.Or(policy.CategoryPrompt, defaults.CategoryPrompt)
	if policy.Categories == nil {
		policy.Categories = maps.Clone(defaults.Categories)
	}

	return policy
}

func (policy Policy) Compile(defaults Defaults) (Rules, error) {
	policy = policy.WithDefaults(defaults)
	if strings.TrimSpace(policy.MediaPlaceholder) == "" || strings.TrimSpace(policy.ToolPlaceholder) == "" {
		return Rules{}, errors.New("classification.media_placeholder and tool_placeholder must be nonblank")
	}

	useDescriptions := strings.Contains(policy.Prompt, labelPlaceholder)
	labels := []Workload{Simple, Standard, Complex}
	for _, name := range slices.Sorted(maps.Keys(policy.Labels)) {
		label := policy.Labels[name]
		if !Name.MatchString(string(name)) || name == Classification || name == "exceptional" {
			return Rules{}, fmt.Errorf("invalid or reserved classification %q", name)
		}

		if label.Disabled {
			labels = slices.DeleteFunc(labels, func(work Workload) bool { return work == name })
			continue
		}

		if !slices.Contains(labels, name) {
			if strings.TrimSpace(label.Description) == "" && (policy.Prompt == "" || useDescriptions) {
				return Rules{}, fmt.Errorf("classification %q requires a description or custom prompt", name)
			}

			labels = append(labels, name)
		}
	}

	if len(labels) == 0 {
		return Rules{}, errors.New("at least one classification must be enabled")
	}

	prompt := policy.Prompt
	if useDescriptions {
		var descriptions []string
		for _, name := range labels {
			description := strings.TrimSpace(policy.Labels[name].Description)
			if description == "" {
				description = defaults.Labels[name].Description
			}

			descriptions = append(descriptions, string(name)+": "+strings.TrimSuffix(description, ".")+".")
		}

		prompt = strings.ReplaceAll(prompt, labelPlaceholder, strings.Join(descriptions, " "))
	} else if prompt == "" {
		prompt = strings.ReplaceAll(defaults.Prompt, labelPlaceholder+" ", "")
		for _, name := range labels {
			description := cmp.Or(policy.Labels[name].Description, defaults.FallbackDescriptions[name], defaults.Labels[name].Description)
			prompt += "\n" + string(name) + ": " + description
		}
	} else if strings.TrimSpace(prompt) == "" {
		return Rules{}, errors.New("classification prompt must not be blank")
	}

	rules := Rules{
		Prompt: Prompt{
			Schema:   DecisionFormat("classification", "workload", labels),
			Messages: []map[string]string{{"role": "system", "content": prompt}},
		},
		MediaPlaceholder: policy.MediaPlaceholder,
		ToolPlaceholder:  policy.ToolPlaceholder,
		Labels:           labels,
	}
	used := make(map[Workload]int)
	for _, example := range defaults.Examples {
		label := policy.Labels[example.Work]
		if label.Disabled {
			continue
		}

		if label.Examples == nil && policy.Prompt == "" {
			rules.AddExample(example.Task, string(example.Work))
		} else if index := used[example.Work]; useDescriptions && index < len(label.Examples) {
			rules.AddExample(label.Examples[index], string(example.Work))
			used[example.Work]++
		}
	}

	for _, name := range labels {
		for index, example := range policy.Labels[name].Examples {
			if strings.TrimSpace(example) == "" {
				return Rules{}, fmt.Errorf("empty example for classification %q", name)
			}

			if index >= used[name] {
				rules.AddExample(example, string(name))
			}
		}
	}

	category, err := policy.categoryRules()
	if err != nil {
		return Rules{}, err
	}

	rules.Category = category
	return rules, nil
}

func (policy Policy) categoryRules() (*Prompt, error) {
	if policy.CategoryPrompt != "" && strings.TrimSpace(policy.CategoryPrompt) == "" {
		return nil, errors.New("classification.category_prompt must not be blank")
	}

	if len(policy.Categories) == 0 {
		return nil, nil
	}

	var names, descriptions []string
	for _, name := range slices.Sorted(maps.Keys(policy.Categories)) {
		label := policy.Categories[name]
		if !Name.MatchString(name) {
			return nil, fmt.Errorf("invalid classification category %q", name)
		}

		if label.Disabled {
			continue
		}

		description := strings.TrimSpace(label.Description)
		if description == "" && strings.Contains(policy.CategoryPrompt, categoryPlaceholder) {
			return nil, fmt.Errorf("category %q requires a description or custom prompt", name)
		}

		names = append(names, name)
		descriptions = append(descriptions, name+": "+strings.TrimSuffix(description, ".")+".")
	}

	if len(names) == 0 {
		return nil, errors.New("classification.categories requires at least one enabled category")
	}

	prompt := strings.ReplaceAll(policy.CategoryPrompt, categoryPlaceholder, strings.Join(descriptions, " "))
	rules := &Prompt{
		Schema:   DecisionFormat("category", "category", names),
		Messages: []map[string]string{{"role": "system", "content": prompt}},
	}
	for _, name := range names {
		for _, example := range policy.Categories[name].Examples {
			if strings.TrimSpace(example) == "" {
				return nil, fmt.Errorf("empty example for category %q", name)
			}

			rules.AddExample(example, name)
		}
	}

	return rules, nil
}
