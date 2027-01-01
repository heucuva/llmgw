package setup

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

const maxPoolModels = 5

func (s *session) mapping() error {
	choices := []Choice{
		choice("cost", "Lowest cost", "Rank the cheapest fit for each task first, followed by eligible backups."),
		choice("intelligence", "Best intelligence", "Favor the strongest models for each task, even if they cost more."),
		choice("speed", "Fastest responses", "Prioritize speed, even at higher cost or lower intelligence."),
		choice("custom", "Custom mapping", "Describe your preference or assign models to specific pools."),
	}
	fallback := "cost"
	if s.action == "edit" {
		choices = append(choices, choice("keep", "Keep existing assignments", "Leave models in their current workflow pools."))
		fallback = "keep"
	}

	names := slices.Sorted(maps.Keys(s.Config.SuggestedWorkflows()))
	title := fmt.Sprintf("Pool mapping for workflows: %s. Automatic mapping enrolls up to %d models per pool.", strings.Join(names, ", "), maxPoolModels)
	policy, err := s.ask("mapping", title, fallback, choices...)
	if err != nil {
		return err
	}

	_, customAgent := s.Config.Workflows["agent"]
	if policy != "keep" {
		if err := s.mapPools(policy); err != nil {
			return err
		}
	}

	if s.mode == "full" {
		var pools []gateway.PoolConfig
		if err := s.settings("pools", "Optional replacement pool list with member overrides, capacity and schedules", &pools); err != nil {
			return err
		}

		if pools != nil {
			s.Config.Pools = pools
			s.mapped = nil
			if !customAgent {
				delete(s.Config.Workflows, "agent")
			}
		}
	}

	return nil
}

func (s *session) repair() error {
	config := &s.Config
	defaults := gateway.DefaultConfig()
	if config.Listen == "" {
		config.Listen = defaults.Listen
	}

	for index := range config.Models {
		model := &config.Models[index]
		if model.Capacity == 0 {
			model.Capacity = 1
		}

		if len(model.APIs) == 0 {
			model.APIs = []string{gateway.ChatAPI}
		}
	}

	for index := range config.Pools {
		group := &config.Pools[index]
		seen := make(map[string]bool)
		group.Members = slices.DeleteFunc(group.Members, func(member gateway.Member) bool {
			if config.Model(member.Model) == nil || seen[member.Model] {
				return true
			}

			seen[member.Model] = true
			return false
		})
	}

	if config.Pool(config.Classification.RetryPool) == nil {
		config.Classification.RetryPool = string(gateway.Standard)
	}

	classifier := config.Pool("classification")
	if len(classifier.Members) == 0 {
		if config.Model("classifier") == nil {
			config.Models = append(config.Models, *defaults.Model("classifier"))
		}

		classifier.Members = []gateway.Member{{Model: "classifier"}}
	}

	if len(s.candidates()) == 0 && config.Model(gateway.DefaultName) == nil {
		config.Models = append(config.Models, *defaults.Model(gateway.DefaultName))
	}

	s.notes = append(s.notes, "Repair keeps credentials and healthy memberships; missing routes use available models.")
	return s.mapPools("cost")
}

