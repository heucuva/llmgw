package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/spf13/cobra"
)

type webDoctorSession struct {
	mu       sync.Mutex
	screen   *doctorScreen
	revision uint64
	end      func()
	history  []doctorMessage
}

func (application *app) webDoctor(cmd *cobra.Command, options workflow.Options) error {
	parent := cmd.Context()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Keep administrator proof in the terminal, before publishing the private link.
	cmd.SetContext(ctx)
	screen := newDoctorScreen(cmd, options)
	defer screen.temporary.stop()
	out := cmd.ErrOrStderr()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetErr(io.Discard)

	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("start browser doctor: %w", err)
	}

	defer local.Close()
	if screen.temporary != nil {
		screen.temporary.host = local.Addr().String()
	}

	done := make(chan struct{})
	session := &webDoctorSession{screen: screen, end: sync.OnceFunc(func() {
		cancel()
		close(done)
	})}
	handler, address := console.NewDoctor(local.Addr().String(), session)
	err = application.serveLocalPage(parent, out, local, handler, "llmgw doctor", address, done)
	cancel()
	session.mu.Lock()
	defer session.mu.Unlock()
	screen.discardValues()
	screen.printAdminReminder(out)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}

		return err
	}

	return screen.report.print(io.Discard, "quiet")
}

// Project only displayable values. Neither the profile nor pending credentials
// belong in a browser snapshot, even when the user reconnects mid-review.
type webDoctorView struct {
	AdminKeyOption string              `json:"adminKeyOption,omitempty"`
	Profile        string              `json:"profile"`
	Checks         []doctorFinding     `json:"checks"`
	Allowed        bool                `json:"allowed"`
	CanEdit        bool                `json:"canEdit"`
	Generate       string              `json:"generate,omitempty"`
	Choices        []string            `json:"choices,omitempty"`
	Users          map[string][]string `json:"users,omitempty"`
	Offline        bool                `json:"offline"`
	Deep           bool                `json:"deep"`
	Status         string              `json:"status"`
	Kind           string              `json:"kind"`
	RetryHealth    bool                `json:"retryHealth,omitempty"`
	Gateway        string              `json:"gateway,omitempty"`
	Temporary      bool                `json:"temporary,omitempty"`
	SessionAddress string              `json:"sessionAddress,omitempty"`
	Alternate      bool                `json:"alternate,omitempty"`
	CanActivate    bool                `json:"canActivate,omitempty"`
	Control        string              `json:"control,omitempty"`
	Prompt         string              `json:"prompt,omitempty"`
	Preview        string              `json:"preview,omitempty"`
	Log            []string            `json:"log,omitempty"`
	Dialog         []string            `json:"dialog,omitempty"`
	WebChat        string              `json:"webChat,omitempty"`
	CanRecall      bool                `json:"canRecall,omitempty"`
	Cards          []doctorCard        `json:"cards,omitempty"`
	History        []doctorMessage     `json:"history,omitempty"`
}

func (s *doctorScreen) browserView() webDoctorView {
	view := webDoctorView{
		AdminKeyOption: s.adminKeyOption,
		Profile:        s.options.Profile, Checks: s.report.Checks, Allowed: s.allowed,
		CanEdit:     s.allowed && s.cfg.APIKeys != nil,
		Temporary:   s.temporary.running(),
		CanActivate: s.canStartTemporary(),
		CanRecall:   s.canRecallNotes(),
		Offline:     s.offline, Deep: s.deep, Status: s.status, Log: s.log,
	}
	if view.Temporary {
		view.SessionAddress = s.temporary.address
	}

	if s.allowed && !s.offline && s.cfg.Sessions != nil && s.cfg.Sessions.WebChat != nil {
		view.WebChat = s.gatewayConfig().Listen
	}

	view.Alternate = view.CanActivate && !s.report.gatewayDown
	switch {
	case s.controlCode:
		view.Kind, view.Prompt = "code", "Private one-use code from serve"
	case s.mapping:
		view.Kind, view.Prompt = "mapping", "Listener grants"
		view.Choices = s.cfg.ListenerAccess.GrantChoices()
		if access := s.cfg.ListenerAccess; access != nil {
			view.Users = access.Users
		}
	case s.healthPrompt:
		view.Kind, view.Prompt = "health", "Session-only health:read key"
		view.Generate = s.generationOffer()
	case s.limitPrompt:
		view.Kind, view.Prompt, view.Preview = "limits", "Requests per time window", s.preview
	case s.login:
		view.Kind, view.Prompt = "login", "Listener key for gateway chat"
	case len(s.keys) != 0:
		view.Kind, view.Prompt = "provider", s.keys[0]
	case s.talking:
		view.Kind, view.Prompt, view.Dialog = "message", "Message the gateway", s.dialog
	case len(s.steps) != 0:
		view.Kind, view.Prompt, view.Preview = "confirm", s.steps[0].title, s.preview
		view.RetryHealth = s.steps[0].retryHealth
		view.Gateway, view.Control = s.steps[0].gateway, s.steps[0].control
	}

	view.Cards = view.cards()
	return view
}

