package cmd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/spf13/cobra"
)

var chatClient = &http.Client{
	Timeout: gateway.RequestTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func newConversation(config gateway.Config) *conversation {
	settings := config.Runtime.WithDefaults()
	client := &http.Client{Timeout: time.Duration(settings.RequestTimeout), CheckRedirect: chatClient.CheckRedirect}
	return &conversation{baseURL: "http://" + config.Listen + "/v1", client: client, settings: settings}
}

func (application *app) serve() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the configured OpenAI-compatible gateway",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return application.run(cmd, nil)
		},
	}
	classifierFlags(cmd)
	cmd.Flags().Bool("passphrase", false, "Unlock the API key vault with a hidden passphrase prompt")
	cmd.Flags().BoolP("quiet", "q", false, "Suppress request routing and timing logs")
	cmd.Flags().Bool("web", false, "Start the loopback management console with the profile's admin policy")
	cmd.Flags().Bool("console-only", false, "Start the web console and wait for an administrator to start inference")
	cmd.Flags().Uint16("web-port", adminauth.WebPort, "Loopback console port (0 selects a free port)")
	cmd.Flags().String("workflow-dir", "", "Override admin.workflow_directory for local console commands (empty disables them)")
	cmd.Flags().Duration("workflow-approval-timeout", adminauth.DefaultApprovalTimeout, "Lifetime of one workflow preview approval")
	workflowFlags(cmd, new(workflow.Options))
	cmd.Flags().Bool("request-usage", false, "Ask streaming Chat workers for usage if the client did not specify it")
	cmd.MarkFlagsMutuallyExclusive("quiet", "request-usage")
	return cmd
}

var (
	errRestart = errors.New("restart gateway")
	errStop    = errors.New("stop gateway")
)

type serveSession struct {
	temporary *gateway.Config
	bound     net.Listener
	doctor    *temporaryGateway
	pending   *serveRequest
	reload    chan struct{}
	assistant *apikey.AssistantStore
	providers *apikey.ProviderStore
	keys      *apikey.Store
	vault     apikey.Config
	admin     *console.Console
	actions   <-chan console.Action
	webDone   chan struct{}
	webErr    error
}

