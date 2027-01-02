package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/service"
)

type temporaryGateway struct {
	cancel  context.CancelFunc
	done    chan struct{}
	address string
	host    string
	webchat http.Handler
}

var errTemporaryPort = errors.New("the configured port is busy or unavailable; try a free loopback port for this session")

func (local *temporaryGateway) running() bool {
	if local == nil || local.done == nil {
		return false
	}

	select {
	case <-local.done:
		return false
	default:
		return true
	}
}

func (local *temporaryGateway) stop() {
	if local != nil && local.cancel != nil {
		local.cancel()
		<-local.done
		local.cancel, local.done = nil, nil
		local.webchat = nil
	}
}

func (local *temporaryGateway) start(parent context.Context, path string, cfg gateway.Config, restart, alternate bool) error {
	address, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 {
		return errors.New("a numeric loopback listener is required")
	}

	if cfg.APIKeys != nil && cfg.APIKeys.UnlockFile == "" || cfg.ProviderVault != nil && cfg.ProviderVault.UnlockFile == "" ||
		cfg.Sessions != nil && cfg.AssistantVault.UnlockFile == "" {
		return errors.New("temporary mode needs file unlock for active vaults; use serve for passphrase prompts")
	}

	if restart != local.running() {
		return errors.New("temporary gateway state changed; run checks again")
	}

	listen := cfg.Listen
	if restart {
		listen = local.address
	} else if alternate {
		listen = "127.0.0.1:0"
	}

	local.stop()
	bound, err := net.Listen("tcp", listen)
	if err != nil {
		if alternate {
			return errors.New("could not reserve a free loopback port")
		}

		return errTemporaryPort
	}

	ctx, cancel := context.WithCancel(parent)
	ready, done := make(chan struct{}), make(chan struct{})
	local.cancel, local.done = cancel, done
	application := &app{ready: func() { close(ready) }}
	cmd, _, err := application.root().Find([]string{"serve"})
	if err == nil {
		// Direct runOnce calls still need the vault flags inherited from root.
		err = cmd.ParseFlags(nil)
	}

	if err != nil {
		bound.Close()
		cancel()
		close(done)
		return err
	}

	application.path = path
	cmd.SetContext(ctx)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cfg = cfg.WithPools()
	var startupErr error
	go func() {
		defer close(done)
		defer cancel()
		defer bound.Close()
		startupErr = application.runOnce(cmd, nil, &serveSession{temporary: &cfg, bound: bound, doctor: local})
	}()

	select {
	case <-ready:
		local.address = bound.Addr().String()
		return nil
	case <-done:
		if startupErr == nil {
			return errors.New("temporary gateway stopped during startup")
		}

		return errors.New("temporary gateway failed to start; check the saved profile, vaults and local workers")
	case <-parent.Done():
		local.stop()
		return parent.Err()
	}
}

func activateProfileService(ctx context.Context, path string, restart bool) error {
	profile, err := filepath.Abs(path)
	if err != nil {
		return errors.New("cannot resolve the service profile")
	}

	executable, err := os.Executable()
	if err != nil {
		return errors.New("cannot identify the installed executable")
	}

	spec, err := service.New(executable, profile)
	if err != nil {
		return err
	}

	if err := serviceCheck(profile); err != nil {
		return err
	}

	if err := spec.Activate(ctx, restart); err != nil {
		return errors.New("service action not confirmed; check service status and permissions, use the installed executable or restart manually")
	}

	return nil
}

type gatewayChanged struct {
	message string
	newUser bool
	err     error
}

func (s *doctorScreen) guideActivation() {
	title := "No gateway is listening at " + s.cfg.Listen + ". Run it just until doctor exits, or retry after starting it manually."
	s.steps = append(s.steps, reviewStep{title: title, gateway: "start", retryHealth: true})
}

func (s *doctorScreen) gatewayConfig() gateway.Config {
	cfg := s.cfg
	if s.temporary.running() {
		cfg.Listen = s.temporary.address
	}

	return cfg
}

