package console

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/heucuva/llmgw/internal/workflow/setup"
)

const testHost = "127.0.0.1:8081"

func TestConsoleEntryAlias(t *testing.T) {
	const persistent = "localhost:8081"
	login := adminauth.NewLogin(adminauth.Config{Mode: adminauth.Vault}, nil, persistent, 4096)
	for _, test := range []struct {
		host, alias string
		login       *adminauth.Login
	}{
		{persistent, testHost, login},
		{"127.0.0.1:49152", "localhost:49152", nil},
	} {
		console, _ := NewManager(test.host, "", gateway.DefaultConfig(), time.ParseDuration, test.login)
		req := httptest.NewRequest("GET", "http://"+test.alias+"/", nil)
		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		location := out.Header().Get("Location")
		if out.Code != http.StatusTemporaryRedirect || location != "http://"+test.host+"/" {
			t.Fatalf("opening %s returned %d, location %q",
				test.alias,
				out.Code,
				location)
		}

		out = httptest.NewRecorder()
		console.ServeHTTP(out, httptest.NewRequest("GET", location, nil))
		if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `id="login"`) {
			t.Fatalf("%s did not reach the console sign-in page", test.alias)
		}
	}

	console, _ := NewManager(persistent, "", gateway.DefaultConfig(), time.ParseDuration, login)
	for _, test := range []struct {
		method, address, origin, site string
	}{
		{"GET", "127.0.0.1:8082/", "", ""},
		{"GET", "example.org:8081/", "", ""},
		{"GET", testHost + "/", "https://example.org", ""},
		{"GET", testHost + "/", "", "cross-site"},
		{"POST", testHost + "/", "", ""},
		{"GET", testHost + "/auth/callback", "", ""},
		{"GET", testHost + "/api/status", "", ""},
		{"GET", persistent + "/api/status", "http://" + testHost, ""},
	} {
		req := httptest.NewRequest(test.method, "http://"+test.address, nil)
		req.Header.Set("Origin", test.origin)
		req.Header.Set("Sec-Fetch-Site", test.site)
		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != http.StatusForbidden || out.Header().Get("Location") != "" {
			t.Errorf("expected rejection for %+v, got %d", test, out.Code)
		}
	}
}

func TestSetupWorkflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: path + ".vault", UnlockFile: path + ".unlock"}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	console, key := New(testHost, path, nil, nil, nil, time.ParseDuration)
	var answers []map[string]string
	var modelTable bool
	request := func(auth, etag string, status int) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(map[string]any{"answers": answers, "model_table": modelTable})
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("POST", "http://"+testHost+"/api/setup", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("If-Match", etag)
		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("setup: %d %s", out.Code, out.Body)
		}

		return out
	}
	readPrompt := func(out *httptest.ResponseRecorder) setup.Prompt {
		t.Helper()
		var response struct {
			Prompt setup.Prompt `json:"prompt"`
		}
		if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}

		prompt := response.Prompt
		if len(prompt.ChoiceButtons) < 2 {
			t.Fatalf("%s: expected workflow selection buttons", prompt.ID)
		}

		seen := make(map[string]bool)
		for _, button := range prompt.ChoiceButtons {
			if button.Value == "" || button.Label == "" || button.Description == "" || seen[button.Value] {
				t.Fatalf("%s: incomplete or duplicate choice %+v", prompt.ID, button)
			}

			seen[button.Value] = true
		}

		if !seen[prompt.Default] {
			t.Fatalf("%s: no button for default %q", prompt.ID, prompt.Default)
		}

		return prompt
	}
	request("invalid", "", http.StatusUnauthorized)
	start := request(key, "", http.StatusOK)
	version := start.Header().Get("ETag")
	action := readPrompt(start)
	if version == "" || action.ID != "action" || action.Default != "edit" {
		t.Fatal("expected profile detection")
	}

	answers = []map[string]string{{"id": "action", "value": action.ChoiceButtons[0].Label}}
	request(key, version, http.StatusUnprocessableEntity)
	answers = []map[string]string{{"id": "action", "value": "repair"}}
	repair := readPrompt(request(key, version, http.StatusOK))
	if repair.Stage != "review" || repair.Default != "no" {
		t.Fatal("repair should skip configuration stages and go straight to review")
	}

	modelTable = true
	answers = []map[string]string{{"id": "action", "value": "edit"}, {"id": "mode", "value": "quick"}}
	answers = append(answers, map[string]string{"id": "model-list", "value": "disable:local"},
		map[string]string{"id": "model-list", "value": "new"}, map[string]string{"id": "source", "value": "ollama"},
		map[string]string{"id": "name", "value": "extra"}, map[string]string{"id": "url", "value": gateway.OllamaURL},
		map[string]string{"id": "model", "value": "other"}, map[string]string{"id": "key", "value": ""})
	var table struct{ Prompt setup.Prompt }
	if err := json.Unmarshal(request(key, version, http.StatusOK).Body.Bytes(), &table); err != nil {
		t.Fatal(err)
	}

	rows := table.Prompt.Models
	if table.Prompt.ID != "model-list" || len(rows) != 3 || rows[0].Enabled || rows[2].Name != "extra" || !rows[2].Enabled || rows[2].Provider != "Ollama" {
		t.Fatalf("unexpected staged models: %+v", rows)
	}

	answers = append(answers, map[string]string{"id": "model-list", "value": "edit:extra"})
	if err := json.Unmarshal(request(key, version, http.StatusOK).Body.Bytes(), &table); err != nil || table.Prompt.Edit == nil || table.Prompt.Edit.Model != "other" {
		t.Fatalf("expected prefilled editor: %+v, %v", table.Prompt, err)
	}

	answers = append(answers, map[string]string{"id": "model-edit", "value": `{"model":"changed","capacity":2,"base_url":"http://127.0.0.1:11434/v1","key_env":""}`},
		map[string]string{"id": "model-list", "value": "enable:local"})
	if err := json.Unmarshal(request(key, version, http.StatusOK).Body.Bytes(), &table); err != nil || !table.Prompt.Models[0].Enabled || table.Prompt.Models[2].Model != "changed" {
		t.Fatalf("expected staged edit and re-enable: %+v, %v", table.Prompt, err)
	}

	if saved, err := gateway.Load(path); err != nil || saved.Model("extra") != nil || saved.Model("local").Disabled {
		t.Fatalf("table changed the profile before confirmation: %v", err)
	}

	modelTable = false
	answers = []map[string]string{{"id": "action", "value": "edit"}, {"id": "mode", "value": "full"}}
	models := readPrompt(request(key, version, http.StatusOK))
	if models.Stage != "models" {
		t.Fatal("full setup should begin with the model stage")
	}

	choices := make(map[string]string)
	for _, option := range models.ChoiceButtons {
		choices[option.Value] = option.Label
	}

	for source, name := range map[string]string{
		"lmstudio":      "LM Studio",
		"llamacpp":      "llama.cpp",
		"vllm":          "vLLM",
		"sglang":        "SGLang",
		"groq":          "Groq",
		"together":      "Together AI",
		"fireworks":     "Fireworks AI",
		"openrouter":    "OpenRouter",
		"xai":           "xAI (deprecated Chat)",
		"deepseek":      "DeepSeek",
		"mistral":       "Mistral AI",
		"azure":         "Azure OpenAI",
		"bedrock":       "Amazon Bedrock",
		"vertex":        "Google Vertex AI",
		"mantle":        "Amazon Bedrock Mantle",
		"foundry":       "Microsoft Foundry",
		"ollama-native": "Ollama (native Chat)",
		"cerebras":      "Cerebras",
		"nvidia":        "NVIDIA",
		"sambanova":     "SambaNova",
	} {
		if choices[source] != name {
			t.Fatalf("missing web preset %s", name)
		}
	}

	answers = append(answers, map[string]string{"id": "source", "value": "vllm"}, map[string]string{"id": "name", "value": "local-chat"})
	if prompt := request(key, version, http.StatusOK); !strings.Contains(prompt.Body.String(), "http://127.0.0.1:8000/v1") {
		t.Fatal("web setup did not offer the vLLM endpoint")
	}

	answers = answers[:2]
	answers = append(answers, map[string]string{"id": "source", "value": "custom"}, map[string]string{"id": "name", "value": "other"})
	if settings := request(key, version, http.StatusOK); !strings.Contains(settings.Body.String(), `"stage":"models"`) {
		t.Fatal("conditional provider questions should stay in the model stage")
	}

	t.Setenv("TOGETHER_API_KEY", "fixture-not-for-display")
	answers = []map[string]string{
		{"id": "action", "value": "new"}, {"id": "mode", "value": "quick"},
		{"id": "source", "value": "together"}, {"id": "name", "value": "hosted"}, {"id": "model", "value": "org/example"},
	}
	if prompt := request(key, version, http.StatusOK); !strings.Contains(prompt.Body.String(), "TOGETHER_API_KEY") || strings.Contains(prompt.Body.String(), "fixture-not-for-display") {
		t.Fatal("expected only the Together key environment name")
	}

	answers = append(answers, map[string]string{"id": "key", "value": "TOGETHER_API_KEY"})
	approval := readPrompt(request(key, version, http.StatusOK))
	if approval.ID != "remote" || approval.Default != "no" || len(approval.Destinations) != 1 ||
		approval.Destinations[0].Name != "hosted" || approval.Destinations[0].Endpoint != "https://api.together.ai/v1" {
		t.Fatalf("unexpected hosted remote prompt: %+v", approval)
	}

	answers = []map[string]string{
		{"id": "action", "value": "new"}, {"id": "mode", "value": "quick"},
		{"id": "source", "value": "openrouter"}, {"id": "name", "value": "routed"}, {"id": "model", "value": "org/example"},
		{"id": "openrouter-provider", "value": "deepinfra/turbo"}, {"id": "key", "value": "OPENROUTER_API_KEY"},
	}
	approval = readPrompt(request(key, version, http.StatusOK))
	if approval.ID != "remote" || approval.Default != "no" || len(approval.Destinations) != 1 ||
		approval.Destinations[0].Name != "routed (org/example via deepinfra/turbo)" || approval.Destinations[0].Endpoint != "https://openrouter.ai/api/v1" {
		t.Fatalf("unexpected OpenRouter approval prompt: %+v", approval)
	}

	answers = []map[string]string{
		{"id": "action", "value": "new"}, {"id": "mode", "value": "quick"},
		{"id": "source", "value": "azure"}, {"id": "name", "value": "azure"},
	}
	hosts := readPrompt(request(key, version, http.StatusOK))
	if hosts.ID != "azure-host" || hosts.Default != "cancel" || len(hosts.ChoiceButtons) != 3 ||
		hosts.ChoiceButtons[0].Value != "openai.azure.com" || hosts.ChoiceButtons[1].Value != "services.ai.azure.com" {
		t.Fatalf("unexpected Azure hosts: %+v", hosts)
	}

	answers = append(answers,
		map[string]string{"id": "azure-host", "value": "services.ai.azure.com"},
		map[string]string{"id": "azure-resource", "value": "my-resource"},
		map[string]string{"id": "model", "value": "Chat-Prod.2"})
	apis := readPrompt(request(key, version, http.StatusOK))
	if apis.ID != "azure-apis" || apis.Default != "chat" || len(apis.ChoiceButtons) != 3 {
		t.Fatalf("unexpected Azure API choices: %+v", apis)
	}

	answers = append(answers,
		map[string]string{"id": "azure-apis", "value": "both"},
		map[string]string{"id": "key", "value": "AZURE_OPENAI_API_KEY"})
	approval = readPrompt(request(key, version, http.StatusOK))
	if approval.ID != "remote" || approval.Default != "no" || len(approval.Destinations) != 1 ||
		approval.Destinations[0].Name != "azure (deployment: Chat-Prod.2; APIs: chat/completions, responses)" ||
		approval.Destinations[0].Endpoint != "https://my-resource.services.ai.azure.com/openai/v1" {
		t.Fatalf("unexpected Azure approval: %+v", approval)
	}

	answers = []map[string]string{
		{"id": "action", "value": "new"}, {"id": "mode", "value": "quick"},
		{"id": "source", "value": "bedrock"}, {"id": "name", "value": "bedrock"},
	}
	regions := readPrompt(request(key, version, http.StatusOK))
	if regions.ID != "bedrock-region" || regions.Default != "cancel" {
		t.Fatal("expected explicit Bedrock source region selection")
	}

	answers = append(answers,
		map[string]string{"id": "bedrock-region", "value": "eu-west-1"},
		map[string]string{"id": "model", "value": "eu.amazon.nova-pro-v1:0"},
		map[string]string{"id": "bedrock-apis", "value": "responses"},
		map[string]string{"id": "key", "value": "AWS_BEARER_TOKEN_BEDROCK"})
	approval = readPrompt(request(key, version, http.StatusOK))
	if approval.ID != "remote" || approval.Default != "no" || len(approval.Destinations) != 1 ||
		approval.Destinations[0].Endpoint != "https://bedrock-runtime.eu-west-1.amazonaws.com" ||
		approval.Destinations[0].Name != "bedrock (model: eu.amazon.nova-pro-v1:0; APIs: responses) - EU profile: AWS may route across regions" {
		t.Fatalf("unexpected Bedrock approval: %+v", approval)
	}

	answers = []map[string]string{
		{"id": "action", "value": "new"}, {"id": "mode", "value": "quick"},
		{"id": "source", "value": "mantle"}, {"id": "name", "value": "mantle"},
		{"id": "mantle-region", "value": "us-east-1"},
	}
	prefix := readPrompt(request(key, version, http.StatusOK))
	if prefix.ID != "mantle-path" || prefix.Default != "cancel" {
		t.Fatal("expected explicit Mantle path selection")
	}

	answers = append(answers,
		map[string]string{"id": "mantle-path", "value": "/openai/v1"},
		map[string]string{"id": "model", "value": "example.text"},
		map[string]string{"id": "mantle-apis", "value": "both"},
		map[string]string{"id": "key", "value": "AWS_BEARER_TOKEN_BEDROCK"})
	approval = readPrompt(request(key, version, http.StatusOK))
	if approval.ID != "remote" || approval.Default != "no" || len(approval.Destinations) != 1 ||
		approval.Destinations[0].Endpoint != "https://bedrock-mantle.us-east-1.api.aws/openai/v1" ||
		approval.Destinations[0].Name != "mantle (model: example.text; APIs: chat/completions, responses)" {
		t.Fatalf("unexpected Mantle approval: %+v", approval)
	}

	t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "fixture-not-for-display")
	answers = []map[string]string{
		{"id": "action", "value": "new"}, {"id": "mode", "value": "quick"},
		{"id": "source", "value": "vertex"}, {"id": "name", "value": "vertex"}, {"id": "vertex-project", "value": "test-project"},
	}
	locations := readPrompt(request(key, version, http.StatusOK))
	if locations.ID != "vertex-location" || locations.Default != "cancel" {
		t.Fatal("expected explicit Vertex location selection")
	}

	answers = append(answers,
		map[string]string{"id": "vertex-location", "value": "global"},
		map[string]string{"id": "model", "value": "gemini-2.5-flash"},
		map[string]string{"id": "vertex-apis", "value": "chat"})
	if prompt := request(key, version, http.StatusOK); !strings.Contains(prompt.Body.String(), "GOOGLE_OAUTH_ACCESS_TOKEN") || strings.Contains(prompt.Body.String(), "fixture-not-for-display") {
		t.Fatal("expected only the Vertex access token environment name")
	}

	answers = append(answers, map[string]string{"id": "key", "value": "GOOGLE_OAUTH_ACCESS_TOKEN"})
	approval = readPrompt(request(key, version, http.StatusOK))
	if approval.ID != "remote" || approval.Default != "no" || len(approval.Destinations) != 1 ||
		approval.Destinations[0].Endpoint != "https://aiplatform.googleapis.com/v1/projects/test-project/locations/global/publishers/google" ||
		approval.Destinations[0].Name != "vertex (model: gemini-2.5-flash; APIs: chat/completions) - Global: Google may route worldwide" {
		t.Fatalf("unexpected Vertex approval: %+v", approval)
	}

	answers = []map[string]string{
		{"id": "action", "value": "new"},
		{"id": "mode", "value": "quick"},
		{"id": "source", "value": "import"},
		{"id": "file", "value": `[
			{"name":"first","model":"a","base_url":"https://example.org/v1","remote":true},
			{"name":"local","model":"b","base_url":"http://localhost:11434/v1"},
			{"name":"disabled","model":"c","base_url":"https://unused.example/v1","remote":true,"disabled":true},
			{"name":"second","model":"d","base_url":"https://example.org/v1","remote":true}
		]`},
	}
	routing := readPrompt(request(key, version, http.StatusOK))
	if routing.ID != "remote" || routing.Default != "no" || strings.Contains(routing.Title, "\n") ||
		len(routing.Destinations) != 2 || routing.Destinations[0].Name != "first" || routing.Destinations[1].Name != "second" ||
		routing.Destinations[0].Endpoint != "https://example.org/v1" || routing.Destinations[1].Endpoint != routing.Destinations[0].Endpoint {
		t.Fatalf("expected only enabled remote models with their shared endpoint: %+v", routing)
	}

	t.Setenv("SETUP_TEST_KEY", "not-for-the-preview")
	answers = []map[string]string{
		{"id": "action", "value": "new"},
		{"id": "mode", "value": "quick"},
		{"id": "source", "value": "import"},
		{"id": "file", "value": `[{"name":"local","model":"chosen","capacity":1,"apis":["chat/completions"],"base_url":"http://localhost:11434/v1","key_env":"SETUP_TEST_KEY"}]`},
		{"id": "mapping", "value": "speed"},
	}
	request(key, "", http.StatusPreconditionFailed)
	preview := request(key, version, http.StatusOK)
	prompt := readPrompt(preview)
	review := prompt.Review
	if prompt.ID != "confirm" || prompt.Stage != "review" || prompt.Default != "no" ||
		strings.Contains(prompt.Title, "\n") || review == nil || !review.Backup {
		t.Fatal("expected a separate review and opt-in confirmation before replacing the profile")
	}

	if len(review.KeyEnvs) != 1 || review.KeyEnvs[0] != "SETUP_TEST_KEY" || len(review.MissingEnvs) != 0 ||
		!review.RequireKeys || strings.Contains(preview.Body.String(), "listener_key") ||
		strings.Contains(preview.Body.String(), "not-for-the-preview") || strings.Contains(preview.Body.String(), "base_url") {
		t.Fatal("review should expose environment variable names, not credentials or provider configuration")
	}

	var standard []setup.ReviewModel
	for _, pool := range review.Pools {
		if pool.Name == "standard" {
			standard = pool.Members
		}
	}

	if len(standard) != 1 || standard[0].Name != "local" || standard[0].Model != "chosen" {
		t.Fatalf("expected the pending pool assignment, got %+v", standard)
	}

	original, err := os.ReadFile(path)
	if err != nil || revision(original) != version {
		t.Fatal("preview wrote the profile")
	}

	answers = append(answers, map[string]string{"id": "confirm", "value": "yes"})
	format := readPrompt(request(key, version, http.StatusOK))
	if format.ID != "format" || format.Stage != "review" || format.Default != "existing" || len(format.ChoiceButtons) != 3 {
		t.Fatalf("expected existing, YAML and JSON choices: %+v", format)
	}

	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Fatal("confirmation must not create a backup or write a profile before format selection")
	}

	t.Setenv("SETUP_TEST_KEY", "")
	answers = append(answers, map[string]string{"id": "format", "value": "existing"})
	saved := request(key, version, http.StatusOK)
	if !strings.Contains(saved.Body.String(), ".pre-setup-") {
		t.Fatal("missing backup")
	}

	var result struct {
		ListenerKey string   `json:"listener_key"`
		MissingEnvs []string `json:"missing_envs"`
	}
	if err := json.Unmarshal(saved.Body.Bytes(), &result); err != nil || saved.Header().Get("Cache-Control") != "no-store" ||
		len(result.MissingEnvs) != 1 || result.MissingEnvs[0] != "SETUP_TEST_KEY" {
		t.Fatal("expected an uncached setup result with missing provider variables")
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.Authenticate(result.ListenerKey); err != nil {
		t.Fatal("the console did not return a usable initial listener key")
	}

	request(key, version, http.StatusPreconditionFailed)
	profile, err := gateway.Load(path)
	if err != nil || profile.Model("local").Model != "chosen" || profile.Pool("standard").Strategy != "fastest" {
		t.Fatalf("missing saved configuration: %v", err)
	}

	path = filepath.Join(t.TempDir(), "first.json")
	console, key = New(testHost, path, nil, nil, nil, time.ParseDuration)
	console.SetupOnly = true
	fresh := answers[1 : len(answers)-1]
	answers = nil
	start = request(key, "", http.StatusOK)
	if mode := readPrompt(start); mode.ID != "mode" || mode.Default != "quick" {
		t.Fatal("first run should go directly to mode selection")
	}

	answers = fresh
	format = readPrompt(request(key, start.Header().Get("ETag"), http.StatusOK))
	if format.ID != "format" || format.Default != "yaml" || len(format.ChoiceButtons) != 2 {
		t.Fatalf("expected YAML and JSON choices for a new profile: %+v", format)
	}

	answers = append(answers, map[string]string{"id": "format", "value": ""})
	saved = request(key, start.Header().Get("ETag"), http.StatusOK)
	if !strings.Contains(saved.Body.String(), `"file":"first.yaml"`) {
		t.Fatalf("missing saved filename: %s", saved.Body)
	}

	if _, err := gateway.Load(filepath.Join(filepath.Dir(path), "first.yaml")); err != nil {
		t.Fatal(err)
	}

	request(key, start.Header().Get("ETag"), http.StatusConflict)
	req := httptest.NewRequest("GET", "http://"+testHost+"/api/profile", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	out := httptest.NewRecorder()
	console.ServeHTTP(out, req)
	if out.Code != http.StatusConflict {
		t.Fatal("bootstrap key must not grant access to a saved profile")
	}
}

func TestSetupWizardPassphrase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: path + ".vault"}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	const passphrase = "test wizard passphrase"
	var prompts int
	wizard, err := NewSetupWizard(testHost, setup.Options{
		Path:      path,
		Authorize: func(gateway.Config, []byte) error { return nil },
		ReadPassphrase: func(create bool) ([]byte, error) {
			if !create {
				t.Fatal("expected a new vault prompt")
			}

			prompts++
			return []byte(passphrase), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	base, key, _ := strings.Cut(wizard.URL, "#")
	request := func(answers string) string {
		t.Helper()
		req := httptest.NewRequest("POST", base+"api/setup", strings.NewReader(answers))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("If-Match", wizard.version)
		out := httptest.NewRecorder()
		wizard.Handler.ServeHTTP(out, req)
		body := out.Body.String()
		if out.Code != http.StatusOK || strings.Contains(body, passphrase) || strings.Contains(body, "listener_key") || strings.Contains(body, "llmgw_") {
			t.Fatalf("expected a successful wizard response without credentials, status %d", out.Code)
		}

		return body
	}
	const repair = `{"answers":[{"id":"action","value":"repair"}`
	if review := request(repair + `]}`); !strings.Contains(review, `"passphrase":true`) || prompts != 0 {
		t.Fatal("review must announce the terminal prompt without reading a passphrase")
	}

	saved := request(repair + `,{"id":"confirm","value":"yes"},{"id":"format","value":"existing"}]}`)
	defer clear(wizard.Result.ListenerKey)
	if prompts != 1 || len(wizard.Result.ListenerKey) == 0 || !strings.Contains(saved, `"key_name":"setup"`) {
		t.Fatal("expected one terminal prompt and a terminal-only listener key on save")
	}
}

func TestInferenceWorkflows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}
	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Header.Get(gateway.WorkflowHeader) != "" || req.Header.Get("X-LLMGW-Key") != "" || req.Header.Get("X-LLMGW-Key-Name") != "" {
			t.Error("admin controls reached upstream")
		}

		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"category\":\"factual-qa\"}"}}]}`)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"private response"},"finish_reason":"stop"}]}`)
	}))
	defer model.Close()
	config.Model("classifier").BaseURL = model.URL + "/classifier"
	config.Model(gateway.DefaultName).BaseURL = model.URL
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}
	config, err = gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	console, key := New(testHost, path, handler, store, config.APIKeys, time.ParseDuration)
	applied := make(chan bool, 1)
	console.Profiles = gateway.WatchProfile(handler, path, nil, func(change gateway.ProfileChange) {
		if change.State == "applied" || change.State == "failed" {
			applied <- change.State == "applied"
		}
	})
	go console.Profiles.Run(t.Context(), nil)
	var listener, selection string
	request := func(method, suffix, body, auth, revision string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+testHost+"/api/inference-workflows"+suffix, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("If-Match", revision)
		if listener != "" {
			req.Header.Set("X-LLMGW-Key", listener)
		}

		if selection != "" {
			req.Header.Set("X-LLMGW-Key-Name", selection)
		}

		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s: %d %s", method, suffix, out.Code, out.Body.String())
		}
		return out
	}
	request("GET", "", "", "not-an-admin", "", 401)
	initial := request("GET", "", "", key, "", 200)
	if !strings.Contains(initial.Body.String(), `"name":"agent"`) || strings.Contains(initial.Body.String(), config.APIKeys.Vault) {
		t.Fatal("expected only inference workflow settings")
	}

	var catalog gateway.WorkflowLibrary
	if json.Unmarshal(initial.Body.Bytes(), &catalog) != nil || len(catalog.DefaultSteps) != 4 || catalog.DefaultSteps[2].Type != "execute" {
		t.Fatal("expected the agent pipeline as the editable template")
	}

	version := initial.Header().Get("ETag")
	request("PUT", "", `{"action":"create","name":"bad","definition":{"steps":[{"name":"cmd","type":"shell"}]}}`, key, version, 422)
	change := `{"action":"edit","name":"agent","definition":{"steps":[{"name":"answer","type":"direct","workload":"simple"}]}}`
	updated := request("PUT", "", change, key, version, 200)
	select {
	case ok := <-applied:
		if !ok {
			t.Fatal("workflow reload failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("workflow reload timed out", updated.Body.String())
	}
	request("PUT", "", change, key, version, 412)
	stale := httptest.NewRequest("POST", "http://"+testHost+"/api/chat", strings.NewReader(`{"messages":[{"role":"user","content":"stale"}]}`))
	stale.Header.Set("Authorization", "Bearer "+key)
	stale.Header.Set("If-Match", version)
	rejected := httptest.NewRecorder()
	console.ServeHTTP(rejected, stale)
	if rejected.Code != http.StatusConflict {
		t.Fatal("stale chat not rejected", rejected.Code)
	}

	version = updated.Header().Get("ETag")
	const prompt = `{"name":"agent","prompt":"private question"}`
	request("POST", "/run", prompt, key, version, 401)
	listener = "invalid"
	request("POST", "/run", prompt, key, version, 401)
	token, err := store.IssueFor("test", "editor", time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}

	listener = string(token)
	result := request("POST", "/run", prompt, key, version, 200)
	var run gateway.WorkflowResult
	if json.Unmarshal(result.Body.Bytes(), &run) != nil || run.Output != "private response" || run.State != "completed" {
		t.Fatal(result.Body.String())
	}
	list := request("GET", "/runs", "", key, "", 200)
	if !strings.Contains(list.Body.String(), run.ID) || strings.Contains(list.Body.String(), "private question") {
		t.Fatal("unexpected history summary", list.Body.String())
	}
	restored := request("GET", "/runs/"+run.ID, "", key, "", 200)
	if restored.Body.String() != result.Body.String() {
		t.Fatal("saved result changed")
	}

	selection = "test/editor"
	request("POST", "/run", prompt, key, version, 401)
	listener = ""
	request("POST", "/run", prompt, "not-an-admin", version, 401)
	request("POST", "/run", prompt, key, version, 200)
	selection = "other/editor"
	request("POST", "/run", prompt, key, version, 401)
	if _, err := store.IssueFor("other", "editor", time.Hour, false); err != nil {
		t.Fatal(err)
	}

	request("POST", "/run", prompt, key, version, 200)
	if last := console.lastListener(); last.Username != "other" || last.Name != "editor" {
		t.Fatal("did not remember the correct listener namespace")
	}

	if _, err := store.IssueFor("expired", "editor", time.Nanosecond, false); err != nil {
		t.Fatal(err)
	}

	selection = "expired/editor"
	request("POST", "/run", prompt, key, version, 401)
	config, err = gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, selectable := range []bool{true, false} {
		customPath := filepath.Join(t.TempDir(), "settings.json")
		config.Admin = &adminauth.Config{Mode: adminauth.Ephemeral, AllowListenerSelection: new(selectable), RememberListener: new(false), ConsoleSettingsFile: customPath}
		active, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
		if err != nil {
			t.Fatal(err)
		}
		defer active.Close()

		console, key = New(testHost, path, active, store, config.APIKeys, time.ParseDuration)
		selection, listener = "test/editor", ""
		preference := httptest.NewRequest("PUT", "http://"+testHost+"/api/keys/selection", nil)
		preference.Header.Set("Authorization", "Bearer "+key)
		preference.Header.Set("X-LLMGW-Key-Name", selection)
		denied := httptest.NewRecorder()
		console.ServeHTTP(denied, preference)
		if denied.Code != http.StatusForbidden {
			t.Fatal("preference save accepted with remembering disabled", denied.Code)
		}

		if selectable {
			request("POST", "/run", prompt, key, version, 200)
		} else {
			request("POST", "/run", prompt, key, version, 401)
		}

		selection, listener = "", string(token)
		request("POST", "/run", prompt, key, version, 200)
		if _, err := os.Stat(customPath); !os.IsNotExist(err) || console.lastListener().Name != "" {
			t.Fatal("remember_listener false did not disable preference storage")
		}
	}
}

func TestSetupOnboarding(t *testing.T) {
	config := gateway.DefaultConfig()
	calls := 0
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	defer worker.Close()
	config.Model(gateway.DefaultName).BaseURL = worker.URL
	h, err := gateway.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	web, key := New(testHost, filepath.Join(t.TempDir(), "profile.yaml"), h, nil, nil, time.ParseDuration)
	request := func(method, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+testHost+"/api/onboarding", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		out := httptest.NewRecorder()
		web.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("onboarding %d: %s", out.Code, out.Body.String())
		}
		return out.Body.String()
	}
	request("GET", "ordinary", "", 401)
	var report gateway.Onboarding
	data := request("GET", key, "", 200)
	if strings.Contains(data, worker.URL) || json.Unmarshal([]byte(data), &report) != nil || report.Revision == "" {
		t.Fatal("invalid checklist")
	}
	request("POST", key, `{"model":"local","reviewed":true,"revision":"stale"}`, 409)
	request("POST", key, `{"model":"local"}`, 400)
	request("POST", key, `{"model":"local","reviewed":true,"revision":"`+report.Revision+`"}`, 200)
	if calls != 1 {
		t.Fatalf("unexpected provider calls: %d", calls)
	}
}

