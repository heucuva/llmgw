package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/awnumar/memguard"
	"github.com/heucuva/llmgw/internal/diagnostics"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/spf13/cobra"
)

type doctorFinding struct {
	Status string `json:"status"`
	Check  string `json:"check"`
	Detail string `json:"detail"`
	Advice string `json:"advice,omitempty"`
}

type doctorReport struct {
	Checks        []doctorFinding   `json:"checks"`
	Passed        int               `json:"passed"`
	Warnings      int               `json:"warnings"`
	Suggestions   int               `json:"suggestions"`
	Failed        int               `json:"failed"`
	Skipped       int               `json:"skipped"`
	Workflows     []string          `json:"workflows"`
	Backends      []workflow.Status `json:"backends"`
	Team          string            `json:"team"`
	Ecosystem     string            `json:"ecosystem"`
	retryHealth   bool
	missingHealth string
	gatewayDown   bool
	unverified    bool
	missingLimits bool
}

func (r *doctorReport) pass(check, detail string) {
	r.Checks = append(r.Checks, doctorFinding{"pass", check, detail, ""})
	r.Passed++
}

func (r *doctorReport) warn(check, detail, advice string) {
	r.Checks = append(r.Checks, doctorFinding{"warn", check, detail, advice})
	r.Warnings++
}

func (r *doctorReport) suggest(check, detail, advice string) {
	r.Checks = append(r.Checks, doctorFinding{"sugg", check, detail, advice})
	r.Suggestions++
}

func (r *doctorReport) fail(check, detail, advice string) {
	r.Checks = append(r.Checks, doctorFinding{"fail", check, detail, advice})
	r.Failed++
}

func (r *doctorReport) skip(check, detail string) {
	r.Checks = append(r.Checks, doctorFinding{"skip", check, detail, ""})
	r.Skipped++
}

func (r *doctorReport) print(out io.Writer, format string) error {
	var err error
	switch format {
	case "console":
		var text strings.Builder
		fmt.Fprintln(&text, "llmgw doctor")
		for _, item := range r.Checks {
			fmt.Fprintf(&text, "  %-4s  %-24s %s\n", strings.ToUpper(item.Status), item.Check, item.Detail)
			if item.Advice != "" {
				fmt.Fprintf(&text, "        -> %s\n", item.Advice)
			}
		}

		fmt.Fprintf(&text, "\n%d passed, %d warnings, %d failed, %d skipped, %d suggestions\n",
			r.Passed,
			r.Warnings,
			r.Failed,
			r.Skipped,
			r.Suggestions)
		_, err = io.WriteString(out, text.String())
	case "json":
		err = json.NewEncoder(out).Encode(r)
	}

	if r.Failed != 0 {
		return errors.Join(err, errors.New("doctor found failed checks"))
	}

	return err
}

