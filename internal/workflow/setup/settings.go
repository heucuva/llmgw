package setup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
)

func (s *session) yes(id, title string, current bool, yes, no string) (bool, error) {
	return s.askYes(Prompt{ID: id, Title: title}, current, yes, no)
}

func (s *session) askYes(prompt Prompt, current bool, yes, no string) (bool, error) {
	prompt.Default = "no"
	if current {
		prompt.Default = "yes"
	}

	prompt.ChoiceButtons = []Choice{choice("yes", "Yes", yes), choice("no", "No", no)}
	value, err := s.askPrompt(prompt)
	return value == "yes", err
}

func (s *session) settings(id, title string, target any) error {
	value, err := s.Ask(Prompt{
		Flow:      s.Flow,
		Stage:     s.stage,
		ID:        id,
		Multiline: true,
		Title:     title + " (JSON or YAML; blank keeps current settings)",
	})
	data := bytes.TrimSpace([]byte(value))
	if err != nil || len(data) == 0 {
		return err
	}

	if !json.Valid(data) {
		data, err = codec.YAMLToJSON([]byte(value))
		if err != nil {
			return fmt.Errorf("%s: invalid YAML: %w", id, err)
		}
	}

	if id == "pools" && data[0] == '{' {
		var section struct {
			Pools json.RawMessage `json:"pools"`
		}
		if err := codec.Decode(data, &section); err != nil {
			return fmt.Errorf("pools: %w", err)
		}

		data = section.Pools
	}

	if id == "pools" && (len(data) == 0 || data[0] != '[') {
		return fmt.Errorf("pools: expected a list or a pools section containing a list")
	}

	if err := codec.Decode(data, target); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}

	return nil
}