func TestConsoleChatWorkflow(t *testing.T) {
	const conversation = `{"inputs":{"tier":"high"},"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"previous"},{"role":"user","content":"follow up"}]}`
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Inputs   json.RawMessage
			Messages []struct{ Role, Content string }
			Stream   bool
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !body.Stream || len(body.Messages) != 3 || body.Messages[1].Content != "previous" {
			t.Error("missing streamed conversation context", err)
		}

		if body.Inputs != nil || req.Header.Get(gateway.WorkflowHeader) != "" || req.Header.Get("Authorization") != "" {
			t.Error("console credentials or controls reached the worker")
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	config := gateway.DefaultConfig()
	config.Model(gateway.DefaultName).BaseURL = model.URL
	config.Model("classifier").BaseURL = model.URL
	config.Router.Default = "agent"
	for _, disabled := range []bool{false, true} {
		if disabled {
			config.Workflows = map[string]gateway.WorkflowDefinition{"chat": {Disabled: true}}
		}

		handler, err := gateway.New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer handler.Close()
		web, key := New(testHost, filepath.Join(t.TempDir(), "test.yaml"), handler, nil, nil, time.ParseDuration)
		req := httptest.NewRequest("POST", "http://"+testHost+"/api/chat", strings.NewReader(conversation))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(gateway.WorkflowHeader, "agent")
		out := httptest.NewRecorder()
		web.ServeHTTP(out, req)
		if disabled {
			if out.Code != http.StatusBadRequest {
				t.Fatal("disabled chat silently fell back", out.Code)
			}
		} else if out.Code != http.StatusOK || out.Header().Get(gateway.WorkflowHeader) != "chat" || out.Header().Get(gateway.PoolHeader) != "complex" || !strings.Contains(out.Body.String(), "[DONE]") {
			t.Fatal("expected built-in Chat high tier", out.Code, out.Body.String())
		}

		public := httptest.NewRequest("POST", "/v1/"+gateway.ChatAPI, strings.NewReader(conversation))
		public.Header.Set(gateway.WorkflowHeader, "chat")
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, public)
		if reply.Code != http.StatusBadRequest {
			t.Fatal("public listener bypassed workflow allowlist")
		}
	}
}

