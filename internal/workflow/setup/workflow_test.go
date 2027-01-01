package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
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

func TestModelTableEdits(t *testing.T) {
	model := gateway.Model{Name: "remote", Remote: true, Capacity: 1, Target: gateway.Target{
		Model: "first", BaseURL: "https://api.groq.com/openai/v1", KeyEnv: "GROQ_API_KEY",
	}}
	for _, answer := range []string{
		`{"model":"next","capacity":1,"key_env":""}`,
		`{"model":"next","capacity":1,"key_env":"GROQ_API_KEY","base_url":"https://other.example"}`,
		`{"model":"next","capacity":0,"key_env":"GROQ_API_KEY"}`,
	} {
		edit := session{Options: Options{Ask: func(Prompt) (string, error) { return answer, nil }}}
		candidate := model
		if err := edit.editModel(&candidate); err == nil {
			t.Errorf("accepted invalid remote edit: %s", answer)
		}
	}

	model.Account, model.BaseURL, model.KeyEnv = "managed", "", ""
	edit := session{Options: Options{Ask: func(prompt Prompt) (string, error) {
		if prompt.Edit.BaseURL != nil || prompt.Edit.KeyEnv != nil {
			t.Fatal("account settings should not be offered for editing")
		}

		return `{"model":"next","capacity":"unlimited"}`, nil
	}}}
	if err := edit.editModel(&model); err != nil || model.Account != "managed" || model.Model != "next" || model.Capacity != units.UnlimitedSlots || !edit.hostedChat[model.Name] {
		t.Fatalf("unexpected account-backed model edit: %+v, %v", model, err)
	}
}

func TestProviderSetupEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "listener"), UnlockFile: filepath.Join(dir, "listener.unlock")}
	config.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"alice": {"chat", "research:read", "notifications:pair", "notifications:send"}}}
	config.Notifications = &gateway.NotificationPolicy{
		CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxClients: 2, MaxMessages: 5, TextBytes: 128,
	}
	config.Research = &gateway.ResearchPolicy{
		MaxConcurrent: 2, Timeout: units.Duration(5 * time.Second), ResponseBytes: 8192, TextBytes: 512,
		Sources: map[string]gateway.ResearchSource{"guide": {URL: "https://example.org/guide", Users: []string{"alice"}}},
	}
	config.Agents = map[string]gateway.AgentProfile{"review": {Users: []string{"alice"}, Instructions: "fixture"}}
	config.AgentCards = map[string]string{"review": "Published description"}
	config.AssistantVault = &apikey.Config{Vault: filepath.Join(dir, "assistant"), UnlockFile: filepath.Join(dir, "data.unlock")}
	config.ProviderVault = &apikey.Config{Vault: filepath.Join(dir, "providers"), UnlockFile: filepath.Join(dir, "unlock")}
	config.ProviderAccounts = map[string]gateway.ProviderAccount{"team": {BaseURL: gateway.OllamaURL, Vault: true}}
	config.DefaultProviderAccount = "team"
	config.Models = append(config.Models, gateway.Model{Name: "vector", Capacity: 1, APIs: []string{gateway.EmbeddingsAPI},
		Target: gateway.Target{Model: "embed", BaseURL: gateway.OllamaURL, Account: "team"}})
	config.EmbeddingSpaces = map[string]gateway.EmbeddingSpace{"docs": {Dimensions: 2, MaxBatch: 2, Replicas: []string{"vector"}}}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	edit := guided(t, path, map[string]string{"source": "keep"}).Config
	if edit.EmbeddingSpaces["docs"].Dimensions != 2 || edit.Model("vector") == nil {
		t.Fatal("lost embedding space during setup")
	}

	reset := guided(t, path, map[string]string{"action": "new"}).Config
	if reset.AgentCards["review"] != config.AgentCards["review"] {
		t.Fatal("routing reset lost the published agent card")
	}

	if !reflect.DeepEqual(edit.Research, config.Research) || !reflect.DeepEqual(reset.Research, config.Research) {
		t.Fatal("setup changed research sources, permissions or limits")
	}

	if edit.Notifications == nil || reset.Notifications == nil || *edit.Notifications != *config.Notifications || *reset.Notifications != *config.Notifications {
		t.Fatal("setup changed notification policy")
	}

	if reset.ListenerAccess == nil || !slices.Equal(reset.ListenerAccess.Users["alice"], config.ListenerAccess.Users["alice"]) || reset.Agents["review"].Instructions != "fixture" {
		t.Fatal("reset dropped listener restrictions")
	}

	if reset.ProviderVault == nil || reset.ProviderVault.Vault != config.ProviderVault.Vault || !reset.ProviderAccounts["team"].Vault || reset.DefaultProviderAccount != "team" {
		t.Fatal("reset lost provider access settings")
	}

	if reset.AssistantVault == nil || reset.AssistantVault.Vault != config.AssistantVault.Vault {
		t.Fatal("reset lost assistant vault settings")
	}

	if _, err := os.Stat(config.AssistantVault.Vault); !os.IsNotExist(err) {
		t.Fatal("setup unexpectedly initialized assistant vault")
	}

	if _, err := os.Stat(config.ProviderVault.Vault); !os.IsNotExist(err) {
		t.Fatal("setup unexpectedly initialized provider vault")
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

func TestHostedChatSetup(t *testing.T) {
	for _, preset := range []struct{ id, baseURL, keyEnv, protocol string }{
		{"groq", "https://api.groq.com/openai/v1", "GROQ_API_KEY", ""},
		{"together", "https://api.together.ai/v1", "TOGETHER_API_KEY", ""},
		{"fireworks", "https://api.fireworks.ai/inference/v1", "FIREWORKS_API_KEY", ""},
		{"xai", "https://api.grok.com/v1", "XAI_API_KEY", ""},
		{"deepseek", "https://api.deepseek.com", "DEEPSEEK_API_KEY", "deepseek-chat"},
		{"mistral", "https://api.mistral.ai/v1", "MISTRAL_API_KEY", "mistral-chat"},
		{"cerebras", "https://api.cerebras.ai/v1", "CEREBRAS_API_KEY", "cerebras-chat"},
		{"nvidia", "https://integrate.api.nvidia.com/v1", "NVIDIA_API_KEY", "nvidia-chat"},
		{"sambanova", "https://api.sambanova.ai/v1", "SAMBANOVA_API_KEY", "sambanova-chat"},
	} {
		t.Run(preset.id, func(t *testing.T) {
			t.Setenv(preset.keyEnv, "")
			for _, format := range []string{"json", "yaml"} {
				path := filepath.Join(t.TempDir(), "profile."+format)
				result := guided(t, path, map[string]string{
					"source": preset.id, "model": "org/example", "format": format, "remote": "yes", "url": "https://other.invalid/v1",
				})
				model := result.Config.Model(preset.id)
				if model == nil || model.Model != "org/example" || model.BaseURL != preset.baseURL || !model.Remote || !result.Config.AllowRemote ||
					model.KeyEnv != preset.keyEnv || model.Account != "" || !slices.Contains(result.MissingEnvs, preset.keyEnv) ||
					model.Protocol != preset.protocol || model.Vision || model.Capacity != 1 || !model.DisableChatTools || !slices.Equal(model.APIs, []string{gateway.ChatAPI}) {
					t.Fatalf("unexpected hosted Chat model: %+v", model)
				}
			}
		})
	}
}

func TestOpenRouterSetup(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	for _, format := range []string{"json", "yaml"} {
		path := filepath.Join(t.TempDir(), "profile."+format)
		result := guided(t, path, map[string]string{
			"source": "openrouter", "format": format, "model": "author/example", "openrouter-provider": "deepinfra/turbo", "remote": "yes",
		})
		model := result.Config.Model("openrouter")
		if model == nil || model.Protocol != gateway.OpenRouterChat || model.BaseURL != "https://openrouter.ai/api/v1" ||
			model.Model != "author/example" || model.OpenRouterProvider != "deepinfra/turbo" || model.KeyEnv != "OPENROUTER_API_KEY" ||
			!model.Remote || !result.Config.AllowRemote || !model.DisableChatTools || model.Vision || !slices.Equal(model.APIs, []string{gateway.ChatAPI}) {
			t.Fatalf("unexpected OpenRouter setup: %+v", model)
		}

		result.Config.ExplicitDefaults = true
		path = filepath.Join(filepath.Dir(path), "explicit."+format)
		if err := result.Config.SaveNew(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := gateway.Load(path)
		if err != nil || loaded.Model("openrouter").Target != model.Target {
			t.Fatalf("explicit profile did not preserve the pin: %v", err)
		}

		for _, provider := range []string{"", "first,second", "second", "imported"} {
			answers := map[string]string{"source": "openrouter", "model": "author/example", "openrouter-provider": provider, "confirm": "yes"}
			if provider == "imported" {
				imported := *model
				imported.OpenRouterProvider = provider
				data, err := json.Marshal([]gateway.Model{imported})
				if err != nil {
					t.Fatal(err)
				}

				answers["source"], answers["file"] = "import", string(data)
			}

			decline := provider == "second" || provider == "imported"
			asked := false
			_, err := Run(t.Context(), Options{
				Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
				Ask: func(prompt Prompt) (string, error) {
					if prompt.ID == "remote" {
						asked = true
						if prompt.Default != "no" || len(prompt.Destinations) != 1 || prompt.Destinations[0].Endpoint != gateway.OpenRouterURL ||
							prompt.Destinations[0].Name != "openrouter (author/example via "+provider+")" {
							t.Fatalf("unexpected OpenRouter approval: %+v", prompt)
						}

						if !decline {
							return "yes", nil
						}
					}

					return answers[prompt.ID], nil
				},
			})
			if err == nil || decline && (!asked || !errors.Is(err, ErrCanceled)) {
				t.Fatalf("unexpected pin edit result: %q %v", provider, err)
			}
		}

		loaded, err = gateway.Load(path)
		if err != nil || loaded.Model("openrouter").Target != model.Target {
			t.Fatalf("rejected edit changed the OpenRouter pin: %v", err)
		}
	}
}

func TestAzureOpenAISetup(t *testing.T) {
	t.Setenv("AZURE_OPENAI_API_KEY", "")
	for _, host := range []string{"openai.azure.com", "services.ai.azure.com"} {
		for _, format := range []string{"json", "yaml"} {
			path := filepath.Join(t.TempDir(), "profile."+format)
			answers := map[string]string{
				"source": "azure", "azure-host": host, "azure-resource": "My-Resource", "model": "Chat-Prod.2",
				"format": format, "remote": "yes", "url": "https://other.invalid/v1",
			}
			result := guided(t, path, answers)
			model := result.Config.Model("azure")
			base := "https://my-resource." + host + "/openai/v1"
			if model == nil || model.Protocol != gateway.AzureOpenAIChat || model.BaseURL != base || model.Model != "Chat-Prod.2" ||
				model.KeyEnv != "AZURE_OPENAI_API_KEY" || !slices.Contains(result.MissingEnvs, model.KeyEnv) || model.Account != "" ||
				!model.Remote || !result.Config.AllowRemote || !model.DisableChatTools || model.Vision || !slices.Equal(model.APIs, []string{gateway.ChatAPI}) {
				t.Fatalf("unexpected Azure registration: %+v", model)
			}

			imported := *model
			imported.Model = "Replacement"
			data, err := json.Marshal([]gateway.Model{imported})
			if err != nil {
				t.Fatal(err)
			}

			for _, source := range []string{"azure", "import"} {
				answers["source"], answers["model"], answers["file"], answers["remote"] = source, imported.Model, string(data), ""
				asked := false
				_, err := Run(t.Context(), Options{
					Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
					Ask: func(prompt Prompt) (string, error) {
						if prompt.ID == "remote" {
							asked = true
							if prompt.Default != "no" || len(prompt.Destinations) != 1 || prompt.Destinations[0].Endpoint != base ||
								prompt.Destinations[0].Name != "azure (deployment: Replacement; APIs: chat/completions)" {
								t.Fatalf("unexpected Azure approval: %+v", prompt)
							}
						}

						return answers[prompt.ID], nil
					},
				})
				if !asked || !errors.Is(err, ErrCanceled) {
					t.Fatalf("expected fresh deployment approval for %s: %v", source, err)
				}
			}

			loaded, err := gateway.Load(path)
			if err != nil || loaded.Model("azure").Target != model.Target {
				t.Fatalf("declined replacement changed Azure deployment: %v", err)
			}
		}
	}
}

func TestHostedChatConsent(t *testing.T) {
	const keyEnv = "LLMGW_TEST_GROQ_KEY"
	t.Setenv(keyEnv, "")
	path := filepath.Join(t.TempDir(), "profile.yaml")
	config := gateway.DefaultConfig()
	config.AllowRemote = true
	config.ProviderAccounts = map[string]gateway.ProviderAccount{"team": {BaseURL: gateway.OllamaURL, KeyEnv: "TEAM_KEY"}}
	config.DefaultProviderAccount = "team"
	config.Model(gateway.DefaultName).Account = "team"
	config.Models = append(config.Models, gateway.Model{
		Name: "off", Remote: true, Disabled: true, Capacity: 1, APIs: []string{gateway.ChatAPI},
		Target: gateway.Target{Model: "example", BaseURL: "https://api.groq.com/openai/v1", KeyEnv: keyEnv},
	})
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, answer := range []struct{ name, model, key, limits, approval string }{
		{"groq", "example", keyEnv, "", ""}, {"off", "example", keyEnv, "", "no"},
		{gateway.DefaultName, "example", keyEnv, "", "yes"}, {"groq", "", keyEnv, "", "yes"},
		{"groq", "example", "-", "", "yes"}, {"groq", "example", "not-a-variable", "", "yes"},
		{"groq", "example", keyEnv, `{"base_url":"https://other.invalid/v1"}`, "yes"},
	} {
		answers := map[string]string{
			"mode": "full", "source": "groq", "name": answer.name, "model": answer.model, "key": answer.key,
			"limits": answer.limits, "remote": answer.approval, "confirm": "yes",
		}
		asked := false
		_, err := Run(t.Context(), Options{
			Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
			Ask: func(prompt Prompt) (string, error) {
				switch prompt.ID {
				case "url":
					t.Fatal("hosted preset offered an editable destination")
				case "remote":
					asked = true
					if prompt.Default != "no" || len(prompt.Destinations) != 1 || prompt.Destinations[0].Endpoint != "https://api.groq.com/openai/v1" {
						t.Fatal("new hosted preset did not request fresh consent for its exact destination")
					}
				}

				return answers[prompt.ID], nil
			},
		})
		if err == nil || answer.approval != "yes" && (!asked || !errors.Is(err, ErrCanceled)) {
			t.Fatalf("unexpected hosted setup outcome for %+v: %v", answer, err)
		}

		if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, original) {
			t.Fatal("rejected hosted setup changed the profile")
		}
	}

	result := guided(t, path, map[string]string{"source": "groq", "model": "example", "key": keyEnv, "remote": "yes"})
	if result.Config.DefaultProviderAccount != "team" || result.Config.Model(gateway.DefaultName).Account != "team" || result.Config.Model("groq").KeyEnv != keyEnv {
		t.Fatal("hosted preset changed an account binding or ignored the selected key reference")
	}
}

type chatFixture func(http.ResponseWriter, *http.Request)

func (serve chatFixture) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		defer request.Body.Close()
	}

	out := httptest.NewRecorder()
	serve(out, request)
	return out.Result(), nil
}

