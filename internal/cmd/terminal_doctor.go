package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/awnumar/memguard"
	"github.com/charmbracelet/x/ansi"
	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/diagnostics"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/spf13/cobra"
)

func bindEnvironment(cmd *cobra.Command, cfg *gateway.Config) error {
	if !cmd.Flags().Changed("env-file") {
		return nil
	}

	path, _ := cmd.Flags().GetString("env-file")
	env, err := diagnostics.ReadEnvironment(path, false)
	if err != nil {
		return err
	}

	env.Bind(cfg)
	return nil
}

type reviewStep struct {
	title        string
	apply        func() error
	retryHealth  bool
	healthReview bool
	gateway      string
	control      string
	newUser      bool
}

type doctorScreen struct {
	cmd            *cobra.Command
	options        workflow.Options
	cfg            gateway.Config
	report         doctorReport
	offline        bool
	deep           bool
	allowed        bool
	busy           string
	status         string
	recheck        bool
	initial        bool
	mapping        bool
	picker         *grantPicker
	preview        string
	adminKeyOption string
	healthPrompt   bool
	controlCode    bool
	temporary      *temporaryGateway
	manageService  func(context.Context, string, bool) error
	activated      bool
	retryingHealth bool
	healthRetries  int
	limitPrompt    bool
	healthKey      *memguard.Enclave
	autoHealth     string
	probe          sync.Mutex
	steps          []reviewStep
	yes            bool
	env            *diagnostics.Environment
	keys           []string
	values         map[string]string
	chat           *conversation
	login          bool
	talking        bool
	page           string
	log            []string
	dialog         []string
	reader         *markdownReader
	autoRead       bool
	chatRows       []string
	chatWidth      int
	chatCount      int
	input          []rune
	cursor         int
	scroll         int
	width          int
	height         int
}

func (ui *terminalUI) doctor(cmd *cobra.Command, options workflow.Options) error {
	ctx, cancel := context.WithCancel(cmd.Context())
	cmd.SetContext(ctx)
	screen := newDoctorScreen(cmd, options)
	screen.autoRead = true
	defer screen.printAdminReminder(cmd.ErrOrStderr())
	// Once Bubble Tea owns the terminal, nested checks must not read keys or
	// print over the view. Explicit file/environment credentials still work.
	cmd.SetIn(strings.NewReader(""))
	cmd.SetErr(io.Discard)
	defer screen.clearInput()
	defer screen.discardValues()
	program := tea.NewProgram(screen, tea.WithContext(cmd.Context()), tea.WithInput(ui.input), tea.WithOutput(ui.output))
	_, err := program.Run()
	cancel()
	// A terminal exit can race a running check. Wait for its key revocation.
	screen.probe.Lock()
	defer screen.probe.Unlock()
	screen.temporary.stop()
	if err != nil {
		return err
	}

	return screen.report.print(io.Discard, "quiet")
}

func adminKeyOption(profile string) string {
	return `--admin-key-file "` + cleanText(diagnostics.AdminKeyPath(profile)) + `"`
}

func doctorAdminAdvice(cmd *cobra.Command, cfg gateway.Config, profile string) string {
	admin := cfg.Admin
	if admin == nil || admin.Mode != adminauth.Vault || admin.Vault == nil ||
		admin.Vault.Vault != filepath.Join(profile+".admin", "admin.vault") ||
		recovery.File(diagnostics.AdminKeyPath(profile)) != recoveryPresent {
		return "Supply local administrator proof with --admin-key-file."
	}

	advice := "For the administrator key saved by doctor, restart with " + adminKeyOption(profile)
	if !cmd.Flags().Changed("admin-key-file") {
		cmd.PrintErrln(advice)
	}

	return advice
}

func (s *doctorScreen) printAdminReminder(out io.Writer) {
	if s.adminKeyOption != "" {
		fmt.Fprintln(out, "Administrator key saved. For future commands use", s.adminKeyOption)
	}
}

func newDoctorScreen(cmd *cobra.Command, options workflow.Options) *doctorScreen {
	s := &doctorScreen{cmd: cmd, options: options, width: 80, height: 24, page: "Report", manageService: activateProfileService}
	s.offline, _ = cmd.Flags().GetBool("offline")
	s.deep, _ = cmd.Flags().GetBool("deep")
	cfg, status := recovery.OfflineProfile(options.Profile, defaultProfileBytes)
	if status != recoveryPresent {
		s.report.fail("Profile", status+": "+options.Profile, "Check --config or run llmgw setup.")
		return s
	}

	local := cfg
	if cfg.Admin != nil {
		admin := *cfg.Admin
		admin.CLIBrowser = false
		local.Admin = &admin
	}

	advice := doctorAdminAdvice(cmd, local, options.Profile)
	if browser, _ := cmd.Flags().GetBool("admin-browser"); browser || authorizeAdmin(cmd, local) != nil {
		s.report.fail("Administration", "Local administrator authorization required.", advice)
		return s
	}

	if err := bindEnvironment(cmd, &cfg); err != nil {
		s.report.fail("Provider credentials", err.Error(), "Check --env-file and restart doctor.")
		return s
	}

	s.cfg, s.allowed = cfg, true
	if !s.offline {
		s.temporary = new(temporaryGateway)
	}

	return s
}

func (s *doctorScreen) Init() tea.Cmd {
	if !s.allowed {
		s.status = "Resolve the error and restart doctor. /exit to close."
		return nil
	}

	s.initial = true
	return s.check(s.deep)
}

func (s *doctorScreen) current() bool {
	cfg, state := recovery.OfflineProfile(s.options.Profile, defaultProfileBytes)
	return state == recoveryPresent && cfg.Fingerprint() == s.cfg.Fingerprint()
}

