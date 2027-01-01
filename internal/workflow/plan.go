package workflow

import (
	"cmp"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/profile"
)

type Request struct {
	Name string            `json:"name"`
	Args map[string]string `json:"args,omitempty"`
}

type Preview struct {
	Step
	Targets []Status `json:"targets,omitempty"`
	Reused  bool     `json:"reused,omitempty"`
}

type Plan struct {
	Request
	Directory   string       `json:"directory"`
	Team        string       `json:"team,omitempty"`
	Steps       []Preview    `json:"steps"`
	Digest      string       `json:"digest"`
	Approval    *ApplyReview `json:"approval,omitempty"`
	definition  []Step
	runner      *Runner
	environment map[string]string
	gitArgs     []string
}

var (
	//go:embed prompts/review.md
	reviewPromptDoc string
	//go:embed prompts/patch.md
	patchPromptDoc string
	//go:embed prompts/ask.md
	askPromptDoc string

	defaultReviewPrompt = promptReformat(reviewPromptDoc)
	defaultPatchPrompt  = promptReformat(patchPromptDoc)
)

func promptReformat(prompt string) string {
	return strings.ReplaceAll(strings.Trim(prompt, "\r\n"), "\r\n", "\n")
}

func Starter() Definition {
	return Definition{Name: "ask", Steps: []Step{{Name: "answer", Type: "query", Prompt: promptReformat(askPromptDoc)}}}
}

func (plan *Plan) review() (Definition, error) {
	base := cmp.Or(plan.Args["base"], "HEAD")
	scope := plan.Args["scope"]
	for key := range plan.Args {
		if key != "base" && key != "scope" && key != "apply" {
			return Definition{}, fmt.Errorf("unexpected review argument %s", key)
		}
	}

	if strings.HasPrefix(base, "-") || strings.ContainsAny(base, " \r\n\t\x00") || scope != "" && !filepath.IsLocal(scope) {
		return Definition{}, errors.New("expected a Git revision and a project-relative scope")
	}

	apply, err := strconv.ParseBool(cmp.Or(plan.Args["apply"], "false"))
	if err != nil {
		return Definition{}, errors.New("apply must be true or false")
	}

	plan.gitArgs = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--no-color", base, "--", cmp.Or(scope, ".")}
	steps := []Step{
		{Name: "diff", Type: "shell", Run: "git " + strings.Join(plan.gitArgs, " ")},
		{Name: "reviews", Type: "query", Execution: parallel, DependsOn: []string{"diff"},
			Prompt: plan.runner.ReviewPrompt},
		{Name: "patch", Type: "query", Execution: first, DependsOn: []string{"diff", "reviews"},
			Prompt: plan.runner.PatchPrompt},
	}
	if apply {
		steps = append(steps, Step{Name: "apply", Type: "apply", Source: "patch", DependsOn: []string{"patch"}, Verify: "git diff --check"})
	}

	return Definition{Name: Review, Steps: steps}, nil
}

func (runner *Runner) Plan(request Request, validateOnly bool) (*Plan, error) {
	return runner.prepare(request, validateOnly, nil)
}

func (runner *Runner) Resume(prior *Run) (*Plan, error) {
	return runner.prepare(prior.Request, false, prior)
}

func (plan *Plan) checkResume(prior *Run) error {
	if prior.State == applying || prior.State == denied {
		return errors.New("cannot replay an uncertain or denied apply; inspect the project before a new run")
	}

	if prior.State == "completed" || prior.Directory != plan.Directory || prior.Definition != plan.signature() {
		return errors.New("cannot resume completed or changed workflow")
	}

	return nil
}