func TestHostedChatContract(t *testing.T) {
	const classifier = "http://127.0.0.1:1/v1"
	const provider = "deepinfra/turbo"
	const usage = `{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}`
	const cached = `{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10,"cached_tokens":4}`
	const detailed = `{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":4}}`
	for _, preset := range []struct {
		id, model, keyEnv, endpoint string
		jsonUsage, streamUsage      string
		cost                        float64
	}{
		{
			"groq", "openai/gpt-oss-120b", "GROQ_API_KEY", "https://api.groq.com/openai/v1/chat/completions",
			`"usage":` + usage + `,"x_groq":{"usage":{"dram_cached_tokens":2}}`, `"usage":null,"x_groq":{"usage":` + usage + `}`, 0.000052,
		},
		{
			"together", "MiniMaxAI/MiniMax-M3.1-Flash", "TOGETHER_API_KEY", "https://api.together.ai/v1/chat/completions",
			`"usage":` + cached, `"usage":` + detailed, 0.000044,
		},
		{
			"fireworks", "accounts/fireworks/models/llama-v3p1-8b-instruct", "FIREWORKS_API_KEY", "https://api.fireworks.ai/inference/v1/chat/completions",
			`"usage":` + usage, `"usage":` + usage, 0.000052,
		},
		{
			"openrouter", "google/gemma-4-31b-it", "OPENROUTER_API_KEY", "https://openrouter.ai/api/v1/chat/completions",
			`"usage":` + usage, `"usage":` + usage, 0.000052,
		},
		{
			"xai", "grok-4", "XAI_API_KEY", "https://api.grok.com/v1/chat/completions",
			`"usage":` + detailed, `"usage":` + detailed, 0.000044,
		},
		{
			"deepseek", "deepseek-flash", "DEEPSEEK_API_KEY", "https://api.deepseek.com/chat/completions",
			`"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_cache_hit_tokens":4,"prompt_cache_miss_tokens":3}`, `"usage":` + detailed, 0.000044,
		},
		{
			"mistral", "mistral-small-latest", "MISTRAL_API_KEY", "https://api.mistral.ai/v1/chat/completions",
			`"usage":` + usage, `"usage":` + detailed, 0.000048,
		},
		{
			"azure", "Chat-Prod.2", "AZURE_OPENAI_API_KEY", "https://my-resource.services.ai.azure.com/openai/v1/chat/completions",
			`"usage":` + detailed, `"usage":` + detailed, 0.000044,
		},
		{
			"foundry", "DeepSeek-Prod", "FOUNDRY_API_KEY", "https://my-resource.services.ai.azure.com/openai/v1/chat/completions",
			`"usage":` + usage, `"usage":` + usage, 0.000052,
		},
		{
			"mantle", "openai.gpt-oss-120b", "AWS_BEARER_TOKEN_BEDROCK", "https://bedrock-mantle.us-east-1.api.aws/v1/chat/completions",
			`"usage":` + detailed, `"usage":` + detailed, 0.000044,
		},
		{
			"cerebras", "qwen-3.8-27b", "CEREBRAS_API_KEY", "https://api.cerebras.ai/v1/chat/completions",
			`"usage":` + usage, `"usage":` + usage, 0.000052,
		},
		{
			"nvidia", "deepseek-ai/deepseek-v4-flash", "NVIDIA_API_KEY", "https://integrate.api.nvidia.com/v1/chat/completions",
			`"usage":` + usage, `"usage":` + usage, 0.000052,
		},
		{
			"sambanova", "MiniMax-M3.1-Flash", "SAMBANOVA_API_KEY", "https://api.sambanova.ai/v1/chat/completions",
			`"usage":` + usage, `"usage":` + usage, 0.000052,
		},
	} {
		t.Run(preset.id, func(t *testing.T) {
			var calls atomic.Int32
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = chatFixture(func(out http.ResponseWriter, request *http.Request) {
				out.Header().Set("Content-Type", "application/json")
				if request.URL.String() == classifier+"/chat/completions" && request.Header.Get("Authorization") == "" && request.Header.Get("api-key") == "" {
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				calls.Add(1)
				var body struct {
					Model    string
					Messages []struct{ Role, Content string }
					Stream   bool
					Tools    json.RawMessage
					Provider map[string]any
					Options  json.RawMessage `json:"stream_options"`
					Limit    int             `json:"max_tokens"`
					Modern   int             `json:"max_completion_tokens"`
				}
				authorization, apiKey := "Bearer fixture-"+preset.id, ""
				if preset.id == "azure" || preset.id == "foundry" {
					authorization, apiKey = "", "fixture-"+preset.id
				}

				if request.Method != http.MethodPost || request.URL.String() != preset.endpoint || request.Header.Get("Content-Type") != "application/json" ||
					request.Header.Get("Authorization") != authorization || request.Header.Get("api-key") != apiKey || json.NewDecoder(request.Body).Decode(&body) != nil ||
					body.Model != preset.model || body.Tools != nil || len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "fixture" {
					t.Error("unexpected hosted Chat request")
					out.WriteHeader(http.StatusBadRequest)
					return
				}

				var pin map[string]any
				if preset.id == "openrouter" {
					pin = map[string]any{"only": []any{provider}, "allow_fallbacks": false}
				}

				if !reflect.DeepEqual(body.Provider, pin) {
					t.Errorf("unexpected provider routing fields: %+v", body.Provider)
				}

				if slices.Contains([]string{"mistral", "deepseek", "foundry", "nvidia", "sambanova"}, preset.id) {
					if body.Limit != 8 || body.Modern != 0 || preset.id == "mistral" && body.Options != nil {
						t.Error("unsupported token cap or streaming fields sent to provider")
					}
				} else if body.Modern != 8 || body.Limit != 0 {
					t.Error("unexpected cap translation on ordinary Chat request")
				}

				if body.Stream {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}]}`+"\n\n")
					io.WriteString(out, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],`+preset.streamUsage+"}\n\ndata: [DONE]\n\n")
					return
				}

				io.WriteString(out, `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],`+preset.jsonUsage+`}`)
			})

			t.Setenv(preset.keyEnv, "")
			config := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), map[string]string{
				"source": preset.id, "model": preset.model, "remote": "yes", "openrouter-provider": provider,
				"azure-host": "services.ai.azure.com", "azure-resource": "my-resource",
				"foundry-resource": "my-resource", "mantle-region": "us-east-1", "mantle-path": "/v1",
			}).Config
			config.Model("classifier").BaseURL = classifier
			config.Classification.Categories = map[string]gateway.Label{}
			config.Costs.Enabled = true
			probe := gateway.ModelProbe{Capability: "chat", Prompt: "fixture", OutputTokens: 8}
			if config.ProbeModel(t.Context(), preset.id, probe) == nil {
				t.Fatal("hosted model accepted a missing key")
			}

			t.Setenv(preset.keyEnv, "fixture-"+preset.id)
			config.AllowRemote = false
			if config.ProbeModel(t.Context(), preset.id, probe) == nil {
				t.Fatal("hosted model ignored disabled remote routing")
			}

			config.AllowRemote = true
			if config.Model(preset.id).HostedDeployment() {
				if _, err := config.DiscoverModels(t.Context(), preset.id); err == nil {
					t.Fatal("deployment allowed model discovery")
				}
			}

			for _, capability := range []string{"chat-tools", "responses"} {
				probe.Capability = capability
				if config.ProbeModel(t.Context(), preset.id, probe) == nil {
					t.Fatalf("unexpected %s support", capability)
				}
			}

			if calls.Load() != 0 {
				t.Fatal("setup or blocked probe contacted a hosted provider")
			}

			for _, priced := range []bool{false, true} {
				if priced {
					config.Costs.PerMillion = map[string]gateway.TokenRates{
						preset.id: {Input: new(2.0), CachedInput: new(1.0), Output: new(4.0)},
					}
				}

				handler, err := gateway.New(config)
				if err != nil {
					t.Fatal(err)
				}

				defer handler.Close()
				for _, stream := range []string{"false", "true"} {
					out := httptest.NewRecorder()
					body := strings.NewReader(`{"model":"llmgw","messages":[{"role":"user","content":"fixture"}],"max_completion_tokens":8,"stream":` + stream + `}`)
					request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", body)
					request.Header.Set("Content-Type", "application/json")
					handler.ServeHTTP(out, request)
					if out.Code != http.StatusOK || out.Header().Get(gateway.EndpointHeader) != preset.id ||
						!strings.Contains(out.Body.String(), `"content":"OK"`) || strings.Contains(out.Body.String(), "[DONE]") != (stream == "true") {
						t.Fatalf("unexpected hosted response: %d %s", out.Code, out.Body)
					}
				}

				costs := handler.Status().Costs
				if costs == nil || !slices.ContainsFunc(costs.Models, func(cost gateway.ModelCost) bool {
					if cost.Name != preset.id || cost.Calls != 2 || cost.Tokens != 20 || cost.MissingUsage != 0 {
						return false
					}

					if priced {
						return cost.UnpricedTokens == 0 && math.Abs(cost.Estimated-preset.cost) < 1e-12
					}

					return cost.UnpricedTokens == 20 && cost.Estimated == 0
				}) {
					t.Fatalf("unexpected hosted ledger (priced=%t): %+v", priced, costs)
				}
			}

			if calls.Load() != 4 {
				t.Fatalf("expected four hosted requests, got %d", calls.Load())
			}

			probe.Capability = "chat-stream"
			if err := config.ProbeModel(t.Context(), preset.id, probe); err != nil {
				t.Fatal(err)
			}

			if calls.Load() != 5 {
				t.Fatal("expected one streaming probe")
			}

			if !slices.Contains([]string{"openrouter", "azure", "foundry", "mantle", "cerebras", "nvidia", "sambanova"}, preset.id) {
				return
			}

			handler, err := gateway.New(config)
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			for _, field := range []string{`"provider":{"only":["other"]}`, `"models":["author/other"]`, `"plugins":[{"id":"web"}]`, `"data_sources":[{}]`} {
				out := httptest.NewRecorder()
				body := strings.NewReader(`{"model":"llmgw","messages":[{"role":"user","content":"fixture"}],` + field + `}`)
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", body)
				request.Header.Set("Content-Type", "application/json")
				handler.ServeHTTP(out, request)
				if out.Code != http.StatusBadRequest || calls.Load() != 5 {
					t.Fatalf("did not reject conflicting route %s before dispatch: %d", field, out.Code)
				}
			}

			for _, cost := range handler.Status().Costs.Models {
				if cost.Name == preset.id && cost.Calls != 0 {
					t.Fatal("local routing rejections counted as provider calls")
				}
			}
		})
	}
}