func (s *doctorScreen) check(deep bool) tea.Cmd {
	s.page, s.scroll = "Report", 0
	s.busy = "Checking profile and gateway..."
	if deep {
		s.busy = "Checking profile, gateway and provider catalogs..."
	}

	cfg, options, healthKey, autoHealth := s.gatewayConfig().WithPools(), s.options, s.healthKey, s.autoHealth
	return func() tea.Msg {
		var report doctorReport
		if !s.current() {
			report.fail("Profile", "Profile changed during the session.", "Restart doctor to review it.")
			return report
		}

		report.pass("Installation", fmt.Sprintf("llmgw %s (%s/%s)", version, runtime.GOOS, runtime.GOARCH))
		report.pass("Profile", options.Profile)
		report.policyAndStorage(diagnostics.Doctor(options.Profile, defaultProfileBytes))
		report.routingAndPrivacy(cfg)
		workflowDefaults(s.cmd, &options, cfg.Runtime.WithDefaults())
		report.workflows(s.cmd, options, cfg, "quiet")
		switch {
		case s.offline:
			report.skip("Gateway", "Offline mode.")
		case autoHealth != "":
			s.probeGateway(&report, cfg, autoHealth)
		default:
			report.gateway(s.cmd, cfg, healthKey)
		}

		if s.offline {
			report.skip("Provider catalogs", "Offline mode.")
		} else if deep {
			report.catalogs(s.cmd, cfg)
		} else {
			report.skip("Provider catalogs", "Use /check --deep to check catalogs without inference.")
		}

		return report
	}
}

func (s *doctorScreen) probeGateway(report *doctorReport, cfg gateway.Config, username string) {
	s.probe.Lock()
	defer s.probe.Unlock()
	if s.cmd.Context().Err() != nil {
		report.skip("Gateway", "Check canceled.")
		return
	}

	if !s.current() || cfg.APIKeys == nil || cfg.APIKeys.UnlockFile == "" || cfg.ListenerAccess.HealthUser() != username {
		report.retryHealth = true
		report.fail("Gateway", "Dedicated health user or listener vault settings changed.", "Review listener access and restart doctor.")
		return
	}

	store, err := cfg.APIKeys.Open(nil)
	if err != nil {
		report.retryHealth = true
		report.fail("Gateway", "Cannot unlock the listener vault.", "Check the unlock file or supply an existing health key.")
		return
	}

	err = store.WithProbeKey(username, func(token []byte) {
		report.gateway(s.cmd, cfg, memguard.NewEnclave(token))
	})
	if err != nil {
		report.retryHealth = true
		report.fail("Gateway", err.Error(), "Check the listener vault and key list before retrying.")
	}
}

func (s *doctorScreen) generationOffer() string {
	if s.cfg.APIKeys == nil || s.cfg.APIKeys.UnlockFile == "" {
		return ""
	}

	if user := s.cfg.ListenerAccess.HealthUser(); user != "" {
		return "Generate a temporary key for " + user + " on each check this session. Revoked after each check; expires in one minute."
	}

	return "Review adding a dedicated health-only username first. Requires a gateway restart. Each temporary key is revoked after the check."
}

func (s *doctorScreen) generateHealth() tea.Cmd {
	if !s.healthPrompt || !s.allowed || s.offline || s.generationOffer() == "" || !s.current() {
		s.status = "Cannot generate a key. Check the profile and listener unlock file."
		return nil
	}

	if user := s.cfg.ListenerAccess.HealthUser(); user != "" {
		s.healthPrompt, s.healthKey, s.autoHealth = false, nil, user
		s.note("Using a new temporary health key for " + user + " on each check this session.")
		return s.checkHealth()
	}

	if err := s.previewHealthUser(true); err != nil {
		s.status = "Cannot prepare a health-only user: " + err.Error()
	}

	return nil
}

func (s *doctorScreen) previewHealthUser(generate bool) error {
	// Never grant permissions to a pre-existing username or unassigned key.
	username := "doctor-health-" + rand.Text()
	change := diagnostics.AccessChange{Users: map[string][]string{username: {"health:read"}}}
	if err := s.previewAccess(change); err != nil {
		return err
	}

	s.healthPrompt = false
	if generate {
		s.preview += "\n\nAfter restart, each check this session will issue a one-minute key and revoke it immediately after the probes."
	} else {
		s.preview += "\n\nRestart the gateway manually before retrying with a key for this user."
	}

	step := &s.steps[0]
	apply := step.apply
	step.apply = func() error {
		if err := apply(); err != nil {
			return err
		}

		// Do not send a new credential to the listener running the old policy.
		s.recheck = false
		if generate {
			s.healthKey, s.autoHealth = nil, username
			s.note("Restart the gateway to activate the health-only user.")
			s.restartGuide(false)
		} else {
			s.note("Restart the gateway, then use a health key for " + username + ".")
			s.restartGuide(true)
		}

		return nil
	}

	return nil
}

func (s *doctorScreen) restartGuide(newUser bool) {
	reason := "An effective health:read grant is already configured."
	if s.cfg.APIKeys == nil {
		reason = "Configure listener keys and health:read access first, then restart doctor."
	}

	listen := s.gatewayConfig().Listen
	title := "Activate health checks at " + listen + "? "
	if s.report.missingHealth != "" {
		title = s.report.missingHealth + " is missing at " + listen + ". "
	}

	title += reason + " Restart the gateway with " + s.options.Profile + " to activate health checks, or retry after a manual restart."
	if !newUser {
		s.steps = append(s.steps, reviewStep{title: title, gateway: "restart", retryHealth: true})
		return
	}

	s.steps = append(s.steps, reviewStep{title: title + " Choose a health key now?", gateway: "restart", newUser: true, apply: func() error {
		s.healthPrompt = true
		return nil
	}})
}