func runDoctor(cmd *cobra.Command, options workflow.Options, format string) error {
	var report doctorReport
	report.pass("Installation", fmt.Sprintf("llmgw %s (%s/%s)", version, runtime.GOOS, runtime.GOARCH))
	path := options.Profile
	cfg, status := recovery.OfflineProfile(path, defaultProfileBytes)
	asJSON, _ := cmd.Flags().GetBool("json")
	interactive, _ := cmd.Flags().GetBool("interactive")
	if asJSON {
		format = "json"
	} else if !interactive && !cmd.Flags().Changed("output") {
		format = cfg.Runtime.WithDefaults().WorkflowOutput
	}

	if status != recoveryPresent {
		report.fail("Profile", status+": "+path, "Check --config and file permissions. Run llmgw setup to create or edit a profile.")
		return report.print(cmd.OutOrStdout(), format)
	}

	report.pass("Profile", "Validated "+path)
	if cfg.Admin != nil {
		if browser, _ := cmd.Flags().GetBool("admin-browser"); browser {
			return errors.New("doctor requires local administrator proof, not browser sign-in")
		}

		admin := *cfg.Admin
		admin.CLIBrowser = false
		local := cfg
		local.Admin = &admin
		advice := doctorAdminAdvice(cmd, local, path)
		if err := authorizeAdmin(cmd, local); err != nil {
			report.fail("Administration", "Administrator authorization failed.", advice)
			report.policyAndStorage(diagnostics.Doctor(path, defaultProfileBytes))
			report.skip("Protected checks", "Workflow, listener, provider and repair details require authorization.")
			return report.print(cmd.OutOrStdout(), format)
		}
	}

	if err := bindEnvironment(cmd, &cfg); err != nil {
		report.fail("Provider credentials", err.Error(), "Check the path and syntax of --env-file.")
		return report.print(cmd.OutOrStdout(), format)
	}

	localChecks := func(result *doctorReport, cfg gateway.Config, format string) {
		result.policyAndStorage(diagnostics.Doctor(path, defaultProfileBytes))
		result.routingAndPrivacy(cfg)
		project := options
		workflowDefaults(cmd, &project, cfg.Runtime.WithDefaults())
		result.workflows(cmd, project, cfg, format)
	}
	if interactive {
		cmd.PrintErrln("llmgw doctor - checking local configuration, storage and workflows")
		var preview doctorReport
		localChecks(&preview, cfg.WithPools(), "quiet")
		for _, item := range preview.Checks {
			if item.Status == "warn" || item.Status == "fail" || item.Status == "sugg" {
				cmd.PrintErrf("  %-4s  %s: %s\n",
					strings.ToUpper(item.Status),
					cleanText(item.Check),
					cleanText(item.Detail))
			}
		}

		cmd.PrintErrln("Review each suggested change. Enter keeps the current setting. Esc or /cancel stops review.")
	}

	if fix, _ := cmd.Flags().GetBool("fix"); fix || interactive {
		before := len(report.Checks)
		if err := report.repair(cmd, path, cfg); err != nil {
			report.fail("Repair", err.Error(), "Review the current profile and run doctor again.")
		}

		if interactive {
			if len(report.Checks) == before {
				cmd.PrintErrln("No automatic repairs available.")
			} else {
				cmd.PrintErrln("Review complete. Rechecking local settings...")
			}
		}

		current, status := recovery.OfflineProfile(path, defaultProfileBytes)
		if status != recoveryPresent || !sameDoctorProfile(cfg, current) {
			report.fail("Profile", "Profile changed during review.", "Check for concurrent edits and run doctor again.")
			return report.print(cmd.OutOrStdout(), format)
		}

		cfg.Runtime.Quiet, cfg.Telemetry = current.Runtime.Quiet, current.Telemetry
	}

	cfg = cfg.WithPools()
	localChecks(&report, cfg, format)
	if offline, _ := cmd.Flags().GetBool("offline"); offline {
		report.skip("Gateway", "Offline mode.")
	} else {
		report.gateway(cmd, cfg, nil)
	}

	if deep, _ := cmd.Flags().GetBool("deep"); deep {
		report.catalogs(cmd, cfg)
	} else {
		report.skip("Provider catalogs", "Use --deep to check configured providers without inference.")
	}

	return errors.Join(report.print(cmd.OutOrStdout(), format), cmd.Context().Err())
}

func sameDoctorProfile(before, after gateway.Config) bool {
	before.Runtime.Quiet, before.Telemetry = after.Runtime.Quiet, after.Telemetry
	// Saving a sparse profile materializes the gateway's implicit pools.
	return before.WithPools().Fingerprint() == after.WithPools().Fingerprint()
}