func TestAzureResponsesContract(t *testing.T) {
	testHostedResponses(t, "azure", "https://my-resource.openai.azure.com/openai/v1/responses", "api-key", "fixture-azure")
}

func TestMantleResponsesContract(t *testing.T) {
	testHostedResponses(t, "mantle", "https://bedrock-mantle.eu-west-1.api.aws/openai/v1/responses", "Authorization", "Bearer fixture-mantle")
}

func testHostedResponses(t *testing.T, source, endpoint, header, credential string) {
	t.Helper()
	const classifier = "http://127.0.0.1:1/v1"
	const reply = `{"id":"resp_fixture","object":"response","status":"completed","store":false,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":7,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,"total_tokens":10}}`
	t.Setenv("AZURE_OPENAI_API_KEY", "fixture-azure")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "fixture-mantle")
	for _, mode := range []string{"responses", "both"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = chatFixture(func(out http.ResponseWriter, request *http.Request) {
				out.Header().Set("Content-Type", "application/json")
				if request.URL.String() == classifier+"/chat/completions" && request.Header.Get("api-key") == "" && request.Header.Get("Authorization") == "" {
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				calls.Add(1)
				var body map[string]json.RawMessage
				if request.Method != http.MethodPost || request.URL.String() != endpoint || request.Header.Get(header) != credential ||
					request.Header.Get("Authorization") != "" && request.Header.Get("api-key") != "" || json.NewDecoder(request.Body).Decode(&body) != nil ||
					string(body["model"]) != `"Text-Prod"` || string(body["store"]) != "false" || string(body["max_output_tokens"]) != "32" ||
					string(body["input"]) != `"fixture"` || body["previous_response_id"] != nil || body["tools"] != nil {
					t.Error("unexpected hosted Responses request")
					out.WriteHeader(http.StatusBadRequest)
					return
				}

				if string(body["stream"]) == "true" {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
					io.WriteString(out, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":"+reply+"}\n\n")
					return
				}

				io.WriteString(out, reply)
			})

			config := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), map[string]string{
				"source": source, "azure-host": "openai.azure.com", "azure-resource": "my-resource", source + "-apis": mode,
				"mantle-region": "eu-west-1", "mantle-path": "/openai/v1",
				"model": "Text-Prod", "remote": "yes",
			}).Config
			model := config.Model(source)
			if model == nil || !slices.Contains(model.APIs, gateway.ResponsesAPI) || slices.Contains(model.APIs, gateway.ChatAPI) != (mode == "both") ||
				model.DisableChatTools != (mode == "both") || model.Capacity != 1 {
				t.Fatalf("unexpected hosted API selection: %+v", model)
			}

			config.Model("classifier").BaseURL = classifier
			config.Classification.Categories = map[string]gateway.Label{}
			config.Costs.Enabled = true
			config.Costs.PerMillion = map[string]gateway.TokenRates{source: {Input: new(2.0), CachedInput: new(1.0), Output: new(4.0)}}
			model.MaxOutputTokens = 32
			for _, capability := range []string{"responses", "responses-stream", "responses-tools", "responses-structured"} {
				probe := gateway.ModelProbe{Capability: capability, Prompt: "fixture", OutputTokens: 64}
				allowed := capability == "responses" || capability == "responses-stream"
				if err := config.ProbeModel(t.Context(), source, probe); (err == nil) != allowed {
					t.Fatalf("unexpected %s probe result: %v", capability, err)
				}
			}

			handler, err := gateway.New(config)
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			call := func(fields string) *httptest.ResponseRecorder {
				out := httptest.NewRecorder()
				body := strings.NewReader(`{"model":"llmgw","input":"fixture","max_output_tokens":64,` + fields + `}`)
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", body)
				request.Header.Set("Content-Type", "application/json")
				handler.ServeHTTP(out, request)
				return out
			}
			for _, stream := range []string{"false", "true"} {
				out := call(`"stream":` + stream)
				if out.Code != http.StatusOK || out.Header().Get(gateway.EndpointHeader) != source || !strings.Contains(out.Body.String(), `"text":"OK"`) ||
					strings.Contains(out.Body.String(), "response.completed") != (stream == "true") {
					t.Fatalf("unexpected hosted Responses reply: %d %s", out.Code, out.Body)
				}
			}

			for _, field := range []string{`"store":true`, `"previous_response_id":"remote"`, `"background":true`, `"conversation":"remote"`} {
				if out := call(field); out.Code != http.StatusBadRequest {
					t.Fatalf("expected local rejection for %s: %d %s", field, out.Code, out.Body)
				}
			}

			if calls.Load() != 4 || !slices.ContainsFunc(handler.Status().Costs.Models, func(cost gateway.ModelCost) bool {
				return cost.Name == source && cost.Calls == 2 && cost.Tokens == 20 && cost.MissingUsage == 0 && math.Abs(cost.Estimated-0.000044) < 1e-12
			}) {
				t.Fatalf("unexpected hosted dispatches or billing: %d %+v", calls.Load(), handler.Status().Costs)
			}
		})
	}
}