func (s *doctorScreen) checkHealth() tea.Cmd {
	s.retryingHealth = s.report.missingHealth != ""
	return s.check(s.deep)
}

func (s *doctorScreen) noteHealthRetry(keyAdvice string) {
	s.healthRetries++
	prefix := fmt.Sprintf("Health retry %d: ", s.healthRetries)
	if path := s.report.missingHealth; path != "" && !s.report.retryHealth {
		s.note(prefix + path + " returned HTTP 404 at " + s.gatewayConfig().Listen + ".")
		return
	}

	var results []string
	for _, item := range s.report.Checks {
		switch item.Check {
		case "Gateway":
			results = append(results, item.Detail)
		case "Gateway /livez", "Gateway /readyz":
			results = append(results, strings.TrimPrefix(item.Check, "Gateway ")+": "+item.Detail)
		}
	}

	if len(results) == 0 {
		s.note(prefix + "Could not check the gateway. Review the profile findings.")
		return
	}

	if keyAdvice != "" {
		results = append(results, keyAdvice)
	} else if s.report.retryHealth {
		results = append(results, "Use /fix to retry.")
	}

	s.note(prefix + strings.Join(results, " "))
}

func (s *doctorScreen) guideMissingHealth() {
	if s.cfg.APIKeys == nil || s.cfg.ListenerAccess.HasHealthGrant() {
		s.restartGuide(false)
		return
	}

	title := fmt.Sprintf("%s is missing at %s. No user has effective health:read access. Review adding a dedicated health-only user?",
		s.report.missingHealth,
		s.gatewayConfig().Listen)
	s.steps = append(s.steps, reviewStep{title: title, healthReview: true, apply: func() error {
		if s.cfg.ListenerAccess.HasHealthGrant() {
			s.restartGuide(false)
			return nil
		}

		return s.previewHealthUser(false)
	}})
}

func (s *doctorScreen) guideLimits() {
	users := s.cfg.ListenerAccess.MissingInferenceLimits()
	if len(users) == 0 {
		return
	}

	title := fmt.Sprintf("Inference limits: review one request limit for each of %d uncovered users?", len(users))
	s.steps = append(s.steps, reviewStep{title: title, apply: func() error {
		s.limitPrompt = true
		s.preview = "Users without an inference limit:\n" + strings.Join(users, ", ") +
			"\n\nEach user gets a separate allowance. Existing limits and profiles are unchanged."
		s.status = "Enter requests/window, for example 60/1m or 100/30s."
		return nil
	}})
}

func (s *doctorScreen) previewLimits(text string) error {
	requests, window, _ := strings.Cut(text, "/")
	count, countErr := strconv.Atoi(strings.TrimSpace(requests))
	duration, durationErr := units.ParseDuration(strings.TrimSpace(window))
	if countErr != nil || count <= 0 || durationErr != nil || duration <= 0 {
		return errors.New("enter positive requests/window, for example 60/1m")
	}

	limit := &gateway.ListenerLimit{Requests: count, Window: units.Duration(duration)}
	return s.previewAccess(diagnostics.AccessChange{Limit: limit})
}

func (s *doctorScreen) note(text string) {
	s.status = text
	s.log = append(s.log, text)
}

func (s *doctorScreen) review(all, suggestions bool) {
	path := s.options.Profile
	s.steps, s.yes, s.recheck = nil, false, false
	s.status = ""
	dir := s.cfg.Runtime.WorkflowDirectory
	if all && !s.cmd.Flags().Changed("dir") && dir != "" && recovery.Path(dir, true) == "missing" {
		s.steps = append(s.steps, reviewStep{title: "Create the configured workflow directory " + dir + "?", apply: func() error {
			if err := diagnostics.CreateWorkspace(path, s.cfg, defaultProfileBytes); err != nil {
				return err
			}

			s.note("Created " + dir)
			s.recheck = true
			return nil
		}})
	}

	if suggestions {
		plan, err := diagnostics.Repair(path, "", defaultProfileBytes, nil)
		if err != nil {
			s.note("Could not preview privacy changes. Check the profile.")
		} else if len(plan.Changes) > 0 {
			title := "Back up the profile and " + strings.Join(plan.Changes, ", ") + "?"
			s.steps = append(s.steps, reviewStep{title: title, apply: func() error {
				_, err := diagnostics.Repair(path, plan.Revision, defaultProfileBytes, func(current gateway.Config) error {
					if current.Fingerprint() != s.cfg.Fingerprint() {
						return errors.New("profile changed")
					}

					return nil
				})
				if err != nil {
					return errors.New("privacy repair refused; check the profile and backup destination")
				}

				updated, state := recovery.OfflineProfile(path, defaultProfileBytes)
				if state != recoveryPresent || !sameDoctorProfile(s.cfg, updated) {
					return errors.New("profile changed; restart doctor")
				}

				s.cfg.Runtime.Quiet, s.cfg.Telemetry = updated.Runtime.Quiet, updated.Telemetry
				s.cfg = s.cfg.WithPools()
				s.note("Restart the gateway. Backup: " + path + "." + plan.Revision + ".bak")
				s.recheck = true
				return nil
			}})
		}
	}

	if len(diagnostics.MissingKeys(s.cfg)) != 0 {
		file := filepath.Join(filepath.Dir(path), ".env")
		title := "Use or create " + file + " for missing provider keys? Plaintext; only absent names will be added."
		s.steps = append(s.steps, reviewStep{title: title, apply: func() error {
			if strings.EqualFold(path, file) || s.cfg.CheckArchivePath(file) != nil {
				return errors.New("environment file conflicts with a protected path")
			}

			env, err := diagnostics.ReadEnvironment(file, true)
			if err != nil {
				return err
			}

			s.env, s.keys, s.values = env, env.Absent(s.cfg), make(map[string]string)
			if len(s.keys) == 0 {
				return s.useEnvironment()
			}

			return nil
		}})
	}

	if all && s.cfg.APIKeys != nil && s.cfg.ListenerAccess == nil {
		s.steps = append(s.steps, reviewStep{title: "Configure per-user listener permissions? You will review the complete mapping before saving.", apply: func() error {
			s.startGrants()
			return nil
		}})
	}

	if all && (s.cfg.Admin == nil || s.cfg.Admin.WithDefaults().Mode == adminauth.Ephemeral) {
		s.steps = append(s.steps, reviewStep{title: "Review switching to a persistent administrator vault?", apply: func() error {
			return s.previewAccess(diagnostics.AccessChange{Admin: true})
		}})
	}

	if all {
		s.guideLimits()
	}

	if all && s.report.gatewayDown && !s.offline {
		s.guideActivation()
	} else if all && s.report.missingHealth != "" && !s.offline {
		s.guideMissingHealth()
	} else if all && s.report.retryHealth && !s.offline {
		s.steps = append(s.steps, reviewStep{title: "Retry gateway health with an existing or automatically generated health:read key? Chat credentials are separate.", healthReview: true, apply: func() error {
			s.healthPrompt = true
			return nil
		}})
	}

	if len(s.steps) == 0 {
		s.status = "No repairs to offer. /help for commands."
	}
}

