package setup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/heucuva/llmgw/internal/gateway"
)

func guided(t *testing.T, path string, answers map[string]string) Result {
	t.Helper()
	result, err := Run(t.Context(), Options{
		Path:           path,
		Authorize:      func(gateway.Config, []byte) error { return nil },
		ReadPassphrase: func(bool) ([]byte, error) { return []byte("setup test passphrase"), nil },
		Ask: func(prompt Prompt) (string, error) {
			if prompt.ID == "confirm" {
				return "yes", nil
			}

			return answers[prompt.ID], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(result.Destination)
	if err != nil {
		t.Fatal(err)
	}

	result.Config = config
	return result
}

func TestGuidedBranches(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	first := guided(t, path, nil)
	if first.Flow != "quick-new" || first.Backup != "" || first.Config.Pool("max") == nil {
		t.Fatal("expected new profile with automatic chat tiers")
	}

	full := guided(t, path, map[string]string{
		"mode": "full", "listen": "127.0.0.1:9911", "workspace": dir,
		"web": "yes", "track": "yes", "budget": "15", "advanced": "yes",
		"runtime": `{"quiet":true}`, "responses": "yes",
	})
	if full.Flow != "full-edit" || full.Config.Listen != "127.0.0.1:9911" || full.Config.Runtime.WorkflowDirectory != dir ||
		!full.Config.Admin.Web || full.Config.Costs.MonthlyBudget != 15 || !*full.Config.Runtime.Quiet || !*full.Config.Runtime.CLIResponses {
		t.Fatal("full settings not saved")
	}

	edit := guided(t, path, map[string]string{"source": "ollama", "model": "changed"})
	if edit.Flow != "quick-edit" || edit.Config.Model("local").Model != "changed" || edit.Config.Listen != full.Config.Listen {
		t.Fatal("quick edit did not preserve settings")
	}

	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	reset := guided(t, path, map[string]string{"mode": "full", "action": "new", "keyed": "yes", "vault": filepath.Join(dir, "listener")})
	backup, err := os.ReadFile(filepath.Join(dir, reset.Backup))
	if err != nil || !bytes.Equal(backup, original) || reset.Flow != "full-new" || reset.Config.Listen == full.Config.Listen ||
		!reset.Config.Admin.Web || reset.Config.Pool("agent-complex") == nil || reset.Config.Pool("planner") == nil {
		t.Fatal("reset must back up, keep access and enroll keyed workflows")
	}

	broken := []byte("listen: 127.0.0.1:9191\npools:\n  - name: simple\n    members: [{model: missing}]\n")
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}

	repair := guided(t, path, map[string]string{"action": "repair"})
	if repair.Flow != "repair" || repair.Config.Listen != "127.0.0.1:9191" || repair.Config.Pool("simple").Members[0].Model != "local" {
		t.Fatal("repair did not restore local routes")
	}
}

func TestFullSetupPathSuggestions(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	const profile = "gateway.yaml"
	config := guided(t, profile, map[string]string{"mode": "full", "keyed": "yes"}).Config
	keys := config.APIKeys
	if config.Runtime.WorkflowDirectory != dir || keys == nil || keys.Vault != filepath.Join(dir, profile+".vault") ||
		keys.UnlockFile != filepath.Join(dir, "private", profile+".unlock") {
		t.Fatalf("unexpected defaults: workspace %q, keys %+v", config.Runtime.WorkflowDirectory, keys)
	}

	workspace := t.TempDir()
	vault := filepath.Join(dir, "custom.vault")
	created := guided(t, profile, map[string]string{"mode": "full", "workspace": workspace, "vault": vault, "unlock": "-"})
	reopened := guided(t, profile, map[string]string{"mode": "full"})
	if len(created.ListenerKey) == 0 || len(reopened.ListenerKey) != 0 {
		t.Fatal("expected a listener key only when creating the empty passphrase vault")
	}

	edited := reopened.Config
	if edited.Runtime.WorkflowDirectory != workspace || edited.APIKeys.Vault != vault || edited.APIKeys.UnlockFile != "" {
		t.Fatal("accepting edit defaults must preserve custom paths and passphrase-only access")
	}
}

func TestPoolSettings(t *testing.T) {
	const list = `- name: standard
  members:
    - model: local
      capacity: 1
      schedule: {days: [mon], hours: ["08:00-17:00"]}
- name: classification
  members: [{model: classifier}]`
	for _, input := range []string{list, "pools:\n" + list} {
		result := guided(t, filepath.Join(t.TempDir(), "profile.json"), map[string]string{
			"mode": "full", "pools": input,
		})
		member := result.Config.Pool("standard").Members[0]
		if member.Model != "local" || member.Capacity != 1 || member.Schedule == nil || result.Config.Pool("max") != nil {
			t.Fatalf("invalid YAML replacement: %+v", result.Config.Pools)
		}
	}

	for _, input := range []string{"- name: standard\n  typo: 1", list + "\n---\n[]", "pools: null"} {
		s := session{Options: Options{Ask: func(Prompt) (string, error) { return input, nil }}}
		if err := s.settings("pools", "", &s.Config.Pools); err == nil {
			t.Fatalf("accepted invalid YAML: %s", input)
		}
	}
}

func TestMappingPolicies(t *testing.T) {
	const catalog = `{"providers":{"sample":{"baseUrl":"https://example.com/v1","api":"openai-completions","apiKey":"${SAMPLE_API_KEY}",
		"models":[{"id":"small-3b","cost":{"input":1,"output":1}},{"id":"large-70b","cost":{"input":9,"output":12}},
		{"id":"other-8b"},{"id":"other-9b"},{"id":"other-10b"},
		{"id":"mid-14b","input":["text","image"],"contextWindow":8192,"maxTokens":1024,"cost":{"input":2,"output":3}}]}}}`
	for _, test := range []struct{ choice, first, strategy string }{
		{"cost", "mid-14b", "priority"},
		{"intelligence", "large-70b", "priority"},
		{"speed", "small-3b", "fastest"},
		{"custom", "large-70b", "priority"},
	} {
		t.Run(test.choice, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile.json")
			result := guided(t, path, map[string]string{
				"mode": "full", "source": "import", "file": catalog, "remote": "yes", "mapping": test.choice,
				"advanced": "yes", "workflows": `{"writer":{"steps":[{"name":"compose","type":"direct","pool":"writing"}]},"chat":{"disabled":true}}`,
				"suggestion": "writing=sample/large-70b",
			})
			group := result.Config.Pool("writing")
			count := 5
			if test.choice == "custom" {
				count = 1
			}

			if group == nil || len(group.Members) != count || group.Members[0].Model != "sample/"+test.first || group.Strategy != test.strategy ||
				result.Config.Pool("max") != nil || result.Config.Pool("classification").Members[0].Model != "classifier" {
				t.Fatalf("unexpected routing: %+v", group)
			}

			model := result.Config.Model("sample/mid-14b")
			if !model.Remote || model.KeyEnv != "SAMPLE_API_KEY" || !model.Vision || model.ContextTokens != 8192 {
				t.Fatal("catalog metadata lost")
			}
		})
	}
}

func TestCostTierMapping(t *testing.T) {
	const catalog = `
model_templates:
  cloud:
    base_url: https://api.openai.com/v1
    remote: true
    capacity: 1
    apis: [chat/completions, responses]
    reasoning_efforts: [low, high, xhigh]
models:
  - {name: coordinator, template: cloud, model: gpt-6.3-astra}
  - {name: worker, template: cloud, model: gpt-6.2-sol}
  - {name: budget, template: cloud, model: gpt-6-luna}
  - {name: generalist, template: cloud, model: gpt-6.1-terra}
`
	answers := map[string]string{
		"mode": "full", "source": "import", "file": catalog, "remote": "yes",
		"keyed": "yes", "mapping": "cost",
	}
	path := filepath.Join(t.TempDir(), "profile.yaml")
	config := guided(t, path, answers).Config
	for name, want := range map[string]string{
		"simple": "budget", "agent-simple": "budget", "standard": "generalist", "agent-standard": "generalist",
		"complex": "worker", "agent-complex": "worker", "planner": "coordinator", "max": "coordinator",
	} {
		pool := config.Pool(name)
		count := 4
		if name == "planner" {
			count = 2
		}

		if pool == nil || len(pool.Members) != count || pool.Members[0].Model != want {
			t.Errorf("%s: want %s first among %d eligible models, got %+v", name, want, count, pool)
		}
	}

	if config.Pool("planner").Members[1].Model != "worker" {
		t.Fatal("planning should fall back to Sol, not Terra or Luna")
	}

	verifyTasks := func(config gateway.Config) {
		t.Helper()
		routes := config.Workflows["agent"].Steps
		if len(routes) < 3 {
			t.Fatal("expected saved Agent task routes")
		}

		for task, want := range map[string]string{
			"implementation": "worker", "testing-verification": "worker", "debugging": "worker", "code-review": "worker",
			"architecture-planning": "coordinator", "planning-decision-support": "coordinator",
			"research-synthesis": "coordinator", "math-logic": "coordinator", "extraction": "budget", "drafting": "generalist",
		} {
			pool := config.Pool(routes[2].CategoryPool(task))
			if pool == nil || len(pool.Members) != 4 || pool.Members[0].Model != want {
				t.Errorf("%s: want %s, got %+v", task, want, pool)
			}
		}
	}
	verifyTasks(config)
	verifyTasks(guided(t, path, map[string]string{"action": "edit", "mapping": "cost", "remote": "yes"}).Config)

	answers["advanced"] = "yes"
	answers["costs"] = `{"per_million":{"coordinator":{"input":1.5,"output":7.5}}}`
	config = guided(t, filepath.Join(t.TempDir(), "repriced.yaml"), answers).Config
	code := config.Workflows["agent"].Steps[2].CategoryPool("implementation")
	if config.Pool(code).Members[0].Model != "coordinator" {
		t.Fatal("the cheaper of two expert coding models should win regardless of overall rating")
	}

	answers["capabilities"] = `{"generalist": 4}`
	answers["costs"] = `{"per_million":{"worker":{"input":0.2,"output":0.5}}}`
	config = guided(t, filepath.Join(t.TempDir(), "rated.yaml"), answers).Config
	if config.Model("generalist").Capability != 4 || config.Pool("planner").Members[0].Model != "generalist" ||
		config.Pool("complex").Members[0].Model != "worker" || config.Pool("standard").Members[0].Model != "worker" {
		t.Fatal("saved ratings and prices should override the bundled estimates")
	}
}

func TestTaskRatings(t *testing.T) {
	const catalog = `[
		{"name":"a","base_url":"https://api.openai.com/v1","model":"gpt-6.3-astra","remote":true,"capacity":1,"apis":["chat/completions"]},
		{"name":"b","base_url":"https://api.openai.com/v1","model":"gpt-6.2-sol","remote":true,"capacity":1,"apis":["chat/completions"],"task_capabilities":{"implementation":2}}
	]`
	answers := map[string]string{
		"mode": "full", "source": "import", "file": catalog, "remote": "yes",
		"keyed": "yes", "mapping": "cost", "advanced": "yes",
		"task-capabilities": "a:\n  planning-decision-support: 1",
	}
	config := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), answers).Config
	steps := config.Workflows["agent"].Steps
	if len(steps) < 3 || config.Pool(steps[2].CategoryPool("implementation")).Members[0].Model != "a" ||
		config.Pool(steps[2].CategoryPool("testing-verification")).Members[0].Model != "b" ||
		config.Pool("planner").Members[0].Model != "b" || config.Model("a").TaskCapabilities["planning-decision-support"] != 1 {
		t.Fatal("catalog and guided task overrides must take precedence independently of overall capability")
	}

	answers["workflows"] = `{"coding":{"steps":[{"name":"write","type":"direct","pool":"writer"}]},
		"agent":{"steps":[{"name":"plan","type":"plan"},{"name":"build","type":"build","depends_on":["plan"]},
		{"name":"run","type":"execute","depends_on":["build"],"category_pools":{"implementation":"custom-code","*":"other"}},
		{"name":"finish","type":"synthesize","depends_on":["run"]}]}}`
	config = guided(t, filepath.Join(t.TempDir(), "custom.json"), answers).Config
	routes := config.Workflows["agent"].Steps[2].CategoryPools
	if len(routes) != 2 || routes["*"] != "other" || routes["implementation"] != "custom-code" ||
		config.Pool("custom-code").Members[0].Model != "a" || config.Pool("writer").Members[0].Model != "a" || config.Pool("agent-planning") != nil {
		t.Fatalf("custom Agent routes must stay intact, got %v", routes)
	}

	for task, value := range map[string]int{"implementation": 5, "misspelled-task": 3} {
		config.Model("b").TaskCapabilities = map[string]int{task: value}
		if err := config.Validate(); err == nil || !strings.Contains(err.Error(), task) {
			t.Fatalf("expected an error for %s: %v", task, err)
		}
	}
}