func TestPinnedChatApproval(t *testing.T) {
	for _, source := range []string{"mantle", "foundry", "cerebras", "nvidia", "sambanova"} {
		t.Run(source, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile.yaml")
			answers := map[string]string{
				"source": source, "model": "exact-name", "remote": "yes", "foundry-resource": "example",
				"mantle-region": "us-west-2", "mantle-path": "/v1", "key": "MY_PROVIDER_KEY",
			}
			result := guided(t, path, answers)
			model := result.Config.Model(source)
			if model == nil || !model.Remote || model.KeyEnv != "MY_PROVIDER_KEY" || !model.DisableChatTools || !slices.Equal(model.APIs, []string{gateway.ChatAPI}) {
				t.Fatalf("unexpected pinned model: %+v", model)
			}

			data, err := json.Marshal([]gateway.Model{*model})
			if err != nil {
				t.Fatal(err)
			}

			answers["file"], answers["remote"] = string(data), ""
			for _, action := range []string{source, "import"} {
				answers["source"] = action
				asked := false
				_, err := Run(t.Context(), Options{
					Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
					Ask: func(prompt Prompt) (string, error) {
						if prompt.ID == "remote" {
							asked = true
							if prompt.Default != "no" || len(prompt.Destinations) != 1 || prompt.Destinations[0].Endpoint != model.BaseURL ||
								!strings.Contains(prompt.Destinations[0].Name, model.Model) {
								t.Fatalf("unexpected consent prompt: %+v", prompt)
							}
						}

						return answers[prompt.ID], nil
					},
				})
				if !asked || !errors.Is(err, ErrCanceled) {
					t.Fatalf("expected fresh approval on %s: %v", action, err)
				}
			}
		})
	}
}

func TestBedrockSetup(t *testing.T) {
	const base = "https://bedrock-runtime.us-east-1.amazonaws.com"
	const modelID = "us.anthropic.claude-3-5-sonnet-20240620-v1:0"
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	path := filepath.Join(t.TempDir(), "profile.json")
	result := guided(t, path, map[string]string{
		"source": "bedrock", "bedrock-region": "us-east-1", "model": modelID, "bedrock-apis": "both", "remote": "yes", "format": "json",
	})
	model := result.Config.Model("bedrock")
	if model == nil || model.BaseURL != base || model.Protocol != gateway.BedrockConverse || model.Model != modelID || !model.Remote ||
		!result.Config.AllowRemote || !model.DisableChatTools || model.KeyEnv != "AWS_BEARER_TOKEN_BEDROCK" || !slices.Contains(result.MissingEnvs, model.KeyEnv) ||
		!slices.Equal(model.APIs, []string{gateway.ChatAPI, gateway.ResponsesAPI}) {
		t.Fatalf("unexpected Bedrock profile: %+v", model)
	}

	data, err := json.Marshal([]gateway.Model{*model})
	if err != nil {
		t.Fatal(err)
	}

	for _, source := range []string{"bedrock", "import"} {
		answers := map[string]string{"source": source, "bedrock-region": "us-east-1", "model": modelID, "bedrock-apis": "both", "file": string(data)}
		asked := false
		_, err := Run(t.Context(), Options{
			Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
			Ask: func(prompt Prompt) (string, error) {
				if prompt.ID == "remote" {
					asked = true
					if prompt.Default != "no" || len(prompt.Destinations) != 1 || prompt.Destinations[0].Endpoint != base ||
						!strings.Contains(prompt.Destinations[0].Name, modelID) || !strings.Contains(prompt.Destinations[0].Name, "AWS may route across regions") {
						t.Fatalf("missing geographic profile warning: %+v", prompt)
					}
				}

				return answers[prompt.ID], nil
			},
		})
		if !asked || !errors.Is(err, ErrCanceled) {
			t.Fatalf("expected fresh Bedrock approval for %s: %v", source, err)
		}
	}
}

func TestBedrockContract(t *testing.T) {
	const classifier = "http://127.0.0.1:1/v1"
	const modelID = "amazon.nova-lite-v1:0"
	const endpoint = "https://bedrock-runtime.eu-west-1.amazonaws.com/model/" + modelID + "/converse"
	const usage = `{"inputTokens":7,"outputTokens":3,"totalTokens":10}`
	var calls atomic.Int32
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = chatFixture(func(out http.ResponseWriter, request *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		if request.URL.String() == classifier+"/chat/completions" && request.Header.Get("Authorization") == "" {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		calls.Add(1)
		data, err := io.ReadAll(request.Body)
		stream := request.URL.String() == endpoint+"-stream"
		if err != nil || request.Method != http.MethodPost || !stream && request.URL.String() != endpoint ||
			request.Header.Get("Authorization") != "Bearer fixture-bedrock" || request.Header.Get("api-key") != "" ||
			string(data) != `{"inferenceConfig":{"maxTokens":16},"messages":[{"content":[{"text":"fixture"}],"role":"user"}]}` {
			t.Errorf("unexpected native Bedrock request: %s %s", request.URL, data)
			out.WriteHeader(http.StatusBadRequest)
			return
		}

		if !stream {
			io.WriteString(out, `{"output":{"message":{"role":"assistant","content":[{"text":"OK"}]}},"stopReason":"end_turn","usage":`+usage+`}`)
			return
		}

		out.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		encoder := eventstream.NewEncoder()
		for _, event := range []struct{ kind, body string }{
			{"messageStart", `{"role":"assistant"}`}, {"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"OK"}}`},
			{"contentBlockStop", `{"contentBlockIndex":0}`}, {"messageStop", `{"stopReason":"end_turn"}`}, {"metadata", `{"usage":` + usage + `}`},
		} {
			frame := eventstream.Message{Payload: []byte(event.body)}
			frame.Headers.Set(":message-type", eventstream.StringValue("event"))
			frame.Headers.Set(":event-type", eventstream.StringValue(event.kind))
			if err := encoder.Encode(out, frame); err != nil {
				t.Error(err)
			}
		}
	})

	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	config := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), map[string]string{
		"source": "bedrock", "bedrock-region": "eu-west-1", "bedrock-apis": "both", "model": modelID, "remote": "yes",
	}).Config
	config.Model("classifier").BaseURL = classifier
	config.Classification.Categories = map[string]gateway.Label{}
	testNativeTextContract(t, config, "bedrock", &calls)
}

func TestVertexSetup(t *testing.T) {
	const base = "https://aiplatform.googleapis.com/v1/projects/test-project/locations/global/publishers/google"
	const modelID = "gemini-2.5-flash"
	t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "")
	path := filepath.Join(t.TempDir(), "profile.json")
	answers := map[string]string{
		"source": "vertex", "vertex-project": "test-project", "vertex-location": "global", "model": modelID,
		"vertex-apis": "responses", "remote": "yes", "format": "json",
	}
	result := guided(t, path, answers)
	model := result.Config.Model("vertex")
	if model == nil || model.BaseURL != base || model.Protocol != gateway.VertexGenerateContent || model.Model != modelID || !model.Remote ||
		!result.Config.AllowRemote || model.DisableChatTools || model.KeyEnv != "GOOGLE_OAUTH_ACCESS_TOKEN" || !slices.Contains(result.MissingEnvs, model.KeyEnv) ||
		!slices.Equal(model.APIs, []string{gateway.ResponsesAPI}) || model.Capacity != 1 {
		t.Fatalf("unexpected Vertex profile: %+v", model)
	}

	data, err := json.Marshal([]gateway.Model{*model})
	if err != nil {
		t.Fatal(err)
	}

	delete(answers, "remote")
	answers["file"] = string(data)
	for _, source := range []string{"vertex", "import"} {
		answers["source"] = source
		asked := false
		_, err := Run(t.Context(), Options{
			Path: path, Authorize: func(gateway.Config, []byte) error { return nil },
			Ask: func(prompt Prompt) (string, error) {
				if prompt.ID == "remote" {
					asked = true
					if prompt.Default != "no" || len(prompt.Destinations) != 1 || prompt.Destinations[0].Endpoint != base ||
						prompt.Destinations[0].Name != "vertex (model: gemini-2.5-flash; APIs: responses) - Global: Google may route worldwide" {
						t.Fatalf("missing global routing warning: %+v", prompt)
					}
				}

				return answers[prompt.ID], nil
			},
		})
		if !asked || !errors.Is(err, ErrCanceled) {
			t.Fatalf("expected fresh Vertex approval for %s: %v", source, err)
		}
	}

	model.ContextTokens = 1024
	if err := result.Config.Validate(); err == nil || !strings.Contains(err.Error(), "local token_counter") {
		t.Fatalf("expected local counter requirement: %v", err)
	}
}