func (r *doctorReport) policyAndStorage(bundle diagnostics.Bundle) {
	r.missingLimits = bundle.Policy.Checks["inference_limits"] == "warning"
	for _, check := range []struct{ key, title, advice string }{
		{"listener_authentication", "Listener keys", "Configure api_keys before sharing the gateway."},
		{"listener_scopes", "Listener permissions", "Review per-user listener_access grants in interactive doctor with /fix."},
		{"inference_limits", "Inference limits", "Use /fix to review a per-user request limit for uncovered inference users."},
		{"persistent_admin", "Administrator", "Use /fix in interactive doctor to configure a persistent administrator."},
	} {
		switch bundle.Policy.Checks[check.key] {
		case "pass":
			r.pass(check.title, "Configured.")
		case "warning":
			r.warn(check.title, "Not fully configured.", check.advice)
		}
	}

	if bundle.Stores.Gaps == 0 {
		r.pass("Storage", fmt.Sprintf("%d files present, %d external dependencies. Vaults not unlocked.", bundle.Stores.Present, bundle.Stores.External))
	}

	for _, name := range slices.Sorted(maps.Keys(bundle.Stores.Components)) {
		state := bundle.Stores.Components[name]
		if state == "present" || state == "external" {
			continue
		}

		if name == "listener_owners" && state == "missing" {
			r.warn("Listener owners", "No owner records yet.", "Expected before first use. Verify ownership before backing up.")
			continue
		}

		r.fail("Storage", strings.ReplaceAll(name, "_", " ")+": "+state, "Check llmgw recovery inventory and restore missing files. Do not replace existing vaults.")
	}
}

func (r *doctorReport) routingAndPrivacy(cfg gateway.Config) {
	if name := cfg.OversizedPrompt(); name != "" {
		r.warn("Model prompts", name+" reaches the request byte limit.", "Shorten the text to leave room for messages and tool definitions.")
	} else {
		r.pass("Model prompts", "Individual prompt fragments fit within runtime.request_bytes.")
	}

	if cfg.Sessions != nil {
		if memory := cfg.Sessions.Memory; memory != nil && memory.Recall != nil && memory.Recall.IndexBytes > 0 {
			if memory.Recall.IndexBytes >= cfg.Sessions.QuotaBytes/2 {
				r.suggest("Memory vector index", "Index budget consumes at least half the assistant quota.", "Reduce sessions.memory.recall.index_bytes to leave room for primary state.")
			} else {
				r.pass("Memory vector index", "Bounded by the encrypted assistant quota.")
			}
		}
		if skills := cfg.Sessions.Skills; skills != nil && skills.SuggestionSpace != "" {
			if skills.MaxSkills > cfg.EmbeddingSpaces[skills.SuggestionSpace].MaxBatch {
				r.suggest("Skill suggestions", "Eligible skills may require several embedding batches.", "Check listener limits and local embedding capacity.")
			} else {
				r.pass("Skill suggestions", "Local name-only suggestions enabled.")
			}
		}
	}
	if cfg.Research != nil && cfg.Research.Web != nil {
		if reports := cfg.Research.Web.Reports; reports != nil && reports.MaxPlanningRounds > 0 {
			if reports.MaxPlanningRounds >= reports.MaxSources {
				r.suggest("Research planning", "Planning rounds can exceed remaining source slots.", "Lower research.web.reports.max_planning_rounds to limit extra charges.")
			} else {
				r.pass("Research planning", "Bounded, opt-in model planning enabled.")
			}
		}
	}

	enabled := 0
	now := time.Now()
	for _, model := range cfg.Models {
		if model.Disabled {
			continue
		}

		enabled++
		account := cfg.ProviderAccounts[model.Account]
		switch {
		case account.Disabled:
			r.warn("Provider account", model.Name+": disabled account.", "Review the registration or assign an enabled provider account.")
		case account.ExpiresAt != nil && !account.ExpiresAt.After(now):
			r.warn("Provider account", model.Name+": expired account.", "Renew or replace the configured account.")
		}
	}

	missing := diagnostics.MissingKeys(cfg)
	for _, key := range slices.Sorted(maps.Keys(missing)) {
		r.warn("Provider credentials", key+" missing for "+strings.Join(missing[key], ", ")+".",
			"Set this variable for the gateway or use doctor --interactive to review a private .env file.")
	}

	if enabled == 0 {
		r.fail("Routing", "No enabled models.", "Enable a model with llmgw setup.")
	} else {
		r.pass("Routing", fmt.Sprintf("%d enabled models, %d pools, %d provider accounts.",
			enabled,
			len(cfg.Pools),
			len(cfg.ProviderAccounts)))
	}

	settings := cfg.Runtime.WithDefaults()
	if !*settings.Quiet && !*settings.RequestUsage {
		r.suggest("Privacy", "Request logging is enabled.", "Review with /fix --suggestions or llmgw doctor --fix --suggestions.")
	}

	if cfg.Telemetry != nil {
		r.suggest("Privacy", "Optional telemetry is enabled.", "Review with /fix --suggestions or llmgw doctor --fix --suggestions.")
	}
}