func TestCostLANAndAPICoverage(t *testing.T) {
	const catalog = `[
		{"name":"metered","base_url":"https://api.openai.com/v1","model":"gpt-6.1-terra","remote":true,"capacity":1,"apis":["chat/completions"]},
		{"name":"lan","base_url":"http://10.0.0.12:1234/v1","model":"custom-35b","remote":true,"capacity":1,"apis":["chat/completions"]},
		{"name":"a","base_url":"https://example.com/v1","model":"a-14b","remote":true,"capacity":1,"apis":["chat/completions"]},
		{"name":"b","base_url":"https://example.com/v1","model":"b-14b","remote":true,"capacity":1,"apis":["chat/completions"]},
		{"name":"c","base_url":"https://example.com/v1","model":"c-14b","remote":true,"capacity":1,"apis":["chat/completions"]},
		{"name":"responses","base_url":"https://example.com/v1","model":"custom-14b","remote":true,"capacity":1,"apis":["responses"]}
	]`
	answers := map[string]string{"source": "import", "file": catalog, "remote": "yes", "mapping": "cost"}
	config := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), answers).Config
	members := config.Pool("standard").Members
	if len(members) != 5 || members[0].Model != "lan" || members[1].Model != "metered" || members[4].Model != "responses" {
		t.Fatalf("expected the final slot to preserve Responses without displacing the highest ranked Chat workers, got %+v", members)
	}

	answers["mode"], answers["advanced"] = "full", "yes"
	answers["costs"] = `{"per_million":{"lan":{"input":10,"output":20}}}`
	config = guided(t, filepath.Join(t.TempDir(), "priced.yaml"), answers).Config
	if config.Pool("standard").Members[0].Model != "metered" {
		t.Fatal("an explicit LAN rate must take precedence over the self-hosted estimate")
	}
}