// targets collects fixed and selectable pools, including pools that have not
// been enrolled yet. An empty classification list makes a pool workflow-only.
func (s *session) targets() map[string]poolUse {
	config := &s.Config
	uses := make(map[string]poolUse)
	want := func(name, use, category string) {
		if name == "" || name == "classification" || name == "exceptional" {
			return
		}

		if group := config.Pool(name); group != nil && group.Disabled {
			return
		}

		target := uses[name]
		target.hints += " " + use
		if category != "" && category != "*" && !slices.Contains(target.tasks, category) {
			target.tasks = append(target.tasks, category)
		}

		uses[name] = target
	}
	workload := func(label gateway.Workload, use, category string) {
		if label == "" || config.Classification.Labels[label].Disabled {
			return
		}

		found := false
		for _, group := range config.Pools {
			if group.Name != "exceptional" && slices.Contains(group.Classifications, label) {
				want(group.Name, use+" "+string(label), category)
				found = true
			}
		}

		if !found {
			name := string(label)
			config.Pools = append(config.Pools, gateway.PoolConfig{Name: name, Classifications: []gateway.Workload{label}})
			want(name, use, category)
		}
	}
	for _, label := range []gateway.Workload{gateway.Simple, gateway.Standard, gateway.Complex} {
		workload(label, "", "")
	}

	want(config.Classification.RetryPool, "retry", "")
	for _, rule := range config.Router.Workloads {
		workload(rule.Then, "router", "")
	}

	workload(config.Planner.FollowupWorkload, "synthesis", "")
	for role, label := range config.Planner.RoleRoutes {
		workload(label, role, roleCategory(role))
	}

	for name, flow := range config.SuggestedWorkflows() {
		_, overridden := config.Workflows[name]
		optional := !overridden && s.action == "repair"
		if !overridden && name == "agent" && config.APIKeys == nil {
			continue
		}

		for role, label := range flow.RoleRoutes {
			workload(label, role, roleCategory(role))
		}

		for _, input := range flow.Inputs {
			for _, option := range input.Options {
				if pool := option.PoolName(); !optional || config.Pool(pool) != nil {
					want(pool, option.Label, "")
				}
			}
		}

		for _, step := range flow.Steps {
			use := name + " " + step.Role + " " + step.Name
			category := roleCategory(step.Role)
			if step.Type == inference.Plan || step.Type == inference.Planner {
				category = planningTask
			}

			workload(step.Workload, use, category)
			if !optional || config.Pool(step.Pool) != nil {
				want(step.Pool, use, category)
			}

			for category, pool := range step.CategoryPools {
				if !optional || config.Pool(pool) != nil {
					// Rank built-in Agent tiers as fallbacks, then consider
					// each enabled category (including wildcard matches) separately.
					if !overridden && name == "agent" {
						want(pool, "", "")
					} else {
						want(pool, category, category)
					}
				}
			}

			if (step.Type == inference.Plan || step.Type == inference.Planner) && step.Pool == "" && config.APIKeys != nil && !optional {
				want("planner", "planning", planningTask)
			}
		}
	}

	for name, use := range uses {
		if len(use.tasks) != 0 {
			continue
		}

		// Fixed steps and input choices may only describe their task by name.
		for hint := range strings.FieldsSeq(strings.ToLower(name + " " + use.hints)) {
			if task := roleCategory(hint); skill(task) != "" && !slices.Contains(use.tasks, task) {
				use.tasks = append(use.tasks, task)
			}
		}

		uses[name] = use
	}

	return uses
}

func (s *session) candidates() []gateway.Model {
	reserved := make(map[string]bool)
	for _, group := range s.Config.Pools {
		if group.Name == "classification" || group.Name == "exceptional" {
			for _, member := range group.Members {
				reserved[member.Model] = true
			}
		}
	}

	var models []gateway.Model
	for _, model := range s.Config.Models {
		if slices.Contains(model.APIs, gateway.EmbeddingsAPI) {
			continue
		}

		if !reserved[model.Name] && !model.Disabled && model.NPU == nil && len(model.Specialties) == 0 && (!model.Remote || s.Config.AllowRemote) {
			models = append(models, model)
		}
	}

	return models
}

var parameterCount = regexp.MustCompile(`(?:^|[^0-9.])([0-9]+(?:\.[0-9]+)?)b(?:$|[^a-z])`)

func intelligence(model gateway.Model) int {
	id := strings.ToLower(model.Model)
	if match := parameterCount.FindStringSubmatch(id); match != nil {
		size, _ := strconv.ParseFloat(match[1], 64)
		return int(size)
	}

	switch {
	case strings.Contains(id, "mini"), strings.Contains(id, "nano"), strings.Contains(id, "small"), strings.Contains(id, "tiny"):
		return 3
	case len(model.ReasoningEfforts) > 0, model.FixedReasoningEffort != "", strings.Contains(id, "large"), strings.Contains(id, "pro"), strings.Contains(id, "reason"):
		return 32
	default:
		return 8
	}
}

const (
	basic = iota + 1
	general
	advanced
	expert
)

func estimate(model gateway.Model) int {
	const (
		generalSize  = 8
		advancedSize = 64
		expertSize   = 120
	)
	size := intelligence(model)
	effort := cmp.Or(model.FixedReasoningEffort, model.ReasoningEffort)
	switch {
	case size >= expertSize:
		return expert
	case size >= advancedSize || effort == "xhigh" || effort == "max":
		return advanced
	case size >= generalSize || effort == "high":
		return general
	default:
		return basic
	}
}

func targetCapability(name, use string) int {
	if name == "planner" {
		return expert
	}

	words := strings.FieldsFunc(use, func(r rune) bool { return r < 'a' || r > 'z' })
	switch {
	case slices.Contains(words, "max"), slices.Contains(words, "maximum"):
		return expert
	case slices.Contains(words, "complex"), slices.Contains(words, "high"), slices.Contains(words, "debugging"),
		slices.Contains(words, "architecture"), slices.Contains(words, "analysis"), slices.Contains(words, "research"):
		return advanced
	case slices.Contains(words, "simple"), slices.Contains(words, "low"), slices.Contains(words, "extraction"):
		return basic
	default:
		return general
	}
}