func (r *doctorReport) workflows(cmd *cobra.Command, options workflow.Options, cfg gateway.Config, format string) {
	options.OnMissingProject = func(path string) {
		advice := "Use --dir with an existing project or update runtime.workflow_directory."
		if !cmd.Flags().Changed("dir") {
			advice += " Run llmgw doctor --fix to review directory creation."
		}
		r.warn("Workflow directory", "Missing "+path+"; skipped project checks.", advice)
		if format == "json" {
			cmd.PrintErrf("warning: workflow directory %s does not exist; skipping project checks. %s\n", path, advice)
		}
	}

	runner, err := workflow.Open(options, cfg, cfg.WorkflowModels())
	if err != nil {
		r.fail("Workflows", "Could not load the project or workflow settings.", "Check --dir and --team. Use llmgw workflows to inspect configuration errors.")
		return
	}

	if debug, _ := cmd.Flags().GetBool("debug"); debug || !cmd.Flags().Changed("debug") && *cfg.Runtime.WithDefaults().WorkflowDebug {
		cmd.PrintErrf("project=%s team=%s ecosystem=%s history=false\n", runner.Directory, runner.Team, runner.Ecosystem)
	}

	r.Workflows, r.Backends = runner.Names(), runner.BackendsStatus()
	r.Team, r.Ecosystem = runner.Team, runner.Ecosystem
	valid := 0
	for _, name := range r.Workflows {
		if _, err := runner.Plan(workflow.Request{Name: name}, true); err != nil {
			r.fail("Workflow "+name, "Definition failed validation.", "Inspect the definition with llmgw validate "+name+".")
			continue
		}

		valid++
	}

	if valid > 0 {
		r.pass("Workflows", fmt.Sprintf("%d definitions validated.", valid))
	}

	menu := cfg.Planner.ToolSelection.WithDefaults()
	if menu.DiscoveryPinned() {
		r.suggest("Tool selection", "Pinned tools can consume every discovery slot.",
			"Reduce always or raise max_tools in planner.tool_selection and its overrides.")
	} else if !*menu.Enabled {
		r.pass("Tool selection", "Disabled by configuration; compatible client tools are preserved.")
	} else if *menu.DiscoveryRounds == 0 && len(menu.Recovery) == 0 && len(menu.Always) == 0 {
		r.suggest("Tool selection", "No fallback tools or planned discovery for unmatched requests.",
			"Configure planner.tool_selection.recovery or set discovery_rounds above zero.")
	} else {
		r.pass("Tool selection", fmt.Sprintf("%d families, at most %d client tools per selection, %d overrides.",
			len(menu.Families),
			menu.MaxTools,
			len(menu.Rules)))
	}

	available := 0
	for i := range r.Backends {
		backend := &r.Backends[i]
		backend.Args, backend.Command = nil, ""
		switch backend.Problem {
		case "":
			available++
		case "disabled":
			continue
		default:
			if !strings.HasPrefix(backend.Problem, "missing ") {
				r.warn("Backend "+backend.Name, backend.Problem, "Check the workflow backend configuration and PATH.")
			}
		}
	}

	if available > 0 {
		r.pass("Workflow backends", fmt.Sprintf("%d passed local checks; none executed.", available))
	}
}