func (s *doctorScreen) previewAccess(change diagnostics.AccessChange) error {
	if !s.current() {
		return errors.New("profile changed; restart doctor")
	}

	path := s.options.Profile
	plan, err := change.Repair(path, "", defaultProfileBytes, nil)
	if err != nil {
		return err
	}

	s.scroll = 0
	s.preview = strings.Join(plan.Changes, "\n") + "\n\nBackup: " + path + "." + plan.Revision + ".bak"
	title := "Back up and enable deny-by-default access? Unlisted users and unassigned keys lose access after restart."
	if change.Admin {
		title = "Back up and enable the new administrator vault? Restart required. Keep the private key for --admin-key-file."
	} else if change.Limit != nil {
		title = "Back up and apply these inference limits? Restart required."
	} else if s.cfg.ListenerAccess != nil {
		title = "Back up and update these listener grants? Restart required."
	}

	step := reviewStep{title: title, apply: func() error {
		_, err := change.Repair(path, plan.Revision, defaultProfileBytes, func(current gateway.Config) error {
			if current.Fingerprint() != s.cfg.Fingerprint() {
				return errors.New("profile changed after authorization")
			}

			return nil
		})
		if err != nil {
			return err
		}

		s.note("Backup: " + path + "." + plan.Revision + ".bak")
		updated, status := recovery.OfflineProfile(path, defaultProfileBytes)
		if status != recoveryPresent || updated.WithPools().Fingerprint() != plan.Expected {
			s.allowed = false
			s.cancel()
			return errors.New("cannot verify the saved profile; restart doctor")
		}

		s.cfg = s.cfg.WithPools()
		if change.Admin {
			s.cfg.Admin = updated.Admin
			s.adminKeyOption = adminKeyOption(path)
			s.note("Administrator configured. Restart the gateway. For administration use " + s.adminKeyOption)
			s.status = "Administrator configured. Restart the gateway."
		} else {
			s.cfg.ListenerAccess = updated.ListenerAccess
			if change.Limit != nil {
				s.note("Inference limits saved. Restart the gateway to apply them.")
			} else {
				s.note("Listener grants saved. Restart the gateway to apply them.")
			}
		}

		s.recheck = true
		return nil
	}}
	s.steps = append([]reviewStep{step}, s.steps...)
	return nil
}

func (s *doctorScreen) listenerMapping(text string) error {
	users := make(map[string][]string)
	for entry := range strings.SplitSeq(text, ";") {
		name, scopes, ok := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		if !ok || users[name] != nil || name == "" {
			return errors.New("use one entry per username: alice=*; monitor=role:monitor")
		}

		if strings.TrimSpace(scopes) == "-" {
			users[name] = []string{}
			continue
		}

		for scope := range strings.SplitSeq(scopes, ",") {
			users[name] = append(users[name], strings.TrimSpace(scope))
		}
	}

	return s.previewAccess(diagnostics.AccessChange{Users: users})
}

func (s *doctorScreen) useEnvironment() error {
	defer s.discardValues()
	if err := s.env.Append(s.cfg, s.values); err != nil {
		return err
	}

	s.env.Bind(&s.cfg)
	s.recheck = true
	path := filepath.Join(filepath.Dir(s.options.Profile), ".env")
	s.note(`For future runs: llmgw serve --env-file "` + path + `"`)
	return nil
}

func (s *doctorScreen) discardValues() {
	clear(s.values)
	s.env, s.keys, s.values = nil, nil, nil
}

func (s *doctorScreen) clearInput() {
	clear(s.input)
	s.input, s.cursor = nil, 0
}

func (s *doctorScreen) cancel() {
	s.clearInput()
	s.discardValues()
	s.steps, s.yes, s.login, s.talking = nil, false, false, false
	s.healthPrompt, s.mapping, s.limitPrompt = false, false, false
	s.controlCode = false
	s.picker = nil
	s.preview = ""
	s.page, s.scroll = "Report", 0
	s.status = "Back to diagnostics. /help for commands."
}