func TestVertexContract(t *testing.T) {
	const classifier = "http://127.0.0.1:1/v1"
	const modelID = "gemini-2.5-flash"
	const reply = `{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2,"thoughtsTokenCount":1,"totalTokenCount":10}}`
	for location, host := range map[string]string{"europe-west4": "europe-west4-aiplatform.googleapis.com", "global": "aiplatform.googleapis.com"} {
		t.Run(location, func(t *testing.T) {
			endpoint := "https://" + host + "/v1/projects/test-project/locations/" + location + "/publishers/google/models/" + modelID
			var calls atomic.Int32
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = chatFixture(func(out http.ResponseWriter, request *http.Request) {
				out.Header().Set("Content-Type", "application/json")
				if request.URL.String() == classifier+"/chat/completions" && request.Header.Get("Authorization") == "" {
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				calls.Add(1)
				data, err := io.ReadAll(request.Body)
				stream := request.URL.String() == endpoint+":streamGenerateContent?alt=sse"
				if err != nil || request.Method != http.MethodPost || !stream && request.URL.String() != endpoint+":generateContent" ||
					request.Header.Get("Authorization") != "Bearer fixture-vertex" || request.Header.Get("X-Goog-Api-Key") != "" ||
					string(data) != `{"contents":[{"role":"user","parts":[{"text":"fixture"}]}],"generationConfig":{"maxOutputTokens":16}}` {
					t.Errorf("unexpected native Vertex request: %s %s", request.URL, data)
					out.WriteHeader(http.StatusBadRequest)
					return
				}

				if stream {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, "data: "+reply+"\n\n")
					return
				}

				io.WriteString(out, reply)
			})

			t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "")
			config := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), map[string]string{
				"source": "vertex", "vertex-project": "test-project", "vertex-location": location, "vertex-apis": "both", "model": modelID, "remote": "yes",
			}).Config
			config.Model("classifier").BaseURL = classifier
			config.Classification.Categories = map[string]gateway.Label{}
			testNativeTextContract(t, config, "vertex", &calls)
		})
	}
}

func testNativeTextContract(t *testing.T, config gateway.Config, name string, calls *atomic.Int32) {
	t.Helper()
	model := config.Model(name)
	model.MaxOutputTokens = 16
	config.Costs.Enabled = true
	probe := gateway.ModelProbe{Capability: "chat", Prompt: "fixture", OutputTokens: 32}
	if config.ProbeModel(t.Context(), name, probe) == nil {
		t.Fatalf("%s accepted a missing credential", name)
	}

	t.Setenv(model.KeyEnv, "fixture-"+name)
	if _, err := config.DiscoverModels(t.Context(), name); err == nil {
		t.Fatalf("%s allowed discovery", name)
	}

	for _, capability := range []string{"chat-stream", "responses-stream", "chat-tools", "responses-tools", "responses-structured"} {
		probe.Capability = capability
		if err := config.ProbeModel(t.Context(), name, probe); (err == nil) != strings.HasSuffix(capability, "-stream") {
			t.Fatalf("unexpected %s probe: %v", capability, err)
		}
	}

	for _, priced := range []bool{false, true} {
		if priced {
			config.Costs.PerMillion = map[string]gateway.TokenRates{name: {Input: new(2.0), Output: new(4.0)}}
		}

		handler, err := gateway.New(config)
		if err != nil {
			t.Fatal(err)
		}

		defer handler.Close()
		for _, field := range []string{`"store":true`, `"previous_response_id":"remote"`, `"cachedContent":"cloud"`, `"top_p":2`} {
			body := strings.NewReader(`{"model":"llmgw","input":"fixture",` + field + `}`)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", body)
			request.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, request)
			if out.Code != http.StatusBadRequest {
				t.Fatalf("expected local refusal of %s, got %d %s", field, out.Code, out.Body)
			}
		}

		for api, fields := range map[string]string{
			gateway.ChatAPI:      `"messages":[{"role":"user","content":"fixture"}],"max_completion_tokens":32`,
			gateway.ResponsesAPI: `"input":"fixture","max_output_tokens":32`,
		} {
			for _, stream := range []string{"true", "false"} {
				body := strings.NewReader(`{"model":"llmgw",` + fields + `,"stream":` + stream + `}`)
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/"+api, body)
				request.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, request)
				if out.Code != 200 || out.Header().Get(gateway.EndpointHeader) != name || !strings.Contains(out.Body.String(), `"OK"`) ||
					strings.Contains(out.Body.String(), "[DONE]") != (stream == "true" && api == gateway.ChatAPI) ||
					strings.Contains(out.Body.String(), "response.completed") != (stream == "true" && api == gateway.ResponsesAPI) {
					t.Fatalf("unexpected %s reply: %d %s", api, out.Code, out.Body)
				}
			}
		}

		if !slices.ContainsFunc(handler.Status().Costs.Models, func(cost gateway.ModelCost) bool {
			if cost.Name != name || cost.Calls != 4 || cost.Tokens != 40 || cost.MissingUsage != 0 {
				return false
			}

			if priced {
				return cost.UnpricedTokens == 0 && math.Abs(cost.Estimated-0.000104) < 1e-12
			}

			return cost.UnpricedTokens == 40 && cost.Estimated == 0
		}) {
			t.Fatalf("unexpected %s ledger: %+v", name, handler.Status().Costs)
		}
	}

	if calls.Load() != 10 {
		t.Fatalf("expected two probes and eight generation calls, got %d", calls.Load())
	}
}