func price(model gateway.Model, rates gateway.TokenRates) float64 {
	if rates.Input != nil && rates.Output != nil {
		return *rates.Input + *rates.Output
	}

	if rates.Input == nil && rates.Output == nil {
		if !model.Remote {
			return 0
		}

		base, err := url.Parse(model.BaseURL)
		id := strings.ToLower(model.Model)
		if err == nil && net.ParseIP(base.Hostname()).IsPrivate() && !strings.HasSuffix(id, ":cloud") && !strings.HasSuffix(id, "-cloud") {
			return 0
		}
	}

	return math.Inf(1)
}

func rankedMembers(models []gateway.Model, planner bool) []gateway.Model {
	if len(models) <= maxPoolModels {
		return models
	}

	selected := models[:maxPoolModels]
	if planner {
		return selected
	}

	// Reserve the last slot if the cutoff would drop a supported client API.
	for _, api := range []string{gateway.ChatAPI, gateway.ResponsesAPI} {
		index := slices.IndexFunc(models, func(model gateway.Model) bool {
			return slices.Contains(model.APIs, api)
		})
		if index >= maxPoolModels {
			selected[maxPoolModels-1] = models[index]
			break
		}
	}

	return selected
}

func (s *session) mapPools(policy string) error {
	models := s.candidates()
	if len(models) == 0 {
		return errors.New("no eligible answering model; add a local worker or explicitly permit the selected remote provider")
	}

	uses := s.targets()
	names := slices.Sorted(maps.Keys(uses))
	pins := make(map[string]string)
	if policy == "custom" {
		var available []string
		for _, model := range models {
			available = append(available, model.Name)
		}

		answer, err := s.ask("suggestion", "Describe a preference (e.g. prefer local, fastest, best intelligence, lowest cost), a model name or pool=model pairs separated by commas.\nPools: "+strings.Join(names, ", ")+"\nModels: "+strings.Join(available, ", "), "")
		if err != nil {
			return err
		}

		preference := strings.ToLower(answer)
		switch {
		case slices.Contains(available, answer):
			pins["*"] = answer
		case strings.Contains(answer, "="):
			for pair := range strings.SplitSeq(answer, ",") {
				group, model, _ := strings.Cut(pair, "=")
				group, model = strings.TrimSpace(group), strings.TrimSpace(model)
				if !slices.Contains(names, group) || !slices.Contains(available, model) {
					return fmt.Errorf("unknown pool or ineligible model in %q", pair)
				}

				pins[group] = model
			}

			policy = "cost"
		case strings.Contains(preference, "local"):
			models = slices.DeleteFunc(models, func(model gateway.Model) bool { return model.Remote })
			policy = "cost"
		case strings.Contains(preference, "fast"), strings.Contains(preference, "speed"):
			policy = "speed"
		case strings.Contains(preference, "intelligen"), strings.Contains(preference, "smart"), strings.Contains(preference, "quality"):
			policy = "intelligence"
		case strings.Contains(preference, "cost"), strings.Contains(preference, "cheap"):
			policy = "cost"
		default:
			return errors.New("unrecognized suggestion; use a model name, pool=model, local, speed, cost or intelligence")
		}
	}

	var rates map[string]gateway.TokenRates
	if policy == "cost" {
		var err error
		rates, err = s.Config.StandardRates()
		if err != nil {
			return err
		}
	}

	rank := func(name string, group *gateway.PoolConfig, use poolUse) []gateway.Model {
		pin := cmp.Or(pins[name], pins["*"])
		tier := targetCapability(name, strings.ToLower(name+" "+use.hints))
		if policy == "intelligence" {
			tier = expert
		}

		eligible := slices.Clone(models)
		eligible = slices.DeleteFunc(eligible, func(model gateway.Model) bool {
			if pin != "" && model.Name != pin {
				return true
			}

			if name == "planner" && (model.HostedDeployment() || model.DisableChatTools && model.PlanningAPI != gateway.ResponsesAPI) {
				return true
			}

			if name == "planner" && policy == "cost" && pin == "" {
				if rating := ratedCapability(model, planningTask); rating > 0 && rating < advanced {
					return true
				}
			}

			return group != nil && slices.ContainsFunc(group.Members, func(member gateway.Member) bool {
				return member.Model == model.Name && member.Disabled
			})
		})

		scores := make(map[string]taskScore, len(eligible))
		for _, model := range eligible {
			scores[model.Name] = use.score(model, tier)
		}

		slices.SortStableFunc(eligible, func(a, b gateway.Model) int {
			left, right := scores[a.Name], scores[b.Name]
			switch policy {
			case "speed":
				return cmp.Compare(intelligence(a), intelligence(b))
			case "intelligence":
				return cmp.Or(cmp.Compare(right.fit, left.fit), cmp.Compare(intelligence(b), intelligence(a)), cmp.Compare(b.ContextTokens, a.ContextTokens))
			default:
				return cmp.Or(cmp.Compare(right.fit, left.fit),
					cmp.Compare(price(a, rates[a.Name]), price(b, rates[b.Name])),
					cmp.Compare(left.level, right.level), cmp.Compare(a.Cooldown, b.Cooldown),
					cmp.Compare(b.ContextTokens, a.ContextTokens))
			}
		})

		return rankedMembers(eligible, name == "planner")
	}

	s.mapped = make(map[string]poolUse)
	original := s.Config
	original.Pools = slices.Clone(s.Config.Pools)
	for _, name := range names {
		group := s.Config.Pool(name)
		if s.action == "repair" && group != nil && len(group.Members) != 0 {
			continue
		}

		eligible := rank(name, group, uses[name])
		if len(eligible) == 0 {
			if name == "planner" && group == nil && policy == "cost" && pins[name] == "" {
				s.notes = append(s.notes, "Planner not enabled: no suitable planning model. Choose an advanced or expert model with tool support.")
				continue
			}

			return fmt.Errorf("no eligible model for %s", name)
		}

		if group == nil {
			s.Config.Pools = append(s.Config.Pools, gateway.PoolConfig{Name: name, Classifications: []gateway.Workload{}})
			group = s.Config.Pool(name)
		}

		group.Strategy = "priority"
		if policy == "speed" && name != "planner" {
			group.Strategy = "fastest"
		}

		group.Members = assign(group.Members, eligible)
		s.mapped[name] = uses[name]
	}

	if _, custom := s.Config.Workflows["agent"]; !custom && (policy == "cost" || policy == "intelligence") && s.Config.APIKeys != nil && s.action != "repair" {
		s.splitAgent(func(tier string, use poolUse) []gateway.Member {
			group := original.Pool(tier)
			var previous []gateway.Member
			if group != nil {
				previous = group.Members
			}

			return assign(previous, rank(tier, group, use))
		})
	}

	return nil
}