func (runner *Runner) prepare(request Request, validateOnly bool, prior *Run) (*Plan, error) {
	plan := &Plan{Request: request, Directory: runner.Directory, Team: runner.Team, runner: runner, environment: make(map[string]string)}
	plan.Args = maps.Clone(request.Args)
	for _, key := range runner.Environment {
		plan.environment[key] = os.Getenv(key)
	}

	var definition Definition
	var err error
	if request.Name == Review {
		definition, err = plan.review()
	} else if path := runner.definitions[request.Name]; path != "" {
		err = profile.Read(path, &definition)
	} else {
		return nil, errors.New("unknown workflow; project definitions require --allow-project-workflows")
	}

	if err != nil {
		return nil, err
	}

	if definition.Name != request.Name {
		return nil, errors.New("workflow name must match filename")
	}

	steps, err := definition.ordered()
	if err != nil {
		return nil, err
	}

	known := make(map[string]string)
	for index, step := range steps {
		step.Timeout = cmp.Or(step.Timeout, runner.Runtime.RequestTimeout)
		var targets []Status
		if step.Type == "query" {
			step.Role = cmp.Or(step.Role, defaultRole)
			role, ok := runner.Roles[step.Role]
			if !ok {
				return nil, fmt.Errorf("step %s: unknown role %q", step.Name, step.Role)
			}

			step.Execution = cmp.Or(step.Execution, role.Execution, first)
			for _, name := range role.Backends {
				targets = append(targets, runner.status(name))
			}
		}

		if step.Type == "apply" {
			step.Verify = cmp.Or(step.Verify, runner.Teams[runner.Team].Verify, "git diff --check")
		}

		plan.definition = append(plan.definition, step)
		view := Preview{Step: step, Targets: targets}
		vars := variables{plan: plan, step: step, validate: validateOnly, preview: true, outputs: known}
		if step.ForEach != "" {
			if _, err := vars.iterations(); err != nil {
				return nil, fmt.Errorf("%s: %w", step.Name, err)
			}
		}

		if err := vars.render(&view.Step); err != nil {
			return nil, fmt.Errorf("%s: %w", step.Name, err)
		}

		if prior != nil && index < len(prior.Steps) && prior.Steps[index].Error == "" {
			view.Reused = true
			known[step.Name] = prior.Steps[index].Output
		}

		plan.Steps = append(plan.Steps, view)
	}

	if prior != nil {
		if err := plan.checkResume(prior); err != nil {
			return nil, err
		}

		plan.Approval = prior.Approval
	}

	data, err := json.Marshal([]any{plan, plan.definition, runner.Settings, runner.profileID, plan.environment, runner.Profile, prior})
	if err != nil {
		return nil, err
	}

	plan.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	return plan, nil
}