func TestWorkflowApproval(t *testing.T) {
	project, dir := t.TempDir(), t.TempDir()
	config := gateway.DefaultConfig()
	handler, err := gateway.NewWithOptions(config, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	console, key := New(testHost, filepath.Join(dir, "config.json"), handler, nil, nil, time.ParseDuration)
	post := func(path, body, auth string, code int) string {
		t.Helper()
		req := httptest.NewRequest("POST", "http://"+testHost+"/api/workflows/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != code {
			t.Fatalf("%s: %d %s", path, out.Code, out.Body.String())
		}

		return out.Body.String()
	}
	const input = `{"name":"demo"}`
	post("preview", input, key, 404)
	if err := console.EnableWorkflows(workflow.Options{Directory: project}, time.Minute); err != nil {
		t.Fatal(err)
	}

	post("preview", input, "inference", 401)
	post("preview", `{"name":"demo","run":"echo arbitrary"}`, key, 400)
	if err := os.Mkdir(filepath.Join(dir, "workflows"), 0700); err != nil {
		t.Fatal(err)
	}

	preview := func(value string) string {
		definition := `{"name":"demo","steps":[{"name":"write","type":"shell","run":"echo ` + value + ` >> marker"}]}`
		if err := os.WriteFile(filepath.Join(dir, "workflows", "demo.json"), []byte(definition), 0600); err != nil {
			t.Fatal(err)
		}

		var result struct{ Approval string }
		if err := json.Unmarshal([]byte(post("preview", input, key, 200)), &result); err != nil || result.Approval == "" {
			t.Fatal("no approval", err)
		}

		return `{"approval":"` + result.Approval + `"}`
	}
	stale := preview("first")
	if err := os.WriteFile(filepath.Join(dir, "workflows", "demo.json"), []byte(`{"name":"demo","steps":[{"name":"write","type":"shell","run":"echo changed >> marker"}]}`), 0600); err != nil {
		t.Fatal(err)
	}

	post("run", stale, key, 409)
	expired := preview("second")
	console.workflows.pending.expires = time.Now().Add(-time.Minute)
	post("run", expired, key, 409)
	valid := preview("third")
	if _, err := os.Stat(filepath.Join(project, "marker")); !os.IsNotExist(err) {
		t.Fatal("preview or rejected run created a marker")
	}

	if text := post("run", valid, key, 200); !strings.Contains(text, `"state":"completed"`) {
		t.Fatal(text)
	}

	post("run", valid, key, 409)
	if _, err := os.Stat(filepath.Join(project, "marker")); err != nil {
		t.Fatal(err)
	}
}

func TestConsole(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock"), DefaultDuration: "1h"}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	generating := make(chan struct{}, 1)
	resume := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Header.Get("X-LLMGW-Key") != "" || req.Header.Get("X-LLMGW-Key-Name") != "" {
			t.Error("browser credentials reached a model")
		}

		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		data, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}

		if bytes.Contains(data, []byte("private failure prompt")) {
			out.Header().Set(gateway.EndpointHeader, "untrusted-endpoint")
			http.Error(out, "private provider response", http.StatusBadGateway)
			return
		}

		select {
		case generating <- struct{}{}:
			<-resume

		case <-resume:
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"sample answer"},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":500},"completion_tokens":250}}

data: [DONE]

`)
	}))
	defer model.Close()
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = model.URL + "/classifier"
	config.Model(gateway.DefaultName).BaseURL = model.URL + "/worker"
	config.Costs = gateway.CostPolicy{Enabled: true, PerMillion: map[string]gateway.TokenRates{
		gateway.DefaultName: {Input: new(125.0), CachedInput: new(0.0), Output: new(250.0)},
	}}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	handler, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	console, key := New(testHost, path, handler, store, config.APIKeys, time.ParseDuration)
	console.Profiles = gateway.WatchProfile(handler, path, nil, nil)
	_, anotherKey := New(testHost, path, handler, store, config.APIKeys, time.ParseDuration)
	request := func(method, route, body, auth string, headers map[string]string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+testHost+route, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+auth)
		for name, value := range headers {
			req.Header.Set(name, value)
		}

		out := httptest.NewRecorder()
		console.ServeHTTP(out, req)
		if out.Code != want || out.Header().Get("Cache-Control") != "no-store" || strings.Contains(out.Body.String(), key) {
			t.Fatalf("unexpected %s %s result: %d", method, route, out.Code)
		}

		return out
	}
	request("GET", "/api/status", "", "", nil, 401)
	request("GET", "/api/status", "", anotherKey, nil, 401)
	request("GET", "/api/cache", "", "", nil, 401)
	request("GET", "/api/cache/missing", "", anotherKey, nil, 401)
	request("GET", "/api/cache", "", key, nil, 200)
	request("GET", "/api/cache/missing", "", key, nil, 404)
	request("GET", "/api/profile", "", key, map[string]string{"Origin": "https://example.org"}, 403)
	status := request("GET", "/api/status", "", key, nil, 200).Body.String()
	if !strings.Contains(status, `"progress":[]`) {
		t.Fatal("expected an empty progress list on the idle console")
	}

	for _, field := range []string{"queue_full", "queue_timeout", "queue_disabled", "pool_inactive", "capacity_recoveries", "gateway_busy", "assignments", "continuations", "retries"} {
		if !strings.Contains(status, `"`+field+`":0`) {
			t.Errorf("missing console status metric %s", field)
		}
	}

	initial := request("GET", "/api/profile", "", key, nil, 200)
	version := map[string]string{"If-Match": initial.Header().Get("ETag")}
	request("PUT", "/api/profile", "listen: invalid", key, version, 422)
	updated := initial.Body.String() + "\n# keep this comment\n"
	request("PUT", "/api/profile", updated, key, version, 200)
	request("PUT", "/api/profile", initial.Body.String(), key, version, 412)
	backups, err := filepath.Glob(path + ".pre-web-*.bak")
	if err != nil || len(backups) != 1 {
		t.Fatal("expected a single backup")
	}

	before, err := os.ReadFile(backups[0])
	if err != nil || !bytes.Equal(before, initial.Body.Bytes()) || request("GET", "/api/profile", "", key, nil, 200).Body.String() != updated {
		t.Fatal("backup or edited profile did not round trip")
	}

	if !strings.Contains(request("GET", "/api/keys", "", key, nil, 200).Body.String(), `"default_duration":"1h"`) {
		t.Fatal("console did not receive the profile's key lifetime")
	}

	const create = `{"action":"create","username":"test","name":"editor"}`
	token := request("POST", "/api/keys", create, key, nil, 200).Body.String()
	request("GET", "/api/status", "", token, nil, 401)
	request("GET", "/api/keys", "", token, nil, 401)
	request("GET", "/api/cache", "", token, nil, 401)
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	const input = `{"user":"untrusted-user","stream":true,"messages":[{"role":"user","content":"private prompt"}]}`
	call := httptest.NewRequest(http.MethodPost, "/v1/"+gateway.ChatAPI, strings.NewReader(input))
	call.Header.Set("Authorization", "Bearer "+token)
	const clientID = "39ae4d27-3430-4cc3-9393-b57e1804f905"
	call.Header.Set(gateway.ProgressIDHeader, clientID)
	done := make(chan int, 1)
	go func() {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, call)
		done <- out.Code
	}()
	select {
	case <-generating:
	case code := <-done:
		t.Fatalf("inference ended before the monitor check: HTTP %d", code)
	}

	live := request("GET", "/api/status", "", key, nil, 200).Body.Bytes()
	var snapshot struct {
		Progress []gateway.RequestProgress `json:"progress"`
		Failures []gateway.RequestFailure  `json:"recent_failures"`
		Costs    *gateway.CostReport       `json:"costs"`
	}
	if json.Unmarshal(live, &snapshot) != nil || len(snapshot.Progress) != 1 || snapshot.Progress[0].Stage != "generating" || snapshot.Progress[0].API != gateway.ChatAPI {
		t.Fatal("missing active inference in the admin console")
	}

	if snapshot.Progress[0].Username != "test" || snapshot.Progress[0].Workflow != "chat" {
		t.Fatal("missing authenticated user or selected workflow in live requests")
	}

	for _, private := range []string{token, "private prompt", "client_id", "untrusted-user", "editor"} {
		if bytes.Contains(live, []byte(private)) {
			t.Fatal("unexpected client data in admin status")
		}
	}

	public := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	public.Header.Set("Authorization", "Bearer "+token)
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, public)
	if reply.Code != http.StatusOK || strings.Contains(reply.Body.String(), `"progress"`) || strings.Contains(reply.Body.String(), snapshot.Progress[0].ID) {
		t.Fatal("listener status must remain aggregate only")
	}

	release()
	if code := <-done; code != http.StatusOK {
		t.Fatalf("stream failed: HTTP %d", code)
	}

	finished := request("GET", "/api/status", "", key, nil, 200).Body.Bytes()
	if json.Unmarshal(finished, &snapshot) != nil || snapshot.Progress == nil || len(snapshot.Progress) != 0 ||
		snapshot.Failures == nil || len(snapshot.Failures) != 0 {
		t.Fatal("completed inference remained visible in admin status")
	}

	if snapshot.Costs == nil || snapshot.Costs.Estimated != 0.125 || snapshot.Costs.Tokens != 1250 ||
		snapshot.Costs.UnpricedTokens != 0 || bytes.Contains(finished, []byte("private prompt")) || bytes.Contains(finished, []byte(token)) {
		t.Fatal("expected only aggregate costs for streamed usage in admin status")
	}

	failing := httptest.NewRequest(http.MethodPost, "/v1/"+gateway.ChatAPI, strings.NewReader(strings.Replace(input, "private prompt", "private failure prompt", 1)))
	failing.Header.Set("Authorization", "Bearer "+token)
	failing.Header.Set(gateway.ProgressIDHeader, clientID)
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, failing)
	failed := request("GET", "/api/status", "", key, nil, 200).Body.Bytes()
	if out.Code != http.StatusBadGateway || json.Unmarshal(failed, &snapshot) != nil || len(snapshot.Failures) != 1 || len(snapshot.Progress) != 0 {
		t.Fatalf("short failure missing after HTTP %d", out.Code)
	}

	failure := snapshot.Failures[0]
	if failure.ID == "" || failure.Number != 2 || failure.Username != "test" || failure.Workflow != "chat" ||
		failure.API != gateway.ChatAPI || failure.Status != out.Code || failure.Code != "upstream_failed" {
		t.Fatalf("incorrect admin request failure: %+v", failure)
	}

	for _, private := range []string{token, "editor", "untrusted-user", "private failure prompt", "private provider response", "untrusted-endpoint", clientID} {
		if bytes.Contains(failed, []byte(private)) {
			t.Fatal("unexpected private data in failure history")
		}
	}

	reply = httptest.NewRecorder()
	public.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(reply, public)
	if reply.Code != http.StatusOK || strings.Contains(reply.Body.String(), "recent_failures") || strings.Contains(reply.Body.String(), failure.ID) {
		t.Fatal("listener status exposed console-only failures")
	}

	for _, action := range []Action{Start, Stop, Restart} {
		path := "/api/" + string(action)
		request("POST", path, "", "", nil, 401)
		request("POST", path, "", token, nil, 401)
		request("GET", path, "", key, nil, 405)
		request("POST", path, "", key, map[string]string{"Origin": "https://example.org"}, 403)
	}

	list := request("GET", "/api/keys", "", key, nil, 200).Body.String()
	if !strings.Contains(list, `"username":"test"`) || strings.Contains(list, token) || strings.Contains(list, `"id"`) {
		t.Error("expected key metadata only")
	}

	const chat = `{"messages":[{"role":"user","content":"test"}]}`
	request("POST", "/api/chat", chat, key, nil, 401)
	credentials := map[string]string{"X-LLMGW-Key": token}
	if result := request("POST", "/api/chat", chat, key, credentials, 200); result.Header().Get(gateway.WorkflowHeader) != "chat" || !strings.Contains(result.Body.String(), "sample answer") {
		t.Error("no streamed chat workflow response")
	}

	settingsPath := path + ".console.json"
	data, err := os.ReadFile(settingsPath)
	var settings map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &settings) != nil || len(settings) != 2 || string(settings["version"]) != "1" || bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte(key)) {
		t.Fatal("expected only versioned listener preferences", err)
	}

	const nextHost = "127.0.0.1:9091"
	fresh, session := New(nextHost, path, handler, store, config.APIKeys, time.ParseDuration)
	lookup := httptest.NewRequest("GET", "http://"+nextHost+"/api/keys", nil)
	lookup.Header.Set("Authorization", "Bearer "+session)
	catalog := httptest.NewRecorder()
	fresh.ServeHTTP(catalog, lookup.Clone(t.Context()))
	if catalog.Code != 200 || !strings.Contains(catalog.Body.String(), `"last_listener":{"username":"test","name":"editor"}`) {
		t.Fatal("a new session on another port did not recover the last listener")
	}

	const preference = "/api/keys/selection"
	selected := map[string]string{"X-LLMGW-Key-Name": "test/second"}
	request("PUT", preference, "", "", selected, 401)
	request("PUT", preference, "", key, credentials, 400)
	request("PUT", preference, "", key, selected, 401)
	request("POST", "/api/keys", strings.Replace(create, "editor", "second", 1), key, nil, 200)
	request("PUT", preference, "", key, selected, 204)
	fresh.Detach("stopped")
	fresh.Attach(config, handler, nil, store)
	catalog = httptest.NewRecorder()
	fresh.ServeHTTP(catalog, lookup.Clone(t.Context()))
	if catalog.Code != 200 || !strings.Contains(catalog.Body.String(), `"remember_listener":true`) || !strings.Contains(catalog.Body.String(), `"last_listener":{"username":"test","name":"second"}`) {
		t.Fatal("selection without a run did not survive a gateway restart")
	}
	request("POST", "/api/chat", chat, key, nil, 401)
	request("POST", "/api/keys", `{"action":"delete","username":"test","name":"second"}`, key, nil, 204)

	choice := map[string]string{"X-LLMGW-Key-Name": "test/editor"}
	publicChat := httptest.NewRequest("POST", "/v1/"+gateway.ChatAPI, strings.NewReader(chat))
	publicChat.Header.Set("X-LLMGW-Key-Name", "test/editor")
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, publicChat)
	if denied.Code != http.StatusUnauthorized {
		t.Fatal("public listener accepted a key name")
	}

	request("POST", "/api/chat", chat, key, nil, 401)
	request("POST", "/api/keys", strings.Replace(create, "create", "rotate", 1), key, nil, 200)
	request("POST", "/api/chat", chat, key, credentials, 401)
	request("POST", "/api/chat", chat, key, choice, 200)
	const future = `{"version":2,"future":true}`
	if err := os.WriteFile(settingsPath, []byte(future), 0600); err != nil {
		t.Fatal(err)
	}

	request("PUT", preference, "", key, choice, 500)
	if result := request("POST", "/api/chat", chat, key, choice, 200); result.Header().Get("X-LLMGW-Settings") != "failed" {
		t.Fatal("missing preference warning for unsupported settings")
	}
	if data, err := os.ReadFile(settingsPath); err != nil || string(data) != future {
		t.Fatal("overwrote unsupported settings", err)
	}

	if err := os.Remove(settingsPath); err != nil {
		t.Fatal(err)
	}
	request("POST", "/api/chat", chat, key, choice, 200)
	request("POST", "/api/keys", strings.Replace(create, "create", "delete", 1), key, nil, 204)
	request("POST", "/api/chat", chat, key, choice, 401)
	if !strings.Contains(request("GET", "/api/keys", "", key, nil, 200).Body.String(), `"last_listener":null`) {
		t.Fatal("preselected a revoked key")
	}

	if entries, err := store.List(); err != nil || len(entries) != 0 {
		t.Fatal("deleted key still present")
	}

	version["If-Match"] = revision([]byte(updated))
	changed := updated + "\nplanner: {soft_rounds: 3}\n"
	saved := request("PUT", "/api/profile", changed, key, version, 200)
	if !strings.Contains(saved.Body.String(), `"state":"pending"`) || !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"profile_revision"`) {
		t.Fatal("web save did not flag a pending profile")
	}

	request("POST", "/api/reload", "", token, version, 401)
	request("POST", "/api/reload", "", key, version, 409)
	version["If-Match"] = saved.Header().Get("ETag")
	request("POST", "/api/reload", "", key, version, 202)
	request("POST", "/api/reload", "", key, version, 409)
	if handler.Status().Change.State != "draining" {
		t.Fatal("reload did not close inference admission")
	}

	request("POST", "/api/start", "", key, nil, 409)
	request("POST", "/api/restart", "", key, nil, 202)
	if action := <-console.Actions(); action != Restart {
		t.Fatalf("unexpected action %q", action)
	}

	request("POST", "/api/stop", "", key, nil, 409)
	console.Detach("stopping")
	if !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"server_state":"restarting"`) {
		t.Fatal("lost restart state during worker shutdown")
	}

	console.Detach("stopped")
	request("GET", "/api/cache", "", key, nil, 503)
	request("GET", "/api/cache/missing", "", key, nil, 503)
	if !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"server_state":"stopped"`) {
		t.Fatal("missing stopped state")
	}

	stopped := request("GET", "/api/profile", "", key, nil, 200)
	version["If-Match"] = stopped.Header().Get("ETag")
	edited := strings.Replace(stopped.Body.String(), config.Listen, "127.0.0.1:19090", 1)
	request("PUT", "/api/profile", edited, key, version, 200)
	if !strings.Contains(request("GET", "/api/status", "", key, nil, 200).Body.String(), `"listen":"127.0.0.1:19090"`) {
		t.Fatal("saved listener not shown while stopped")
	}

	request("POST", "/api/chat", chat, key, nil, 503)
	request("GET", "/api/keys", "", key, nil, 503)
	request("POST", "/api/start", "", key, nil, 202)
	request("POST", "/api/start", "", key, nil, 409)
	if action := <-console.Actions(); action != Start {
		t.Fatalf("unexpected action %q", action)
	}

	console.Attach(config, handler, nil, store)
	request("POST", "/api/stop", "", key, nil, 202)
	console.Detach("failed")
	request("POST", "/api/start", "", key, nil, 202)
	if action := <-console.Actions(); action != Start {
		t.Fatal("unexpected stale action after failure")
	}

	for _, auth := range []string{"", key} {
		req := httptest.NewRequest("GET", "/v1/status", nil)
		req.Header.Set("Authorization", "Bearer "+auth)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != http.StatusUnauthorized {
			t.Error("public status must require a listener key")
		}
	}
}