func (s *session) gatewaySettings() error {
	config := &s.Config
	var err error
	config.Listen, err = s.ask("listen", "Gateway listener (loopback IP:port)", config.Listen)
	if err != nil {
		return err
	}

	profile, err := filepath.Abs(s.Path)
	if err != nil {
		return fmt.Errorf("resolve profile path: %w", err)
	}

	workspace := config.Runtime.WorkflowDirectory
	if workspace == "" {
		workspace, err = filepath.Abs(".")
		if err != nil {
			return fmt.Errorf("resolve workflow project directory: %w", err)
		}
	}

	config.Runtime.WorkflowDirectory, err = s.ask("workspace", "Local workflow project directory (absolute path, - to follow the working directory)", workspace)
	if err != nil {
		return err
	}

	if config.Runtime.WorkflowDirectory == "-" {
		config.Runtime.WorkflowDirectory = ""
	}

	keyed, err := s.yes("keyed", "Require a listener API key?", config.APIKeys != nil,
		"Prepare the listener vault on save and issue a client key if none is active.",
		"Let any local client use the gateway without a key.")
	if err != nil {
		return err
	}

	if !keyed {
		config.APIKeys = nil
	} else {
		keys := apikey.Config{Vault: profile + ".vault"}
		if config.APIKeys != nil {
			keys = *config.APIKeys
		}

		keys.Vault, err = s.ask("vault", "Listener vault (absolute path)", keys.Vault)
		if err != nil {
			return err
		}

		unlock := keys.UnlockFile
		if config.APIKeys == nil {
			name := strings.TrimSuffix(filepath.Base(keys.Vault), ".vault") + ".unlock"
			unlock = filepath.Join(filepath.Dir(keys.Vault), "private", name)
		} else if unlock == "" {
			unlock = "-"
		}

		keys.UnlockFile, err = s.ask("unlock", "Unlock file (absolute path, - for a hidden terminal passphrase). Setup creates missing directories for a new vault.", unlock)
		if err != nil {
			return err
		}

		if keys.UnlockFile == "-" {
			keys.UnlockFile = ""
		}

		config.APIKeys = &keys
	}

	admin := adminauth.Config{Mode: adminauth.Ephemeral}
	if config.Admin != nil {
		admin = *config.Admin
		if admin.Vault != nil {
			admin.Vault = new(*admin.Vault)
		}
	}

	admin.Web, err = s.yes("web", "Start the authenticated web console with the gateway?", admin.Web,
		"Start the management console on a local port.",
		"Run the gateway without starting the web console.")
	if err != nil {
		return err
	}

	if admin.Web {
		port, err := s.ask("port", "Web console port (0 for automatic)", fmt.Sprint(*admin.WithDefaults().WebPort))
		if err != nil {
			return err
		}

		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return err
		}

		admin.WebPort = new(uint16(number))
	}

	if admin.Web || config.Admin != nil {
		config.Admin = &admin
	}

	mode, err := s.ask("admin", "Administration policy (current: "+admin.Mode+")", "keep",
		choice("keep", "Keep current policy", "Use the existing administration settings."),
		choice("ephemeral", "Temporary console key", "Use a new key each time the console starts."),
		choice("rsa", "RSA public key", "Verify administrator access with a public key file."),
		choice("vault", "Administration vault", "Manage administrator keys separately from listener keys."))
	if err != nil {
		return err
	}

	if mode != "keep" && mode != admin.Mode {
		admin.Mode, admin.PublicKey, admin.Vault = mode, "", nil
		switch mode {
		case adminauth.RSA:
			admin.PublicKey, err = s.ask("public-key", "Absolute path to the RSA public key", "")
		case adminauth.Vault:
			admin.Vault = &apikey.Config{}
			admin.Vault.Vault, err = s.ask("admin-vault", "Absolute admin vault path (initialize new vaults in CLI setup)", profile+".admin.vault")
		case adminauth.Ephemeral:
			admin.PasskeysFile, admin.OIDC, admin.CLIBrowser = "", nil, false
		}

		if err != nil {
			return err
		}

		config.Admin = &admin
	}

	config.Costs.Enabled, err = s.yes("track", "Track costs and usage against a monthly budget?", config.Costs.Enabled,
		"Track estimated spending and optionally set a budget.",
		"Leave cost tracking off.")
	if err != nil {
		return err
	}

	if config.Costs.Enabled {
		budget, err := s.ask("budget", "Monthly budget (0 for no budget)", fmt.Sprint(config.Costs.MonthlyBudget))
		if err != nil {
			return err
		}

		config.Costs.MonthlyBudget, err = strconv.ParseFloat(budget, 64)
		if err != nil {
			return err
		}
	}

	runtime := config.Runtime.WithDefaults()
	api, err := s.yes("responses", "Use Responses instead of Chat Completions in the CLI?", *runtime.CLIResponses,
		"Send CLI requests through the Responses API.",
		"Use the Chat Completions API for CLI requests.")
	if err != nil {
		return err
	}

	if api != *runtime.CLIResponses {
		config.Runtime.CLIResponses = &api
	}

	return nil
}