type doctorAnswerMsg struct {
	answer   string
	err      error
	useNotes bool
}

func (s *doctorScreen) startChat() {
	if s.offline {
		s.status = "Chat is unavailable with --offline."
		return
	}

	if s.chat == nil {
		s.chat = newConversation(s.gatewayConfig())
		s.chat.api, s.chat.out = gateway.ChatAPI, io.Discard
	}

	if s.chat.token == nil && (s.cmd.Flags().Changed("api-key-env") || s.cmd.Flags().Changed("api-key-file")) {
		token, err := clientToken(s.cmd)
		if err != nil {
			s.status = "Cannot read the specified listener key."
			return
		}

		s.chat.token = token
	}

	s.login = s.cfg.APIKeys != nil && s.chat.token == nil
	s.talking, s.page, s.scroll = !s.login, "Chat", 0
	s.status = "Chat does not include doctor findings. Inference may incur charges. /back returns."
	if s.canRecallNotes() {
		s.status = "/notes QUESTION sends matching private notes to the routed model for one message. /help for commands."
	}
}

func (s *doctorScreen) canRecallNotes() bool {
	if !s.temporary.running() || s.cfg.Sessions == nil || s.cfg.Sessions.Memory == nil {
		return false
	}

	recall := s.cfg.Sessions.Memory.Recall
	return recall != nil && recall.AllowActive && recall.AllowAttach
}

func (s *doctorScreen) submit() tea.Cmd {
	text := string(s.input)
	s.clearInput()
	if s.mapping && !strings.HasPrefix(text, "/") {
		if s.picker != nil {
			text = s.picker.assignment()
		} else if !strings.Contains(text, "=") {
			s.selectListener(strings.TrimSpace(text))
			return nil
		}
	}

	return s.submitLine(text, strings.ToLower(strings.TrimSpace(text)))
}

func (s *doctorScreen) submitLine(text, command string) tea.Cmd {
	switch command {
	case "/q", "/quit", "/exit":
		s.discardValues()
		return tea.Quit
	case "/cancel", "/back":
		s.cancel()
		if s.recheck && s.busy == "" {
			return s.check(s.deep)
		}

		return nil
	}

	if s.busy != "" {
		return nil
	}

	if s.controlCode {
		return s.changeGateway("serve", text)
	}

	if command == "/temporary" && s.canStartTemporary() {
		s.reviewGateway("temporary")
		return nil
	}

	if len(s.steps) > 0 && s.steps[0].gateway != "" && !s.limitPrompt && !s.healthPrompt && !s.mapping && len(s.keys) == 0 {
		switch command {
		case "/serve", "/service", "/temporary":
			s.reviewGateway(strings.TrimPrefix(command, "/"))
			return nil
		}
	}

	if len(s.steps) != 0 && !s.mapping && !s.healthPrompt && !s.limitPrompt && len(s.keys) == 0 && strings.HasPrefix(command, "/") {
		s.cancel()
		if s.recheck && !strings.HasPrefix(command, "/check") {
			s.status = "Rechecking approved changes. Repeat the command when ready."
			return s.check(s.deep)
		}
	}

	switch {
	case s.limitPrompt:
		if err := s.previewLimits(text); err != nil {
			s.status = "Cannot prepare inference limits: " + err.Error()
			return nil
		}

		s.limitPrompt = false
		s.status = "Review each affected username before saving."

	case s.healthPrompt:
		if command == "/generate" {
			return s.generateHealth()
		}

		s.healthPrompt = false
		if text == "" || strings.ContainsAny(text, " \r\n\t") {
			s.status = "Health key unchanged. Use /fix to retry."
			if !s.recheck {
				return nil
			}
		} else {
			s.autoHealth = ""
			s.healthKey = memguard.NewEnclave([]byte(text))
			s.status = "Health key is held for this session only."
			return s.checkHealth()
		}

		return s.check(s.deep)

	case s.mapping:
		if err := s.listenerMapping(text); err != nil {
			s.status = "Invalid mapping: " + err.Error()
			return nil
		}

		s.mapping, s.picker = false, nil
		s.status = "Check every grant before enabling deny-by-default access."

	case s.login:
		if text == "" || strings.ContainsAny(text, " \r\n\t") {
			s.cancel()
		} else {
			s.chat.token = memguard.NewEnclave([]byte(text))
			s.login, s.talking = false, true
		}

	case len(s.keys) != 0:
		if text != "" {
			s.values[s.keys[0]] = text
		}

		s.keys = s.keys[1:]
		if len(s.keys) == 0 {
			if len(s.values) == 0 {
				if err := s.useEnvironment(); err != nil {
					s.note(err.Error())
				}

				return s.check(s.deep)
			}

			save := reviewStep{title: fmt.Sprintf("Save %d new plaintext provider key(s) to .env?", len(s.values)), apply: s.useEnvironment}
			s.steps = append([]reviewStep{save}, s.steps...)
		}

	case len(s.steps) > 0:
		if command != "" && !slices.Contains([]string{"yes", "y", "no", "n"}, command) {
			s.status = "Choose Yes or No, or press Esc to leave review."
			return nil
		}

		step := s.steps[0]
		s.steps = s.steps[1:]
		s.preview, s.scroll = "", 0
		yes := command == "yes" || command == "y" || command == "" && s.yes
		s.yes = false
		if yes {
			if !s.current() {
				s.cancel()
				s.status = "Profile changed. Restart doctor before making changes."
				return nil
			}

			if step.control == "serve" {
				s.controlCode = true
				s.status = "Enter the private one-use code from the serve terminal."
				return nil
			}

			if step.control != "" {
				return s.changeGateway(step.control, "")
			}

			if step.retryHealth {
				s.activated = true
				return s.checkHealth()
			}

			if err := step.apply(); err != nil {
				s.note("Repair failed: " + err.Error())
			}
		} else {
			s.discardValues()
			s.status = "Skipped. No changes made for this step."
		}

		if len(s.steps) == 0 && len(s.keys) == 0 && !s.mapping && !s.healthPrompt && !s.limitPrompt && s.recheck {
			return s.check(s.deep)
		}

	case command == "/help":
		s.page, s.scroll = "Help", 0

	case command == "/all", command == "/issues", command == "/log":
		s.page = map[string]string{"/all": "Report", "/issues": "Issues", "/log": "Activity"}[command]
		s.scroll, s.talking = 0, false

	case !s.allowed:
		s.status = "Restart doctor with a valid profile and local administrator authorization."

	case command == "/access":
		s.cancel()
		s.startGrants()

	case command == "/check" || strings.HasPrefix(command, "/check "):
		option := strings.TrimSpace(strings.TrimPrefix(command, "/check"))
		if option != "" && option != "--deep" {
			s.status = "Usage: /check [--deep]"
			return nil
		}

		if option == "--deep" && s.offline {
			s.status = "Provider checks are disabled by --offline. Restart doctor without --offline."
			return nil
		}

		s.talking = false
		s.status = ""
		return s.check(s.deep || option == "--deep")

	case command == "/fix" || strings.HasPrefix(command, "/fix ") || command == "/env":
		option := strings.TrimSpace(strings.TrimPrefix(command, "/fix"))
		if command != "/env" && option != "" && option != "--suggestions" {
			s.status = "Usage: /fix [--suggestions]"
			return nil
		}

		s.cancel()
		s.review(command != "/env", option == "--suggestions")

	case command == "/chat":
		s.startChat()

	case s.talking && command == "/read":
		for i := len(s.dialog) - 1; i >= 0; i-- {
			if answer, ok := strings.CutPrefix(s.dialog[i], "llmgw   "); ok {
				s.reader = newMarkdownReader(answer, s.width, s.height)
				return nil
			}
		}

		s.status = "No reply to read yet."

	case command == "":
		return nil

	case s.talking && (command == "/notes" || strings.HasPrefix(command, "/notes ")):
		question := strings.TrimSpace(strings.TrimSpace(text)[len("/notes"):])
		if !s.canRecallNotes() || question == "" || strings.HasPrefix(question, "/") {
			s.status = "Use /notes QUESTION with active recall enabled on a doctor-owned gateway."
			return nil
		}

		return s.sendChat(question, true)

	case s.talking && !strings.HasPrefix(command, "/"):
		return s.sendChat(text, false)

	default:
		s.status = "Local commands only. /chat opts into messaging. /help lists commands."
	}

	return nil
}