func (s *doctorScreen) canStartTemporary() bool {
	return s.allowed && !s.offline && s.busy == "" && s.temporary != nil && !s.temporary.running() &&
		(s.report.gatewayDown || s.report.unverified) && s.preview == "" && !s.controlCode && !s.healthPrompt &&
		!s.mapping && !s.limitPrompt && !s.login && !s.talking && len(s.keys) == 0 &&
		(len(s.steps) == 0 || s.steps[0].control == "")
}

func (s *doctorScreen) canControl(kind string) bool {
	if kind == "temporary" && s.canStartTemporary() {
		return true
	}

	if !s.allowed || s.offline || len(s.steps) == 0 || s.steps[0].gateway == "" || s.controlCode {
		return false
	}

	if s.temporary.running() {
		return kind == "temporary" && s.steps[0].gateway == "restart"
	}

	return kind == "serve" || kind == "service"
}

func (s *doctorScreen) reviewGateway(kind string) {
	if !s.canControl(kind) {
		s.status = "This gateway action is unavailable. Run checks again."
		return
	}

	action := "start"
	if len(s.steps) > 0 {
		action = s.steps[0].gateway
	}

	listen := s.gatewayConfig().Listen
	target := "gateway managed by serve"
	detail := "Requires the private one-use code printed by serve. Older versions must be restarted manually."
	switch kind {
	case "service":
		target = "installed service"
		detail = "Only a registered service matching this executable and profile can be controlled. It stays running after doctor exits."
	case "temporary":
		target = "temporary loopback gateway"
		if !s.temporary.running() {
			action = "start"
			if !s.report.gatewayDown {
				listen = "a free 127.0.0.1 port instead of " + s.cfg.Listen
			}
		}

		detail = "Runs the full gateway and configured workers until doctor exits. Local clients can use the profile's normal access policy. Chat and other requests can incur costs. No management, paired control or WebChat listeners."
		detail += " All chat clients get built-in llmgw guidance. Private recall requires per-message consent and memory permissions."
		if listen != s.cfg.Listen {
			detail += " Only doctor checks and chat switch addresses. The saved profile and existing listener are unchanged."
		}
	}

	verb := "Start"
	if action == "restart" {
		verb = "Restart"
		detail += " Active work may be interrupted. All saved changes will apply."
	}

	title := fmt.Sprintf("%s the %s at %s with %s? %s", verb, target, listen, s.options.Profile, detail)
	s.yes = false
	s.steps = append([]reviewStep{{title: title, control: kind}}, s.steps...)
	s.status = "Review the gateway action before continuing."
}

func (s *doctorScreen) changeGateway(kind, code string) tea.Cmd {
	s.controlCode = false
	if !s.canControl(kind) || !s.current() {
		s.status = "Gateway or profile changed. Run checks again before continuing."
		return nil
	}

	var step reviewStep
	if len(s.steps) > 0 {
		step = s.steps[0]
	}

	if kind == "temporary" && !s.temporary.running() {
		step.gateway = "start"
	}

	restart := step.gateway == "restart"
	alternate := !restart && !s.report.gatewayDown
	s.busy = "Waiting for gateway " + step.gateway + "..."
	return func() tea.Msg {
		s.probe.Lock()
		defer s.probe.Unlock()
		ctx := s.cmd.Context()
		if ctx.Err() != nil || !s.current() {
			return gatewayChanged{err: errors.New("session ended or profile changed")}
		}

		result := gatewayChanged{newUser: step.newUser, message: "Gateway " + step.gateway + " confirmed at " + s.cfg.Listen + "."}
		switch kind {
		case "serve":
			result.err = useServeCode(ctx, code, step.gateway, s.options.Profile, s.cfg)
		case "service":
			result.err = s.manageService(ctx, s.options.Profile, restart)
			if result.err == nil {
				result.err = waitForListener(ctx, s.cfg.Listen)
			}
		case "temporary":
			result.err = s.temporary.start(ctx, s.options.Profile, s.cfg, restart, alternate)
			result.message = "Temporary gateway active at " + s.temporary.address + " until doctor exits. Use /chat to message it."
		}

		return result
	}
}

func waitForListener(parent context.Context, address string) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	var dialer net.Dialer
	for {
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			conn.Close()
			return nil
		}

		select {
		case <-ctx.Done():
			return errors.New("service action requested, but the listener is not ready; check service status")
		case <-time.After(250 * time.Millisecond):
		}
	}
}