func (s *session) onboarding() error {
	config := &s.Config
	for _, section := range []struct {
		id, title string
		target    any
	}{
		{"assistant-vault", "Separate encrypted assistant vault configuration (paths only)", &config.AssistantVault},
		{"listener-access", "Named users and scopes: chat:daily, sessions:read/write, chat, webchat:login; add control:pair/read only for pairing", &config.ListenerAccess},
		{"sessions", "Session limits and optional daily, webchat and control listeners. Use separate ports. Never put credentials here", &config.Sessions},
		{"templates", "Versioned agent templates (map of name to version and instructions)", &config.AgentTemplates},
	} {
		if err := s.settings(section.id, section.title, section.target); err != nil {
			return err
		}
	}
	if config.ListenerAccess != nil {
		options := []Choice{choice("skip", "Keep existing agents", "No new agent.")}
		for _, name := range slices.Sorted(maps.Keys(config.AgentTemplates)) {
			options = append(options, choice("template:"+name, name, "Create a private agent with this template."))
		}
		options = append(options, choice("blank", "No template", "Create an agent with its own instructions."))
		value, err := s.ask("template", "Select a template for a new agent", "skip", options...)
		if err != nil {
			return err
		}
		if value != "skip" {
			name, err := s.ask("agent-name", "New agent name", "")
			if err != nil {
				return err
			}
			if _, exists := config.Agents[name]; name == "" || exists {
				return fmt.Errorf("select a new, nonempty agent name")
			}
			user, err := s.ask("agent-user", "Named listener user with chat permission", "")
			if err != nil {
				return err
			}
			text, err := s.ask("agent-instructions", "Agent instructions (not a secret)", "")
			if err != nil {
				return err
			}
			template, _ := strings.CutPrefix(value, "template:")
			if value == "blank" {
				template = ""
			}
			config.Agents = maps.Clone(config.Agents)
			if config.Agents == nil {
				config.Agents = make(map[string]gateway.AgentProfile)
			}
			config.Agents[name] = gateway.AgentProfile{Template: template, Users: []string{user}, Instructions: text}
		}
	}
	check := config.Onboarding()
	s.notes = append(s.notes, fmt.Sprintf("After saving, verify %d model registrations and %d accounts with diagnostics onboarding, then models --probe NAME --capability chat (a real request). Check connector health in Activity.", len(check.Providers), len(check.Accounts)))
	if check.Pairing != nil {
		grant, err := json.Marshal(check.Pairing)
		if err != nil {
			return err
		}
		s.notes = append(s.notes, "Pair only after startup. Review this client grant, save privately and run control invite --input grant.json, then control pair on the device: "+string(grant))
	}
	return nil
}

func (s *session) policies() error {
	advanced, err := s.yes("advanced", "Customize advanced workflow, access, storage and runtime policies?", false,
		"Review individual policy sections and enter JSON or YAML overrides.",
		"Keep the current policies and continue to pool mapping.")
	if err != nil || !advanced {
		return err
	}

	config := &s.Config
	if config.APIKeys != nil {
		custom, err := s.yes("onboarding", "Configure private chat, agents and device pairing?", false,
			"Review listener users, vault, private clients, agent templates and onboarding checks.", "Keep existing settings.")
		if err != nil {
			return err
		}
		if custom {
			if err := s.onboarding(); err != nil {
				return err
			}
		}
	}
	var ratings map[string]int
	var tasks map[string]map[string]int
	for _, section := range []struct {
		id, title string
		target    any
	}{
		{"access", "Admin access, passkeys, OIDC and console permissions", &config.Admin},
		{"api-keys", "Listener key policy and lifetime", &config.APIKeys},
		{"runtime", "Telemetry, request limits, CLI, web and Ollama runtime", &config.Runtime},
		{"costs", "Model prices and currency", &config.Costs},
		{"capabilities", "Capability ratings by registration name, e.g. {\"local\": 2}. Use 1 for basic, 2 for general, 3 for advanced, 4 for expert, or 0 for automatic.", &ratings},
		{"task-capabilities", `Replace task ratings (1-4) for named models, e.g. {"local": {"implementation": 4, "planning-decision-support": 2}}. Use an empty map for a model to clear its overrides.`, &tasks},
		{"workflows", "Named inference workflows", &config.Workflows},
		{"router", "Workflow routing and selectable workflows", &config.Router},
		{"classification", "Classification labels, categories and retry pool", &config.Classification},
		{"rules", "Routing rules", &config.Rules},
		{"planner", "Planner, roles and compaction", &config.Planner},
		{"cache", "Planner cache and storage", &config.PlannerCache},
		{"read-loop", "Tool and read limits", &config.ReadLoop},
		{"watchdog", "Reasoning watchdog", &config.Watchdog},
		{"prompts", "Model prompt overrides, doctor product notes and workflow examples", &config.Prompts},
	} {
		if err := s.settings(section.id, section.title, section.target); err != nil {
			return err
		}
	}

	for name, rating := range ratings {
		model := config.Model(name)
		if model == nil {
			return fmt.Errorf("capabilities: unknown model %q", name)
		}

		model.Capability = rating
	}

	for name, overrides := range tasks {
		model := config.Model(name)
		if model == nil {
			return fmt.Errorf("task-capabilities: unknown model %q", name)
		}

		model.TaskCapabilities = overrides
	}

	return nil
}