func (s *doctorScreen) sendChat(text string, useNotes bool) tea.Cmd {
	s.busy = "Waiting for the gateway..."
	s.dialog = append(s.dialog, "You   "+text)
	s.page, s.scroll = "Chat", 0
	return func() tea.Msg {
		if err := s.chat.askWithNotes(s.cmd.Context(), text, useNotes); err != nil {
			return doctorAnswerMsg{err: err, useNotes: useNotes}
		}

		return doctorAnswerMsg{answer: s.chat.history[len(s.chat.history)-1].Content}
	}
}

func (s *doctorScreen) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if s.reader != nil {
		if size, ok := msg.(tea.WindowSizeMsg); ok {
			s.width, s.height = max(1, size.Width), max(1, size.Height)
		}

		if _, quit := s.reader.Update(msg); quit != nil {
			s.reader = nil
		}

		return s, nil
	}

	switch event := msg.(type) {
	case tea.WindowSizeMsg:
		s.width, s.height = max(1, event.Width), max(1, event.Height)

	case gatewayChanged:
		s.busy = ""
		if event.err != nil {
			if errors.Is(event.err, errTemporaryPort) {
				s.report.gatewayDown, s.report.unverified = false, true
			}

			s.note("Gateway action failed: " + event.err.Error())
			return s, nil
		}

		s.steps = slices.DeleteFunc(s.steps, func(step reviewStep) bool { return step.gateway != "" || step.healthReview })
		s.recheck, s.chat = false, nil
		s.note(event.message)
		if event.newUser {
			s.healthPrompt = true
			return s, nil
		}

		s.activated = true
		return s, s.checkHealth()

	case doctorReport:
		previous := s.report
		s.report, s.busy = event, ""
		s.recheck = false
		var keyAdvice string
		if s.healthKey != nil && event.retryHealth {
			s.healthKey = nil
			keyAdvice = "Health key rejected and discarded. Use /fix to retry."
		}

		if s.autoHealth != "" && event.retryHealth {
			s.autoHealth = ""
			keyAdvice = "Automatic health checks stopped. Check the gateway and vault. Use /fix to retry."
		}

		retried := s.retryingHealth
		s.retryingHealth = false
		if retried {
			s.noteHealthRetry(keyAdvice)
		} else if keyAdvice != "" {
			s.status = keyAdvice
		} else if s.activated {
			var results []string
			for _, item := range event.Checks {
				if item.Check == "Gateway" || strings.HasPrefix(item.Check, "Gateway /") {
					results = append(results, item.Check+": "+item.Detail)
				}
			}

			if len(results) > 0 {
				s.note(strings.Join(results, " "))
			} else {
				s.note("Could not check the gateway. Review the profile findings.")
			}
		}

		if s.initial {
			s.initial = false
			suggestions, _ := s.cmd.Flags().GetBool("suggestions")
			s.review(true, suggestions)
		} else if s.activated && event.retryHealth {
			s.healthPrompt = true
		} else if len(s.steps) == 0 {
			// New grants and authenticated probes can expose issues after startup.
			if event.missingLimits && !previous.missingLimits {
				s.guideLimits()
			}

			if event.gatewayDown && (!previous.gatewayDown || s.activated) {
				s.guideActivation()
			} else if event.missingHealth != "" && (retried || event.missingHealth != previous.missingHealth) {
				s.guideMissingHealth()
			}
		}

		s.activated = false

	case doctorAnswerMsg:
		s.busy = ""
		if event.err != nil {
			s.status = "Chat failed. Check the gateway and listener key. /back returns to diagnostics."
			if event.useNotes {
				s.status = "Chat with notes failed. Check memory permissions, recall settings and pause status. No automatic retry."
			}
		} else {
			s.dialog = append(s.dialog, "llmgw   "+cleanText(event.answer))
			s.scroll = 0
			s.status = "Chat active. /back returns to diagnostics."
			if s.autoRead && s.talking {
				reader := newMarkdownReader(event.answer, s.width, s.height)
				if reader.last() > 0 {
					s.reader = reader
				}
			}
		}

	case tea.PasteMsg:
		s.insert(event.Content)

	case tea.KeyPressMsg:
		if s.healthPrompt && event.String() == "f2" && len(s.input) == 0 {
			return s, s.generateHealth()
		}

		if s.mapping && s.grantKey(event) {
			return s, nil
		}

		switch event.String() {
		case "esc", "ctrl+c", "ctrl+d":
			s.cancel()
			if s.recheck && s.busy == "" {
				return s, s.check(s.deep)
			}
		case "enter":
			return s, s.submit()
		case "ctrl+u":
			s.clearInput()
		case "left":
			s.cursor = max(0, s.cursor-1)
		case "right":
			s.cursor = min(len(s.input), s.cursor+1)
		case "backspace":
			if s.cursor != 0 {
				s.input = slices.Delete(s.input, s.cursor-1, s.cursor)
				s.cursor--
			}

		case "up", "down", "tab":
			if len(s.steps) > 0 && len(s.keys) == 0 && !s.mapping && !s.healthPrompt && !s.limitPrompt && !s.controlCode {
				s.yes = !s.yes
			} else if event.String() != "tab" {
				s.move(event.String() == "up", 1)
			}

		case "pgup":
			s.move(true, max(1, s.height-10))
		case "pgdown":
			s.move(false, max(1, s.height-10))
		default:
			s.insert(event.Text)
		}
	}

	return s, nil
}