func (r *doctorReport) gateway(cmd *cobra.Command, cfg gateway.Config, healthKey *memguard.Enclave) {
	chat := newConversation(cfg)
	paths := []string{"/v1/models"}
	chat.token = healthKey
	if chat.token == nil && (cmd.Flags().Changed("api-key-file") || cmd.Flags().Changed("api-key-env")) {
		token, err := clientToken(cmd)
		if err != nil {
			r.retryHealth = true
			r.fail("Gateway", "Could not read the listener key.", "Check --api-key-file or --api-key-env.")
			return
		}

		chat.token = token
	}

	if chat.token != nil {
		paths = []string{"/livez", "/readyz"}
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(chat.settings.ProbeTimeout))
	defer cancel()
	for _, path := range paths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cfg.Listen+path, nil)
		if err != nil {
			r.fail("Gateway", "Invalid local address.", "Check the listen setting.")
			return
		}

		resp, err := chat.send(req)
		if err != nil {
			r.unverified = true
			if errors.Is(err, context.DeadlineExceeded) {
				r.warn("Gateway", "Timed out at "+cfg.Listen+".", "Check the running service and runtime.probe_timeout.")
			} else {
				r.gatewayDown = errors.Is(err, connectionRefused)
				r.warn("Gateway", "No response at "+cfg.Listen+".", "Start llmgw serve or use /fix to review gateway activation.")
			}

			return
		}

		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			if path == "/v1/models" {
				if id := resp.Header.Get(gateway.ConfigHeader); id == "" {
					r.unverified = true
					r.warn("Gateway", "An HTTP server responded without the gateway profile header.", "Check the configured listen address and port.")
				} else if id != cfg.Fingerprint() {
					r.warn("Gateway", "Running profile differs from disk.", "Check pending changes with llmgw status.")
				} else {
					r.pass("Gateway", "Local API responding at "+cfg.Listen+".")
				}
			} else {
				r.pass("Gateway "+path, "HTTP 200.")
			}
		case http.StatusForbidden, http.StatusUnauthorized:
			r.unverified = true
			r.retryHealth = true
			if chat.token != nil {
				r.fail("Gateway", "Listener rejected the supplied key.", "Verify the key and its health:read permission.")
				return
			}

			r.warn("Gateway", fmt.Sprintf("Listener responded with HTTP %d; health not verified.", resp.StatusCode), "Use /fix for a session-only health:read key, or supply --api-key-file or --api-key-env.")
			return

		case http.StatusNotFound:
			r.unverified = true
			if chat.token == nil {
				r.warn("Gateway", "Listener does not expose "+path+".", "Check that this address serves the llmgw API.")
				return
			}

			r.missingHealth = path
			r.warn("Gateway", "Listener does not expose "+path+".", "Use /fix to activate health:read access and review a gateway restart.")
			return

		default:
			r.fail("Gateway "+path, fmt.Sprintf("HTTP %d.", resp.StatusCode), "Check service status and whether the gateway is draining.")
			return
		}
	}
}