func TestNativeOllamaChat(t *testing.T) {
	const name = "ollama-native"
	const modelID = "local/qwen:4b"
	const base = "http://127.0.0.1:11434"
	var calls atomic.Int32
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = chatFixture(func(out http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "" || request.Header.Get("api-key") != "" {
			t.Error("unexpected credentials")
		}

		out.Header().Set("Content-Type", "application/json")
		if request.URL.String() == base+"/v1/chat/completions" {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		calls.Add(1)
		var body struct {
			Model    string
			Stream   *bool
			Messages []struct{ Role, Content string }
			Options  map[string]any
		}
		decoder := json.NewDecoder(request.Body)
		decoder.DisallowUnknownFields()
		if request.Method != http.MethodPost || request.URL.String() != base+"/api/chat" || decoder.Decode(&body) != nil ||
			body.Model != modelID || body.Stream == nil || len(body.Messages) != 1 || body.Messages[0].Role != "user" ||
			body.Messages[0].Content != "fixture" || body.Options["num_predict"] != 8.0 {
			t.Error("unexpected native Ollama request")
			out.WriteHeader(http.StatusBadRequest)
			return
		}

		const terminal = `"done":true,"done_reason":"stop","prompt_eval_count":7,"eval_count":3}`
		if *body.Stream {
			out.Header().Set("Content-Type", "application/x-ndjson")
			io.WriteString(out, `{"message":{"role":"assistant","content":"OK","thinking":"hidden"},"done":false}`+"\n")
			io.WriteString(out, `{"message":{"role":"assistant","content":""},`+terminal+"\n")
			return
		}

		io.WriteString(out, `{"message":{"role":"assistant","content":"OK","thinking":"hidden"},`+terminal)
	})

	result := guided(t, filepath.Join(t.TempDir(), "native.yaml"), map[string]string{
		"source": name, "model": modelID, "key": "UNUSED_API_KEY",
	})
	config := result.Config
	model := config.Model(name)
	if model == nil || model.Remote || config.AllowRemote || model.Protocol != gateway.OllamaChat || model.KeyEnv != "" || model.BaseURL != base {
		t.Fatalf("unexpected native registration: %+v", model)
	}

	model.MaxOutputTokens = 8
	config.Costs.Enabled = true
	config.Classification.Categories = map[string]gateway.Label{}
	if _, err := config.DiscoverModels(t.Context(), name); err == nil || calls.Load() != 0 {
		t.Fatal("setup or discovery contacted Ollama")
	}

	for _, capability := range []string{"chat", "chat-stream", "chat-tools", "responses"} {
		probe := gateway.ModelProbe{Capability: capability, Prompt: "fixture", OutputTokens: 16}
		allowed := capability == "chat" || capability == "chat-stream"
		if err := config.ProbeModel(t.Context(), name, probe); (err == nil) != allowed {
			t.Fatalf("unexpected %s probe result: %v", capability, err)
		}
	}

	handler, err := gateway.New(config)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	for _, stream := range []string{"false", "true"} {
		out := httptest.NewRecorder()
		body := strings.NewReader(`{"model":"llmgw","messages":[{"role":"user","content":"fixture"}],"max_tokens":32,"stream":` + stream + `}`)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", body)
		request.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(out, request)
		if out.Code != http.StatusOK || out.Header().Get(gateway.EndpointHeader) != name || !strings.Contains(out.Body.String(), `"content":"OK"`) ||
			strings.Contains(out.Body.String(), "hidden") || strings.Contains(out.Body.String(), "[DONE]") != (stream == "true") {
			t.Fatalf("unexpected Ollama response: %d %s", out.Code, out.Body)
		}
	}

	if calls.Load() != 4 || !slices.ContainsFunc(handler.Status().Costs.Models, func(cost gateway.ModelCost) bool {
		return cost.Name == name && cost.Calls == 2 && cost.Tokens == 20 && cost.UnpricedTokens == 20 && cost.MissingUsage == 0
	}) {
		t.Fatalf("unexpected Ollama dispatches or billing: %d %+v", calls.Load(), handler.Status().Costs)
	}
}

func TestLocalChatSetup(t *testing.T) {
	for _, preset := range []struct{ id, port string }{
		{"lmstudio", "1234"}, {"llamacpp", "9931"}, {"vllm", "8000"}, {"sglang", "30000"},
	} {
		t.Run(preset.id, func(t *testing.T) {
			for _, format := range []string{"json", "yaml"} {
				path := filepath.Join(t.TempDir(), "profile."+format)
				result := guided(t, path, map[string]string{"source": preset.id, "model": "local/example", "format": format})
				model := result.Config.Model(preset.id)
				if model == nil || model.Model != "local/example" || model.BaseURL != "http://127.0.0.1:"+preset.port+"/v1" ||
					model.Remote || result.Config.AllowRemote || model.Vision || model.KeyEnv != "" || model.Account != "" || model.Protocol != "" ||
					model.Capacity != 1 || !model.DisableChatTools || !slices.Equal(model.APIs, []string{gateway.ChatAPI}) {
					t.Fatalf("unexpected local Chat model: %+v", model)
				}
			}
		})
	}
}

func TestLocalChatContract(t *testing.T) {
	const key = "LLMGW_LOCAL_CHAT_FIXTURE_KEY"
	t.Setenv(key, "synthetic-chat-token")
	classifier := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected classifier request")
		}

		out.Header().Set("Content-Type", "application/json")
		io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
	}))
	defer classifier.Close()

	for _, preset := range []struct{ source, model, keyEnv string }{
		{"lmstudio", "gpt-4.1-mini", ""}, {"llamacpp", "example.gguf", key},
		{"vllm", "org/model-instruct", key}, {"sglang", "served-alias", ""},
	} {
		t.Run(preset.source, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				var body struct {
					Model    string
					Messages []struct{ Role, Content string }
					Stream   bool
					Tools    json.RawMessage
				}
				authorization := ""
				if preset.keyEnv != "" {
					authorization = "Bearer synthetic-chat-token"
				}

				if req.Method != "POST" || req.URL.RequestURI() != "/v1/chat/completions" || req.Header.Get("Authorization") != authorization ||
					json.NewDecoder(req.Body).Decode(&body) != nil || body.Model != preset.model || body.Tools != nil ||
					len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "fixture" {
					t.Error("unexpected local Chat request")
					out.WriteHeader(http.StatusBadRequest)
					return
				}

				if body.Stream {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}]}`+"\n\n")
					io.WriteString(out, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}

				out.Header().Set("Content-Type", "application/json")
				io.WriteString(out, `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			}))
			defer server.Close()
			result := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), map[string]string{
				"source": preset.source, "model": preset.model, "url": server.URL + "/v1", "key": preset.keyEnv,
			})
			if calls.Load() != 0 {
				t.Fatal("setup contacted the local server")
			}

			config := result.Config
			config.Model("classifier").BaseURL = classifier.URL + "/v1"
			config.Classification.Categories = map[string]gateway.Label{}
			config.Costs.Enabled = true
			handler, err := gateway.New(config)
			if err != nil {
				t.Fatal(err)
			}

			defer handler.Close()
			out := httptest.NewRecorder()
			body := strings.NewReader(`{"model":"llmgw","messages":[{"role":"user","content":"fixture"}]}`)
			request := httptest.NewRequestWithContext(t.Context(), "POST", "/v1/chat/completions", body)
			request.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(out, request)
			if out.Code != http.StatusOK || out.Header().Get(gateway.EndpointHeader) != preset.source || !strings.Contains(out.Body.String(), `"content":"OK"`) {
				t.Fatalf("unexpected Chat route: %d %s %s", out.Code, out.Header().Get(gateway.EndpointHeader), out.Body)
			}

			costs := handler.Status().Costs
			if costs == nil || !slices.ContainsFunc(costs.Models, func(cost gateway.ModelCost) bool {
				return cost.Name == preset.source && cost.Calls == 1 && cost.Tokens == 2 && cost.UnpricedTokens == 2 && cost.Estimated == 0
			}) {
				t.Fatalf("expected two unpriced local tokens: %+v", costs)
			}

			for _, capability := range []string{"chat-stream", "chat-tools", "responses"} {
				probe := gateway.ModelProbe{Capability: capability, OutputTokens: 8, Prompt: "fixture"}
				err := config.ProbeModel(t.Context(), preset.source, probe)
				if (err == nil) != (capability == "chat-stream") {
					t.Fatalf("%s: unexpected probe result: %v", capability, err)
				}
			}

			if calls.Load() != 2 {
				t.Fatalf("expected only the two selected Chat requests, got %d", calls.Load())
			}
		})
	}
}

func TestLocalChatEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	guided(t, path, map[string]string{"source": "openai", "remote": "yes"})
	answers := map[string]string{
		"mode": "full", "source": "vllm", "name": "openai", "model": "org/instruct", "remote": "no",
		"limits": `{"capacity":2,"max_output_tokens":128}`,
	}
	result := guided(t, path, answers)
	model := result.Config.Model("openai")
	if model == nil || model.Remote || model.BaseURL != "http://127.0.0.1:8000/v1" || model.KeyEnv != "" || model.Model != "org/instruct" ||
		model.Vision || !model.DisableChatTools || !slices.Equal(model.APIs, []string{gateway.ChatAPI}) || model.Capacity != 2 || model.MaxOutputTokens != 128 {
		t.Fatalf("unexpected replacement registration: %+v", model)
	}

	delete(answers, "limits")
	delete(answers, "mode")
	edited := guided(t, path, answers)
	if current := edited.Config.Model("openai"); current == nil || current.Capacity != 2 || current.MaxOutputTokens != 128 {
		t.Fatal("editing the same local worker lost explicit limits")
	}
}