func (plan *Plan) signature() string {
	data, _ := json.Marshal([]any{plan.Request, plan.Team, plan.definition, plan.runner.Settings,
		plan.runner.profileID, plan.runner.Profile, plan.environment})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type variables struct {
	plan     *Plan
	step     Step
	outputs  map[string]string
	item     string
	validate bool
	preview  bool
	shellEnv *[]string
}

func (vars variables) lookup(key string) (any, bool, error) {
	plan := vars.plan
	runner := plan.runner
	switch key {
	case "item":
		if vars.step.ForEach == "" {
			return nil, false, errors.New("item requires for_each")
		}

		return vars.item, vars.preview, nil
	case "team":
		return plan.Team, false, nil
	case "ecosystem.name":
		return runner.Ecosystem, false, nil
	case "ecosystem.knowledge":
		return runner.Ecosystems[runner.Ecosystem].Knowledge, false, nil
	case "ecosystem.current_project":
		return runner.Project, false, nil
	case "ecosystem.current_project.type":
		return runner.Ecosystems[runner.Ecosystem].Projects[runner.Project].Type, false, nil
	case "ecosystem.current_project.depends_on":
		return runner.Ecosystems[runner.Ecosystem].Projects[runner.Project].DependsOn, false, nil
	}

	prefix, name, _ := strings.Cut(key, ".")
	switch prefix {
	case "args":
		if identifier.MatchString(name) {
			value, ok := plan.Args[name]
			if !ok {
				return nil, vars.validate, nil
			}

			return value, false, nil
		}
	case "env":
		if value, allowed := plan.environment[name]; allowed {
			return value, false, nil
		}
	case "steps":
		id, suffix, _ := strings.Cut(name, ".")
		if suffix == "output" && slices.Contains(vars.step.DependsOn, id) {
			output, ok := vars.outputs[id]
			return output, !ok, nil
		}
	}

	return nil, false, fmt.Errorf("unknown, undeclared or disallowed variable %q", key)
}

func quoteShell(text string) string {
	if runtime.GOOS == "windows" {
		return "'" + strings.ReplaceAll(text, "'", "''") + "'"
	}

	return "'" + strings.ReplaceAll(text, "'", "'\\''") + "'"
}

func splitFilters(expression string) ([]string, error) {
	var filters []string
	var quote rune
	var escaped bool
	start := 0
	for index, char := range expression {
		switch {
		case escaped:
			escaped = false
		case quote != 0 && char == '\\':
			escaped = true
		case quote != 0 && char == quote:
			quote = 0
		case quote == 0 && (char == '\'' || char == '"'):
			quote = char
		case quote == 0 && char == '|':
			filters = append(filters, expression[start:index])
			start = index + 1
		}
	}

	if quote != 0 {
		return nil, errors.New("unterminated filter argument")
	}

	return append(filters, expression[start:]), nil
}

func (vars variables) evaluate(expression string, command bool) (any, bool, error) {
	parts, err := splitFilters(expression)
	if err != nil {
		return nil, false, err
	}

	key := strings.TrimSpace(parts[0])
	value, pending, err := vars.lookup(key)
	if err != nil {
		return nil, false, err
	}

	for _, filter := range parts[1:] {
		name, param, hasParam := strings.Cut(strings.TrimSpace(filter), "(")
		if hasParam && (!strings.HasSuffix(param, ")") || name != "default" && name != "join" && name != "truncate_chars") {
			return nil, false, fmt.Errorf("invalid arguments for filter %s", name)
		}

		if value == nil && !pending && name != "default" {
			return nil, false, fmt.Errorf("missing %s", key)
		}

		param = strings.TrimSpace(strings.TrimSuffix(param, ")"))
		if text, err := strconv.Unquote(param); err == nil {
			param = text
		} else {
			param = strings.Trim(param, "'")
		}

		switch name {
		case "default":
			if value == nil || value == "" {
				value = param
			}
		case "trim":
			value = strings.TrimSpace(fmt.Sprint(value))
		case "lines":
			text := strings.TrimRight(strings.ReplaceAll(fmt.Sprint(value), "\r\n", "\n"), "\n")
			var lines []string
			if text != "" {
				lines = strings.Split(text, "\n")
			}

			value = lines
		case "join":
			list, ok := value.([]string)
			if !ok && !pending {
				return nil, false, errors.New("join requires a list")
			}

			value = strings.Join(list, param)
		case "json":
			data, _ := json.Marshal(value)
			value = string(data)
		case "truncate_chars":
			count, err := strconv.Atoi(param)
			if err != nil || count < 0 {
				return nil, false, errors.New("invalid truncate_chars limit")
			}

			runes := []rune(fmt.Sprint(value))
			value = string(runes[:min(len(runes), count)])
		case "shell_escape":
			if !command {
				value = quoteShell(fmt.Sprint(value))
			}
		default:
			return nil, false, fmt.Errorf("unknown template filter %q", name)
		}
	}

	if pending {
		return "{{ " + strings.TrimSpace(expression) + " }}", true, nil
	}

	if value == nil {
		return nil, false, fmt.Errorf("missing %s", key)
	}

	return value, false, nil
}

func (vars variables) iterations() ([]string, error) {
	if vars.step.ForEach == "" {
		return []string{""}, nil
	}

	value, pending, err := vars.evaluate(vars.step.ForEach, false)
	if err != nil || pending {
		return nil, err
	}

	items, ok := value.([]string)
	if !ok || len(items) > vars.plan.runner.MaxItems {
		return nil, errors.New("for_each needs a list within max_items")
	}

	return items, nil
}

func (vars variables) render(step *Step) error {
	for _, field := range []*string{&step.Run, &step.Prompt, &step.Verify} {
		if *field == "" || vars.plan.Name == Review && field == &step.Run {
			continue
		}

		command := field != &step.Prompt
		var out strings.Builder
		rest := *field
		for {
			before, after, found := strings.Cut(rest, "{{")
			out.WriteString(before)
			if !found {
				break
			}

			expression, tail, closed := strings.Cut(after, "}}")
			if !closed {
				return errors.New("unterminated template expression")
			}

			value, pending, err := vars.evaluate(expression, command)
			if err != nil {
				return err
			}

			text := fmt.Sprint(value)
			if command && vars.shellEnv != nil {
				name := "LLMGW_VALUE_" + strconv.Itoa(len(*vars.shellEnv))
				*vars.shellEnv = append(*vars.shellEnv, name+"="+text)
				text = `"${` + name + `}"`
				if runtime.GOOS == "windows" {
					text = `$env:` + name
				}
			} else if command && !pending {
				text = quoteShell(text)
			}

			if out.Len()+len(text) > int(vars.plan.runner.Runtime.RequestBytes) {
				return errors.New("rendered input exceeds runtime.request_bytes")
			}

			out.WriteString(text)
			rest = tail
		}

		if out.Len() > int(vars.plan.runner.Runtime.RequestBytes) {
			return errors.New("workflow input exceeds runtime.request_bytes")
		}

		*field = out.String()
	}

	return nil
}