func (session *webDoctorSession) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	const maxActionBytes = 64 << 10
	var input struct {
		Action   string `json:"action"`
		Value    string `json:"value"`
		UseNotes bool   `json:"useNotes"`
	}

	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, maxActionBytes))
	defer clear(data)
	if req.URL.Path == "/api/doctor/webchat" {
		if err != nil || req.URL.RawQuery != "" || req.Header.Get("Origin") != "http://"+req.Host {
			http.Error(out, "Expected a local WebChat request.", http.StatusBadRequest)
			return
		}

		session.savedChat(out, req, data)
		return
	}

	if err != nil || req.URL.RawQuery != "" || codec.Decode(data, &input) != nil ||
		utf8.RuneCountInString(input.Value) > maxDoctorInput || strings.IndexFunc(input.Value, func(r rune) bool {
		return unicode.IsControl(r) && !(input.Action == "message" && (r == '\n' || r == '\t'))
	}) >= 0 {
		http.Error(out, "Invalid input. Use at most 8192 characters and a single line for form fields.", http.StatusBadRequest)
		return
	}

	// Shutdown must also be available during a slow catalog request or chat.
	if input.Action == "end" {
		out.WriteHeader(http.StatusNoContent)
		session.end()
		return
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	s := session.screen
	if s.cmd.Context().Err() != nil {
		http.Error(out, "Doctor session ended.", http.StatusGone)
		return
	}

	run := func(action tea.Cmd) {
		for action != nil {
			_, action = s.Update(action())
		}
	}
	version := func() string { return fmt.Sprintf(`"%d"`, session.revision) }
	if input.Action == "state" {
		if session.revision == 0 {
			run(s.Init())
			session.revision++
		}
	} else {
		if session.revision == 0 || req.Header.Get("If-Match") != version() {
			http.Error(out, "The review changed in another tab. Refresh the report before continuing.", http.StatusPreconditionFailed)
			return
		}

		before := s.browserView()
		dialog := len(s.dialog)
		if input.UseNotes && (input.Action != "message" || !s.canRecallNotes()) {
			http.Error(out, "Private recall is not available for this request.", http.StatusForbidden)
			return
		}

		command, ok := s.browserAction(input.Action, input.Value, input.UseNotes)
		if !ok {
			http.Error(out, "This action is not available at the current step.", http.StatusConflict)
			return
		}

		run(command)
		session.record(before, input.Action, dialog)
		session.revision++
	}

	out.Header().Set("ETag", version())
	out.Header().Set("Content-Type", "application/json")
	view := s.browserView()
	view.History = session.history
	json.NewEncoder(out).Encode(view)
}

func (s *doctorScreen) browserAction(action, value string, useNotes bool) (tea.Cmd, bool) {
	if !s.allowed {
		return nil, false
	}

	kind := s.browserView().Kind
	switch action {
	case "serve", "service", "temporary":
		if kind != "confirm" && kind != "" || value != "" || !s.canControl(action) {
			return nil, false
		}

		s.reviewGateway(action)
		return nil, true

	case "generate":
		if kind != "health" || s.offline || value != "" || s.generationOffer() == "" {
			return nil, false
		}

		return s.generateHealth(), true

	case "message":
		if kind != "message" || strings.TrimSpace(value) == "" || strings.HasPrefix(strings.TrimSpace(value), "/") {
			return nil, false
		}

		return s.sendChat(value, useNotes), true

	case "provider", "login", "health", "mapping", "limits", "code":
		if action != kind || action == "login" && (value == "" || strings.ContainsAny(value, " \t")) {
			return nil, false
		}

		// Field contents are data, never terminal commands.
		return s.submitLine(value, action), true

	case "yes", "no":
		if kind != "confirm" {
			return nil, false
		}

		return s.submitLine("", action), true

	case "cancel":
		if s.login || s.talking {
			s.login, s.talking = false, false
			s.status = "Back to local doctor commands."
			return nil, true
		}

		return s.submitLine("", "/cancel"), true

	case "chat":
		if s.offline || kind != "" && kind != "confirm" {
			return nil, false
		}

		s.startChat()
		return nil, true

	case "check", "deep", "fix", "suggestions", "env", "access":
		if action == "access" && s.cfg.APIKeys == nil {
			return nil, false
		}

		if kind != "" && kind != "confirm" || s.offline && action == "deep" {
			return nil, false
		}

		command := "/" + action
		switch action {
		case "deep":
			command = "/check --deep"
		case "suggestions":
			command = "/fix --suggestions"
		}

		return s.submitLine("", command), true
	}

	return nil, false
}