func TestLocalChatLimits(t *testing.T) {
	for _, overrides := range []map[string]string{
		{"url": "http://localhost:1234/v1"}, {"url": "https://external.invalid/v1"}, {"url": "http://0.0.0.0:8088/v1"},
		{"url": "http://127.0.0.1:1234/api"}, {"url": "http://127.0.0.1:1234/v1?"}, {"url": "http://127.0.0.1:1234/v1#"},
		{"url": "http://user@127.0.0.1:1234/v1"}, {"url": "http://127.0.0.1:8080/v1"}, {"url": "http://127.0.0.1:08080/v1"},
		{"url": gateway.OllamaURL}, {"url": "http://127.0.0.1/v1"}, {"model": " "}, {"model": "test:cloud"}, {"key": "not-a-name"},
		{"name": "classifier"}, {"mode": "full", "limits": `{"apis":["responses"]}`},
		{"mode": "full", "limits": `{"key_env":"OTHER_KEY"}`}, {"mode": "full", "limits": `{"disable_chat_tools":false}`},
		{"mode": "full", "limits": `{"base_url":"https://external.invalid/v1","remote":true}`},
		{"mode": "full", "advanced": "yes", "runtime": `{"ollama_port":1234}`},
	} {
		answers := map[string]string{"source": "lmstudio", "model": "local-example", "confirm": "yes"}
		for name, value := range overrides {
			answers[name] = value
		}

		path := filepath.Join(t.TempDir(), "local.yaml")
		_, err := Run(t.Context(), Options{Path: path, Ask: func(prompt Prompt) (string, error) { return answers[prompt.ID], nil }})
		if err == nil {
			t.Fatalf("accepted incompatible local preset: %+v", overrides)
		}

		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("invalid preset wrote a profile")
		}
	}

	result := guided(t, filepath.Join(t.TempDir(), "local.yaml"), map[string]string{
		"mode": "full", "source": "sglang", "name": "chat", "model": "local-id", "url": "http://[::1]:30001/v1", "key": "LOCAL_CHAT_KEY",
	})
	model := result.Config.Model("chat")
	if model == nil || model.Model != "local-id" || model.KeyEnv != "LOCAL_CHAT_KEY" || model.BaseURL != "http://[::1]:30001/v1" || model.Remote || !model.DisableChatTools {
		t.Fatalf("unexpected custom local server: %+v", model)
	}
}

func TestAnthropicSetup(t *testing.T) {
	const catalog = `{"providers":{
		"native":{"baseUrl":"https://example.com","api":"anthropic-messages","apiKey":"literal-fixture-value","models":[
			{"id":"test","input":["text","image"],"maxTokens":128,"contextWindow":8192,"cost":{"input":1,"cacheRead":0.25,"cacheWrite":2}},
			{"id":"ordinary","api":"openai-completions"}]},
		"second":{"baseUrl":"https://example.org/v1","apiKey":{"source":"env","id":"SECOND_KEY"},"models":[{"id":"test","api":"anthropic-messages"}]}}}`
	for _, extension := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "profile"+extension)
		result := guided(t, path, map[string]string{
			"source": "import", "file": catalog, "provider-key-native": "FIXTURE_KEY", "remote": "yes", "format": extension[1:],
		})
		model := result.Config.Model("native/test")
		if model == nil || model.Protocol != gateway.AnthropicMessages || !model.Remote || !model.Vision || model.KeyEnv != "FIXTURE_KEY" ||
			!slices.Equal(model.APIs, []string{gateway.ChatAPI, gateway.ResponsesAPI}) || model.MaxOutputTokens != 128 {
			t.Fatalf("lost imported model: %+v", model)
		}

		rates := result.Config.Costs.PerMillion[model.Name]
		if rates.CachedInput == nil || *rates.CachedInput != 0.25 || rates.CacheWrite5m == nil || *rates.CacheWrite5m != 2 || rates.CacheWrite1h != nil {
			t.Fatalf("bad cache rates: %+v", rates)
		}

		second, ordinary := result.Config.Model("second/test"), result.Config.Model("native/ordinary")
		if ordinary == nil || ordinary.Protocol != "" || second == nil || second.KeyEnv != "SECOND_KEY" || second.Protocol != gateway.AnthropicMessages {
			t.Fatal("lost per-model API or environment reference")
		}

		data, err := os.ReadFile(result.Destination)
		if err != nil {
			t.Fatal(err)
		}

		if filepath.Ext(result.Destination) != extension || bytes.Contains(data, []byte("literal-fixture-value")) {
			t.Fatal("wrong profile format or literal credentials persisted")
		}
	}

	result := guided(t, filepath.Join(t.TempDir(), "profile.yaml"), map[string]string{"source": "anthropic", "model": "fixture", "remote": "yes"})
	model := result.Config.Model("anthropic")
	if model == nil || model.Protocol != gateway.AnthropicMessages || model.KeyEnv != "ANTHROPIC_API_KEY" || model.Model != "fixture" {
		t.Fatal("guided native provider settings missing")
	}
}

func TestGeminiSetup(t *testing.T) {
	const catalog = `{"providers":{
		"google":{"baseUrl":"https://generativelanguage.googleapis.com/v1beta","api":"google-generative-ai","apiKey":"${TEAM_KEY}","models":[
			{"id":"fixture","input":["text","image"],"contextWindow":8192,"maxTokens":128,"cost":{"cacheRead":0.25}},
			{"id":"other","api":"openai-responses"}]},
		"proxy":{"baseUrl":"https://proxy.example.com","apiKey":"literal-fixture-key","models":[{"id":"flash","api":"google-generative-ai"}]}}}`
	for _, format := range []string{"yaml", "json"} {
		path := filepath.Join(t.TempDir(), "guided."+format)
		result := guided(t, path, map[string]string{"source": "gemini", "model": "fixture", "remote": "yes", "format": format})
		model := result.Config.Model("gemini")
		if model == nil || model.Model != "fixture" || model.Protocol != gateway.GeminiGenerateContent || model.KeyEnv != "GEMINI_API_KEY" || model.BaseURL != "https://generativelanguage.googleapis.com/v1beta" || !model.Vision || !model.Remote || !result.Config.AllowRemote {
			t.Fatalf("missing guided Gemini settings: %+v", model)
		}

		result = guided(t, filepath.Join(t.TempDir(), "catalog."+format), map[string]string{
			"source": "import", "file": catalog, "provider-key-proxy": "PROXY_KEY", "remote": "yes", "format": format,
		})
		model = result.Config.Model("google/fixture")
		if model == nil || model.Protocol != gateway.GeminiGenerateContent || model.KeyEnv != "TEAM_KEY" || !model.Vision || model.ContextTokens != 8192 || model.MaxOutputTokens != 128 || !slices.Equal(model.APIs, []string{gateway.ChatAPI, gateway.ResponsesAPI}) {
			t.Fatalf("lost native model settings: %+v", model)
		}

		rates := result.Config.Costs.PerMillion[model.Name]
		if rates.CachedInput == nil || *rates.CachedInput != 0.25 || rates.CacheWrite5m != nil || rates.CacheWrite1h != nil {
			t.Fatal("invalid Gemini cache pricing")
		}

		proxy, other := result.Config.Model("proxy/flash"), result.Config.Model("google/other")
		if proxy == nil || proxy.KeyEnv != "PROXY_KEY" || proxy.Protocol != gateway.GeminiGenerateContent || other == nil || other.Protocol != "" || !slices.Equal(other.APIs, []string{gateway.ResponsesAPI}) {
			t.Fatal("lost model-specific protocol or environment reference")
		}

		data, err := os.ReadFile(result.Destination)
		if err != nil || filepath.Ext(result.Destination) != "."+format || bytes.Contains(data, []byte("literal-fixture-key")) {
			t.Fatal("wrong format or literal credential persisted")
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