func TestCostReviewOnlyRequiresAssignedKeys(t *testing.T) {
	const catalog = `
model_templates:
  cloud: {base_url: "https://api.openai.com/v1", remote: true, key_env: CLOUD_KEY, capacity: 1, apis: [chat/completions]}
models:
  - {name: local, model: "llmgw-qwen4:262k", base_url: "http://localhost:11434/v1", capacity: 1, apis: [chat/completions]}
  - {name: lan, template: cloud, model: qwen4, base_url: "http://10.0.0.121:1234/v1", key_env: LAN_KEY}
  - {name: lan2, template: cloud, model: qwen4, base_url: "http://10.0.0.122:1234/v1", key_env: LAN_KEY_122}
  - {name: astra, template: cloud, model: gpt-6.3-astra}
  - {name: sol, template: cloud, model: gpt-6.2-sol}
  - {name: terra, template: cloud, model: gpt-6.1-terra}
  - {name: luna, template: cloud, model: gpt-6-luna}
  - {name: unused, template: cloud, model: tiny, key_env: UNUSED_KEY}
`
	answers := map[string]string{"source": "import", "file": catalog, "remote": "yes", "mapping": "cost"}
	path := filepath.Join(t.TempDir(), "profile.yaml")
	_, err := Run(t.Context(), Options{
		Path:      path,
		Authorize: func(gateway.Config, []byte) error { return nil },
		Ask: func(prompt Prompt) (string, error) {
			if prompt.ID == "confirm" {
				keys := slices.Sorted(slices.Values(prompt.Review.KeyEnvs))
				if !slices.Equal(keys, []string{"CLOUD_KEY", "LAN_KEY", "LAN_KEY_122"}) {
					t.Fatalf("expected all enrolled keys once, including backups: %v", keys)
				}

				for _, pool := range prompt.Review.Pools {
					if pool.Name == "simple" && (len(pool.Members) != 5 || pool.Members[4].Rank != 5) {
						t.Fatalf("missing ranked backups in the review: %+v", pool)
					}
				}

				return "yes", nil
			}

			return answers[prompt.ID], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string][]string{
		"simple":   {"local", "lan", "lan2", "luna", "terra"},
		"standard": {"local", "lan", "lan2", "terra", "sol"},
		"complex":  {"sol", "astra", "local", "lan", "lan2"},
	} {
		members := config.Pool(name).Members
		if len(members) != len(want) {
			t.Fatalf("%s: expected five members, got %+v", name, members)
		}

		for index, member := range members {
			if member.Model != want[index] || member.Priority == nil || *member.Priority != index {
				t.Errorf("%s: expected %s at priority %d, got %+v", name, want[index], index, member)
			}
		}
	}
}

func TestSetupImportsAndSafety(t *testing.T) {
	const catalog = `
model_templates:
  base: {base_url: "http://127.0.0.1:11434/v1", apis: [chat/completions], capacity: 2}
models:
  - {name: worker, template: base, model: from-template}
listen: "127.0.0.1:9999"
`
	path := filepath.Join(t.TempDir(), "profile.json")
	result := guided(t, path, map[string]string{"source": "import", "file": catalog, "format": "json"})
	if result.Config.Listen == "127.0.0.1:9999" || result.Config.Model("worker").Capacity != 2 {
		t.Fatal("expected only expanded model registrations")
	}

	denied := errors.New("denied")
	_, err := Run(t.Context(), Options{
		Path: path, Authorize: func(gateway.Config, []byte) error { return denied },
		Ask: func(Prompt) (string, error) { t.Fatal("asked before authorization"); return "", nil },
	})
	if !errors.Is(err, denied) {
		t.Fatal("setup bypassed authorization")
	}

	_, err = Run(t.Context(), Options{
		Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
		Ask: func(prompt Prompt) (string, error) {
			switch prompt.ID {
			case "confirm":
				return "yes", nil
			case "format":
				return "yaml", os.WriteFile(path, []byte("other edit"), 0600)
			}

			return "", nil
		},
	})
	if !errors.Is(err, ErrChanged) {
		t.Fatal("concurrent change was not detected")
	}

	const key = "not-a-variable"
	result = guided(t, filepath.Join(t.TempDir(), "clean.json"), map[string]string{
		"source": "import", "file": `{"providers":{"test":{"baseUrl":"http://localhost:1234/v1","apiKey":"` + key + `","models":[{"id":"chat"}]}}}`,
	})
	if strings.Contains(result.Config.Model("test/chat").KeyEnv, key) {
		t.Fatal("imported a literal credential")
	}
}