func (application *app) run(cmd *cobra.Command, startChat func(*conversation) error) error {
	var session serveSession
	if startChat != nil {
		return application.runOnce(cmd, startChat, &session)
	}

	web, _ := cmd.Flags().GetBool("web")
	consoleOnly, _ := cmd.Flags().GetBool("console-only")
	config, err := gateway.Load(application.path)
	bootstrap := consoleOnly && errors.Is(err, os.ErrNotExist)
	if bootstrap {
		config, err = gateway.DefaultConfig(), nil
	}

	if errors.Is(err, os.ErrNotExist) {
		return errors.New("configuration not found; run llmgw setup --pull first")
	}

	if err != nil {
		return err
	}

	var policy adminauth.Config
	if config.Admin != nil {
		policy = *config.Admin
	}

	policy = policy.WithDefaults()
	if !cmd.Flags().Changed("console-only") && !cmd.Flags().Changed("web") {
		consoleOnly = policy.ConsoleOnly
	}

	if !cmd.Flags().Changed("web") {
		web = policy.Web
	}

	workDir, _ := cmd.Flags().GetString("workflow-dir")
	if workDir != "" && !web && !consoleOnly {
		return errors.New("--workflow-dir requires the web console")
	}

	if !web && !consoleOnly {
		for {
			err = application.runOnce(cmd, nil, &session)
			if !errors.Is(err, errRestart) || cmd.Context().Err() != nil {
				session.completeControl(false)
				return err
			}
		}
	}

	if !cmd.Flags().Changed("workflow-dir") {
		workDir = policy.WorkflowDirectory
	}

	port, err := cmd.Flags().GetUint16("web-port")
	if err != nil {
		return err
	}

	if !cmd.Flags().Changed("web-port") {
		port = *policy.WebPort
	}

	local, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("start web console: %w", err)
	}

	defer local.Close()
	host := local.Addr().String()
	var login *adminauth.Login
	if policy.Mode != adminauth.Ephemeral {
		primary, err := openAdmin(cmd, policy, false)
		if err != nil {
			return err
		}

		host = fmt.Sprintf("localhost:%d", local.Addr().(*net.TCPAddr).Port)
		login = adminauth.NewLogin(policy, primary, host, int64(config.Runtime.WithDefaults().ConsoleBytes))
	}

	admin, key := console.NewManager(host, application.path, config, apikey.ParseLifetime, login)
	admin.SetupOnly = bootstrap
	if workDir != "" {
		options := workflow.Options{Directory: workDir}
		options.Team, _ = cmd.Flags().GetString("team")
		if !cmd.Flags().Changed("team") {
			options.Team = config.Runtime.WorkflowTeam
		}

		options.ProjectWorkflows, _ = cmd.Flags().GetBool("allow-project-workflows")
		options.ProjectBackends, _ = cmd.Flags().GetBool("allow-project-backends")
		timeout, _ := cmd.Flags().GetDuration("workflow-approval-timeout")
		if !cmd.Flags().Changed("workflow-approval-timeout") {
			timeout = time.Duration(policy.WorkflowApprovalTimeout)
		}

		if err := admin.EnableWorkflows(options, timeout); err != nil {
			return err
		}
	}

	session.admin, session.actions = admin, admin.Actions()
	admin.CheckRestart = func() error {
		next, err := gateway.Load(application.path)
		if err != nil || overrideClassifier(cmd, &next) != nil {
			return errors.New("cannot start with an invalid or unavailable saved profile")
		}

		if !reflect.DeepEqual(config.Admin, next.Admin) {
			return errors.New("administration changes require a fresh serve command")
		}

		if !reflect.DeepEqual(config.ProviderVault, next.ProviderVault) {
			return errors.New("provider vault changes require a fresh serve command")
		}

		if !reflect.DeepEqual(config.AssistantVault, next.AssistantVault) || !reflect.DeepEqual(config.Sessions, next.Sessions) {
			return errors.New("assistant storage changes require a fresh serve command")
		}

		if workDir != "" && !cmd.Flags().Changed("team") && config.Runtime.WorkflowTeam != next.Runtime.WorkflowTeam {
			return errors.New("console workflow team changes require a fresh serve command")
		}

		if next.APIKeys != nil && session.reload != nil {
			prompt, err := usesPassphrase(cmd, next.APIKeys)
			if err != nil || prompt && (session.keys == nil || session.vault != *next.APIKeys) {
				return errors.New("a new passphrase prompt requires a fresh serve command")
			}
		}

		return nil
	}

	ctx := cmd.Context()
	timing := config.Runtime.WithDefaults()
	server := &http.Server{
		Handler: admin, BaseContext: func(net.Listener) context.Context { return ctx },
		MaxHeaderBytes: int(timing.HeaderBytes), ReadHeaderTimeout: time.Duration(timing.HeaderTimeout),
		ReadTimeout: time.Duration(timing.ReadTimeout), IdleTimeout: time.Duration(timing.IdleTimeout),
	}
	session.webDone = make(chan struct{})
	go func() {
		defer close(session.webDone)
		session.webErr = server.Serve(local)
	}()
	defer func() {
		drainServer(context.WithoutCancel(ctx), time.Duration(timing.RequestTimeout), server)
		<-session.webDone
	}()
	fmt.Fprintf(cmd.ErrOrStderr(), "Console: http://%s/\n", host)
	if key != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "Temporary console key: %s\n", key)
	}

	if bootstrap {
		fmt.Fprintln(cmd.ErrOrStderr(), "No profile. Enter /setup under Administration, then restart serve.")
	}

	for {
		if !consoleOnly {
			err = application.runOnce(cmd, nil, &session)
			if errors.Is(err, errRestart) && ctx.Err() == nil {
				continue
			}

			session.completeControl(false)
		}

		consoleOnly = false
		if ctx.Err() != nil {
			return nil
		}

		if err != nil && !errors.Is(err, errStop) {
			admin.Detach("failed")
			fmt.Fprintln(cmd.ErrOrStderr(), "Gateway unavailable:", err)
		} else {
			admin.Detach("stopped")
			fmt.Fprintln(cmd.ErrOrStderr(), "Gateway stopped. Console remains available.")
		}

		if err := application.waitForStart(cmd, &session, config); err != nil {
			return err
		}

		if ctx.Err() != nil {
			return nil
		}
	}
}