func (s *doctorScreen) move(up bool, count int) {
	if up != (s.page == "Chat") {
		count = -count
	}

	s.scroll = max(0, s.scroll+count)
}

func (s *doctorScreen) View() tea.View {
	if s.reader != nil {
		return s.reader.View()
	}

	width := max(1, s.width-1)
	bar := strings.Repeat("-", width)
	var rows []string
	add := func(text string) {
		rows = append(rows, strings.Split(ansi.Wrap(text, width, ""), "\n")...)
	}

	switch {
	case s.mapping:
		s.renderGrants(add)
	case s.preview != "":
		add(terminalTitle.Render("Review before saving"))
		add(cleanText(s.preview))
	case s.page == "Help":
		if s.talking {
			add("Chat is still active. /read opens the last reply. /back returns to diagnostics.")
			if s.canRecallNotes() {
				add("/notes QUESTION   Send eligible private notes for this message only. Routing can include remote models.")
			}
		}

		add("/temporary   Start a gateway for this doctor session if none is verified")
		add("DIAGNOSTICS\n/all      Full report\n/issues   Warnings and failures\n/check    Run the checks again\n/check --deep    Also check provider catalogs once, without inference\n/fix      Review repairs for warnings and failures\n/fix --suggestions    Also review optional privacy changes\n/env      Review temporary provider keys\n/log      Repair activity and next steps")
		add("/access   Edit listener roles, groups and permissions\n\nCHAT\n/chat     Opt in to gateway chat (may incur charges)\n/back     Return to local diagnostics\n\nPgUp/PgDn scroll. Esc cancels a prompt. /exit, /quit or /q closes the console.")
	case s.page == "Chat":
		add("Gateway chat   |   /read for the last reply. /back for diagnostics.")
		if s.chatWidth != width {
			s.chatRows, s.chatCount, s.chatWidth = nil, 0, width
		}

		for _, line := range s.dialog[s.chatCount:] {
			author, value, _ := strings.Cut(line, "   ")
			s.chatRows = append(s.chatRows, "", terminalAccent.Render(author))
			s.chatRows = append(s.chatRows, strings.Split(renderMarkdown(value, width), "\n")...)
		}

		s.chatCount = len(s.dialog)
		rows = append(rows, s.chatRows...)
	case s.page == "Activity":
		add("Session activity")
		for _, line := range s.log {
			add(cleanText(line))
		}
	default:
		for _, item := range s.report.Checks {
			if s.page == "Issues" && item.Status != "warn" && item.Status != "fail" {
				continue
			}

			color := map[string]string{"pass": "2", "warn": "3", "fail": "1", "skip": "8", "sugg": "6"}[item.Status]
			label := lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Bold(true).Render(strings.ToUpper(item.Status))
			add(" " + label + "  " + terminalTitle.Render(cleanText(item.Check)) + "   " + cleanText(item.Detail))
			if item.Advice != "" {
				add(terminalMuted.Render("       " + cleanText(item.Advice)))
			}
		}

		if len(rows) == 0 && s.busy == "" {
			add("No issues found.")
		}
	}

	header := fmt.Sprintf(" llmgw / Doctor / %s   %d pass  %d warn  %d fail  %d sugg  %d skip",
		s.page,
		s.report.Passed,
		s.report.Warnings,
		s.report.Failed,
		s.report.Suggestions,
		s.report.Skipped)
	heading := []string{terminalAccent.Render(header), terminalMuted.Render(" " + cleanText(s.options.Profile)), bar}
	if s.canStartTemporary() {
		offer := "No gateway running. /temporary starts one until doctor exits."
		if !s.report.gatewayDown {
			offer = "Gateway unverified. /temporary uses a free loopback port until exit."
		}

		heading = append(heading, terminalTitle.Render(offer))
	} else if s.busy == "" && s.temporary.running() {
		heading = append(heading, terminalTitle.Render("Temporary gateway: "+s.temporary.address+" until doctor exits"))
	}

	if s.adminKeyOption != "" {
		heading = append(heading, terminalTitle.Render("Administrator key saved. For future commands use:"))
		heading = append(heading, strings.Split(ansi.Wrap(s.adminKeyOption, width, ""), "\n")...)
	}

	prompt, status := "doctor", s.status
	var controls []string
	switch {
	case s.busy != "":
		status = s.busy
	case s.controlCode:
		prompt = "Serve code (hidden)"
		controls = []string{"One-use code printed by serve. Enter: submit   Esc: cancel"}
	case s.limitPrompt:
		prompt = "requests/window"
		controls = []string{"Example: 60/1m   Enter: review   Esc: cancel"}
	case s.mapping:
		controls = []string{"Tab: existing user   Enter: choose grants   Esc: cancel"}
		prompt = "username"
		if s.picker != nil {
			prompt = "filter"
			controls = []string{"Up/Down: move   Space: toggle   Enter: review   Esc: cancel"}
		}
	case s.healthPrompt:
		prompt = "Health key (hidden)"
		offer := s.generationOffer()
		if offer == "" {
			offer = "Generation requires an initialized listener vault with an unlock file."
		} else {
			offer = "F2 or /generate: " + offer
		}

		controls = strings.Split(ansi.Wrap(offer, width, ""), "\n")
		controls = append(controls, "Paste a health:read key or press Enter to skip. Never used for chat.")
	case s.login:
		prompt = "Listener key (hidden)"
	case len(s.keys) > 0:
		prompt = s.keys[0]
		status = "Hidden provider value. Enter skips an empty field; Esc discards all pending values."
	case len(s.steps) > 0:
		controls = strings.Split(ansi.Wrap(cleanText(s.steps[0].title), width, ""), "\n")
		if action := s.steps[0].gateway; action != "" && s.temporary.running() {
			controls = append(controls, "/temporary: restart this session's gateway    Yes: retry only")
		} else if action != "" {
			controls = append(controls, "/serve: "+action+" with code    /service: "+action+" installed service", "Yes: continue manually")
		}
		choices := "[ No ]   Yes"
		if s.yes {
			choices = "  No   [ Yes ]"
		}

		controls = append(controls, terminalAccent.Render(choices)+"    Up/Down: choose    Enter: confirm    Esc: cancel")
		prompt = "review"
	case s.talking:
		prompt = "chat"
	}

	left, right := string(s.input[:s.cursor]), string(s.input[s.cursor:])
	if s.login || s.healthPrompt || s.controlCode || len(s.keys) > 0 {
		left, right = strings.Repeat("*", s.cursor), strings.Repeat("*", len(s.input)-s.cursor)
	}

	prefix := prompt + " > "
	space := max(1, width-ansi.StringWidth(prefix)-1)
	if ansi.StringWidth(left) > space {
		left = ansi.Cut(left, ansi.StringWidth(left)-space, ansi.StringWidth(left))
	}

	footer := []string{bar}
	if status != "" {
		footer = append(footer, terminalMuted.Render(strings.ReplaceAll(cleanText(status), "\n", " ")))
	}

	footer = append(footer, controls...)
	footer = append(footer, terminalAccent.Render(prefix)+left+terminalTitle.Reverse(true).Render(" ")+right,
		terminalMuted.Render(" /help  /issues  /check  /fix  /access  /env  /log  /chat  /exit    PgUp/PgDn: scroll"))
	size := max(0, s.height-len(heading)-len(footer))
	last := max(0, len(rows)-size)
	start := min(last, max(0, s.scroll))
	if s.picker != nil {
		start = min(last, max(0, s.picker.index-size/2))
	}

	if s.page == "Chat" {
		start = last - start
	}

	if last > 0 && size > 0 {
		position := fmt.Sprintf(" %d-%d of %d ", start+1, start+size, len(rows))
		heading[2] = terminalMuted.Render(position + bar[:max(0, width-len(position))])
	}

	lines := append(heading, rows[start:min(len(rows), start+size)]...)
	for len(lines)+len(footer) < s.height {
		lines = append(lines, "")
	}

	lines = append(lines, footer...)
	lines = lines[max(0, len(lines)-s.height):]
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "")
	}

	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	return view
}

const maxDoctorInput = 8192

func (s *doctorScreen) insert(text string) {
	if strings.IndexFunc(text, unicode.IsControl) >= 0 || len(s.input)+len([]rune(text)) > maxDoctorInput {
		s.status = "Use one line of at most 8192 characters."
		return
	}

	runes := []rune(text)
	s.input = slices.Insert(s.input, s.cursor, runes...)
	s.cursor += len(runes)
}