func assign(previous []gateway.Member, eligible []gateway.Model) []gateway.Member {
	members := slices.DeleteFunc(slices.Clone(previous), func(member gateway.Member) bool { return !member.Disabled })
	for index, model := range eligible {
		member := gateway.Member{Model: model.Name}
		for _, old := range previous {
			if old.Model == model.Name {
				member = old
				break
			}
		}

		member.Priority = new(index)
		members = append(members, member)
	}

	return members
}

// Use the enrolled workflow, so wildcard matches, disabled categories and
// missing tiers are resolved exactly as they would be when serving.
func (s *session) splitAgent(selectMembers func(string, poolUse) []gateway.Member) {
	var flow gateway.WorkflowDefinition
	for _, entry := range s.Config.WorkflowCatalog() {
		if entry.Name == "agent" {
			flow = entry.Definition
			break
		}
	}

	var routes map[string]string
	for _, step := range flow.Steps {
		if step.Type == inference.Execute {
			routes = step.CategoryPools
		}
	}

	var splits []string
	for _, task := range slices.Sorted(maps.Keys(routes)) {
		tier := routes[task]
		group := *s.Config.Pool(tier)
		members := selectMembers(tier, poolUse{tasks: []string{task}})
		if !reflect.DeepEqual(members, group.Members) {
			group.Members = members
			group.Classifications = []gateway.Workload{}
			name := s.matchSplit(task, group, splits)
			if name == "" {
				name = s.taskPoolName(task)
				group.Name = name
				s.Config.Pools = append(s.Config.Pools, group)
				splits = append(splits, name)
			}

			routes[task] = name
		}

		use := s.mapped[routes[task]]
		use.tasks = append(use.tasks, task)
		s.mapped[routes[task]] = use
	}

	if len(splits) == 0 {
		return
	}

	s.Config.Workflows = maps.Clone(s.Config.Workflows)
	if s.Config.Workflows == nil {
		s.Config.Workflows = make(map[string]gateway.WorkflowDefinition)
	}

	s.Config.Workflows["agent"] = flow
}

func (s *session) matchSplit(task string, group gateway.PoolConfig, splits []string) string {
	for _, name := range splits {
		group.Name = name
		if skill(s.mapped[name].tasks[0]) == skill(task) && reflect.DeepEqual(group, *s.Config.Pool(name)) {
			return name
		}
	}

	return ""
}

func (s *session) taskPoolName(task string) string {
	const maxLength = 64
	base := "agent-" + cmp.Or(skill(task), task)
	name := base[:min(len(base), maxLength)]
	for suffix := 2; s.Config.Pool(name) != nil; suffix++ {
		ending := "-" + strconv.Itoa(suffix)
		name = base[:min(len(base), maxLength-len(ending))] + ending
	}

	return name
}