func (r *doctorReport) catalogs(cmd *cobra.Command, cfg gateway.Config) {
	type endpoint struct{ url, protocol, account, keyEnv string }
	cache := make(map[endpoint]map[string]bool)
	var opened, unlocked bool
	for _, model := range cfg.Models {
		if model.Disabled || cmd.Context().Err() != nil {
			continue
		}

		label := "Catalog " + model.Name
		if err := cfg.CheckDiscovery(model.Name); err != nil {
			r.skip(label, err.Error())
			continue
		}

		account := cfg.ProviderAccounts[model.Account]
		if account.Disabled || account.ExpiresAt != nil && !account.ExpiresAt.After(time.Now()) {
			r.skip(label, "Provider account is disabled or expired.")
			continue
		}

		if account.OAuth != nil {
			r.skip(label, "OAuth discovery could refresh credentials. Use llmgw models --discover explicitly.")
			continue
		}

		if account.Vault {
			if !opened {
				opened = true
				unlocked = bindProviders(cmd, &cfg) == nil
			}

			if !unlocked {
				r.fail(label, "Provider vault unavailable.", "Check provider unlock material.")
				continue
			}
		}

		key := endpoint{model.BaseURL, model.Protocol, model.Account, model.KeyEnv}
		catalog, found := cache[key]
		if !found {
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(cfg.Runtime.WithDefaults().ProbeTimeout))
			items, err := cfg.DiscoverModels(ctx, model.Name)
			cancel()
			if err == nil {
				catalog = make(map[string]bool, len(items))
				for _, item := range items {
					catalog[item.ID] = true
				}
			}

			cache[key] = catalog
		}

		switch {
		case catalog == nil:
			r.fail(label, "Catalog request failed.", "Check access, credentials and endpoint with llmgw models --discover "+model.Name+".")
		case catalog[model.Model]:
			r.pass(label, "Registered model advertised.")
		default:
			r.warn(label, "Registered model not advertised.", "Review the model ID or deployment alias.")
		}
	}
}

func (r *doctorReport) repair(cmd *cobra.Command, path string, cfg gateway.Config) error {
	interactive, _ := cmd.Flags().GetBool("interactive")
	var ui *terminalUI
	if interactive {
		ui = newTerminalUI(cmd.InOrStdin(), cmd.ErrOrStderr())
	}

	input := bufio.NewScanner(cmd.InOrStdin())
	var promptErr error
	confirm := func(action string) bool {
		if promptErr != nil || cmd.Context().Err() != nil {
			return false
		}

		var approved bool
		approved, promptErr = ui.confirm(cmd.Context(), "Doctor", filepath.Base(path), action, input, cmd.ErrOrStderr())
		return approved && promptErr == nil && cmd.Context().Err() == nil
	}

	dir := cfg.Runtime.WorkflowDirectory
	if !cmd.Flags().Changed("dir") && dir != "" && recovery.Path(dir, true) == "missing" {
		if confirm("Create the configured workflow directory " + dir + "?") {
			if err := diagnostics.CreateWorkspace(path, cfg, defaultProfileBytes); err != nil {
				r.fail("Workflow repair", err.Error(), "Check directory permissions and the configured path before retrying.")
			} else {
				r.pass("Repair", "Created the configured workflow directory.")
			}
		} else {
			r.skip("Repair", "Workflow directory unchanged.")
		}
	}

	var plan diagnostics.Plan
	if suggestions, _ := cmd.Flags().GetBool("suggestions"); suggestions {
		var err error
		plan, err = diagnostics.Repair(path, "", defaultProfileBytes, nil)
		if err != nil {
			return err
		}
	}

	if len(plan.Changes) != 0 {
		if confirm("Back up the profile and " + strings.Join(plan.Changes, ", ") + "?") {
			_, err := diagnostics.Repair(path, plan.Revision, defaultProfileBytes, func(current gateway.Config) error {
				if cfg.Fingerprint() != current.Fingerprint() {
					return errors.New("profile changed after authorization")
				}

				return nil
			})
			if err != nil {
				return err
			}

			r.pass("Repair", "Profile updated. Restart the gateway. Backup: "+path+"."+plan.Revision+".bak")
		} else {
			r.skip("Repair", "Privacy settings unchanged.")
		}
	}

	if errors.Is(promptErr, io.EOF) {
		if interactive {
			r.skip("Repair", "Review canceled. No further changes made.")
		}

		return nil
	}

	return promptErr
}