func (application *app) runOnce(cmd *cobra.Command, startChat func(*conversation) error, session *serveSession) error {
	config, err := gateway.Load(application.path)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("configuration not found; run llmgw setup --pull first")
	}

	if err != nil {
		return err
	}

	if session.pending != nil && session.pending.revision != config.Fingerprint() {
		return errors.New("profile changed during gateway restart")
	}

	if session.temporary != nil {
		if config.Fingerprint() != session.temporary.Fingerprint() {
			return errors.New("profile changed before temporary gateway activation")
		}

		config = *session.temporary
		config.Listen = session.bound.Addr().String()
		if err := config.ValidateProfile(application.path); err != nil {
			return err
		}
	}

	if err := overrideClassifier(cmd, &config); err != nil {
		return err
	}

	if err := bindEnvironment(cmd, &config); err != nil {
		return err
	}

	ctx := cmd.Context()
	baseURL := "http://" + config.Listen + "/v1"
	options := gateway.Options{Fingerprint: config.Fingerprint(), Doctor: session.temporary != nil}
	var listener net.Listener
	var chat *conversation
	if startChat != nil {
		chat = newConversation(config)
		if config.APIKeys != nil {
			chat.token, err = clientToken(cmd)
			if err != nil {
				return err
			}
		}

		attached, err := chat.matchingGateway(ctx, options.Fingerprint)
		if err != nil {
			return err
		}

		if attached {
			return startChat(chat)
		}

		local := newMemoryListener(ctx)
		listener = local
		chat.inMemory = true
		chat.client.Transport = &http.Transport{DialContext: local.dial}
		defer chat.client.CloseIdleConnections()
	} else {
		quiet, err := cmd.Flags().GetBool("quiet")
		if err != nil {
			return err
		}

		options.RequestUsage, err = cmd.Flags().GetBool("request-usage")
		if err != nil {
			return err
		}

		settings := config.Runtime.WithDefaults()
		if !cmd.Flags().Changed("quiet") && !options.RequestUsage {
			quiet = *settings.Quiet
		}

		if !cmd.Flags().Changed("request-usage") && !quiet {
			options.RequestUsage = *settings.RequestUsage
		}

		if !quiet {
			options.Logger = log.New(cmd.ErrOrStderr(), "", log.Ltime)
		}

		listener = session.bound
		if listener == nil {
			listener, err = net.Listen("tcp", config.Listen)
			if err != nil {
				return err
			}
		}
	}

	defer listener.Close()
	if config.APIKeys != nil {
		prompt, err := usesPassphrase(cmd, config.APIKeys)
		if err != nil {
			return err
		}

		if prompt && session.keys != nil && session.vault == *config.APIKeys {
			options.Keys = session.keys
		} else {
			if prompt && session.reload != nil {
				return errors.New("a new passphrase prompt requires a fresh serve command")
			}

			options.Keys, err = openVault(cmd, config.APIKeys)
			if err != nil {
				return err
			}

			if prompt {
				session.keys, session.vault = options.Keys, *config.APIKeys
			}
		}
	}

	if options.Keys != session.keys {
		session.keys = nil
	}

	if config.Sessions != nil {
		if !session.assistant.Matches(config.AssistantVault) {
			prompt, _ := cmd.Flags().GetBool("assistant-passphrase")
			if session.reload != nil && (prompt || config.AssistantVault.UnlockFile == "") {
				return errors.New("a new assistant passphrase prompt requires a fresh serve command")
			}

			session.assistant, err = openAssistantVault(cmd, config.AssistantVault, false)
			if err != nil {
				return err
			}
		}

		options.Assistant = session.assistant
	}

	if vault := config.ProviderVault; vault != nil {
		if !session.providers.Matches(vault) {
			prompt, _ := cmd.Flags().GetBool("provider-passphrase")
			if session.reload != nil && (prompt || vault.UnlockFile == "") {
				return errors.New("a new provider passphrase prompt requires a fresh serve command")
			}

			session.providers, err = openProviderVault(cmd, vault, false)
			if err != nil {
				return err
			}
		}

		if err := config.BindProviderStore(session.providers); err != nil {
			return err
		}
	}

	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	managed := &managedWorkers{
		ctx: lifetime, diagnostics: cmd.ErrOrStderr(), failed: make(chan workerExit),
	}
	if startChat == nil {
		managed.startOllama = application.startOllama
	}

	services, commit, err := managed.prepare(config)
	if err != nil {
		return err
	}

	commit(true)
	defer managed.close()
	options.NPUs = services

	if startChat != nil {
		config.ManagedTools = nil
		config.Notifications = nil
	}

	handler, err := gateway.NewWithOptions(config, options)
	if err != nil {
		return err
	}
	defer func() {
		if err := handler.Close(); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "close planner cache:", err)
		}
	}()

	timing := handler.Runtime()
	server := &http.Server{
		Handler: http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			if req.Host != config.Listen || req.Header.Get("Origin") != "" {
				http.Error(out, "use the configured local address", http.StatusForbidden)
				return
			}

			handler.ServeHTTP(out, req)
		}),
		ReadHeaderTimeout: time.Duration(timing.HeaderTimeout),
		MaxHeaderBytes:    int(timing.HeaderBytes),
		ReadTimeout:       time.Duration(timing.ReadTimeout),
		IdleTimeout:       time.Duration(timing.IdleTimeout),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	defer server.Close()
	servers := []*http.Server{server}
	done := make(chan error, 3)
	var profiles *gateway.Profiles
	if startChat == nil && session.temporary == nil {
		profiles = session.monitorProfile(cmd, application.path, handler)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			profiles.Run(lifetime, managed.prepare)
		}()
		defer func() {
			cancel()
			<-stopped
		}()

		if session.admin != nil {
			session.admin.Attach(config, handler, profiles, options.Keys)
			defer session.admin.Detach("stopping")
		}
	}

	if startChat == nil && session.temporary == nil && config.Sessions != nil && config.Sessions.Control != nil {
		p := config.Sessions.Control
		address, err := net.Listen("tcp", p.Listen)
		if err != nil {
			return fmt.Errorf("control listener: %w", err)
		}
		defer address.Close()
		control := &http.Server{Handler: handler.Control(profiles), BaseContext: server.BaseContext, MaxHeaderBytes: server.MaxHeaderBytes,
			ReadHeaderTimeout: server.ReadHeaderTimeout, ReadTimeout: server.ReadTimeout, IdleTimeout: server.IdleTimeout, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13}}
		defer control.Close()
		servers = append(servers, control)
		if p.Discovery != "" {
			stop, err := announceControl(lifetime, p)
			if err != nil {
				return err
			}
			defer stop()
		}
		go func() {
			if p.Certificate != "" {
				done <- control.ServeTLS(address, p.Certificate, p.PrivateKey)
				return
			}
			done <- control.Serve(address)
		}()
		fmt.Fprintln(cmd.ErrOrStderr(), "Paired control:", p.Listen)
	}

	if startChat == nil && session.temporary == nil && config.Sessions != nil && config.Sessions.WebChat != nil {
		local, err := net.Listen("tcp", config.Sessions.WebChat.Listen)
		if err != nil {
			return fmt.Errorf("listen for WebChat: %w", err)
		}

		defer local.Close()
		browser := &http.Server{
			Handler:           handler.WebChat(console.WebChatAssets()),
			ReadHeaderTimeout: server.ReadHeaderTimeout,
			MaxHeaderBytes:    server.MaxHeaderBytes,
			ReadTimeout:       server.ReadTimeout,
			IdleTimeout:       server.IdleTimeout,
			BaseContext:       server.BaseContext,
		}
		defer browser.Close()
		servers = append(servers, browser)
		go func() { done <- browser.Serve(local) }()
		fmt.Fprintf(cmd.ErrOrStderr(), "WebChat: http://%s/\n", local.Addr())
	}

	go func() { done <- server.Serve(listener) }()
	if session.doctor != nil && session.doctor.host != "" && config.Sessions != nil && config.Sessions.WebChat != nil {
		session.doctor.webchat = handler.DoctorWebChat(session.doctor.host)
	}

	session.completeControl(true)
	if application.ready != nil {
		application.ready()
	}

	if startChat != nil {
		return startChat(chat)
	}

	var requests <-chan *serveRequest
	if !application.supervised && session.temporary == nil {
		incoming, closeControl := offerServeControl(cmd, application.path, config.Listen, "restart")
		defer closeControl()
		requests = incoming
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "Serving %s (remote routing: %t)\n",
		baseURL,
		config.AllowRemote)
	for {
		select {
		case <-ctx.Done():
			drainServer(context.WithoutCancel(ctx), time.Duration(handler.Runtime().RequestTimeout), servers...)
			return nil

		case <-session.webDone:
			return session.webErr

		case <-session.reload:
			if err := profiles.Request(handler.Status().Change.Revision); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), err)
			}

		case request := <-requests:
			if !session.acceptControl(cmd, request, application.path, config, true) {
				continue
			}

			if session.admin != nil {
				continue // The console queued its normal, preflighted restart.
			}

			drainServer(ctx, time.Duration(handler.Runtime().RequestTimeout), servers...)
			return errRestart

		case action := <-session.actions:
			fmt.Fprintf(cmd.ErrOrStderr(), "Draining gateway for %s.\n", action)
			drainServer(ctx, time.Duration(handler.Runtime().RequestTimeout), servers...)
			if action == console.Restart {
				return errRestart
			}

			return errStop

		case exit := <-managed.failed:
			if ctx.Err() != nil {
				return nil
			}

			if managed.current(exit) {
				return fmt.Errorf("managed NPU classifier %q exited", exit.name)
			}

		case err := <-done:
			return err
		}
	}
}

func drainServer(ctx context.Context, timeout time.Duration, servers ...*http.Server) {
	drain, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var pending sync.WaitGroup
	for _, server := range servers {
		pending.Go(func() {
			if err := server.Shutdown(drain); err != nil {
				server.Close()
			}
		})
	}

	pending.Wait()
}

func (chat *conversation) matchingGateway(ctx context.Context, fingerprint string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(chat.settings.WithDefaults().ProbeTimeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, chat.baseURL+"/models", nil)
	if err != nil {
		return false, err
	}

	response, err := chat.send(req)
	if err != nil {
		var failure *net.OpError
		if ctx.Err() == nil && errors.As(err, &failure) && failure.Op == "dial" && errors.Is(failure, connectionRefused) {
			return false, nil
		}

		return false, fmt.Errorf("probe gateway: %w", err)
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get(gateway.ConfigHeader) != fingerprint {
		return false, errors.New("cannot attach to a matching gateway; check API key and --config or restart serve")
	}

	return true, nil
}
