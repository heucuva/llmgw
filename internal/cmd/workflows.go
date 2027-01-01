package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/profile"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/spf13/cobra"
)

func workflowFlags(cmd *cobra.Command, options *workflow.Options) {
	flags := cmd.PersistentFlags()
	flags.StringVar(&options.Team, "team", "", "Select a configured workflow team instead of detecting it")
	flags.BoolVar(&options.ProjectWorkflows, "allow-project-workflows", false, "Trust workflow definitions under .llmgw/workflows")
	flags.BoolVar(&options.ProjectBackends, "allow-project-backends", false, "Trust project backend commands and role overrides")
}

func (application *app) workflowCommands(root *cobra.Command) {
	add := func(use, short string, check cobra.PositionalArgs) *cobra.Command {
		var options workflow.Options
		cmd := &cobra.Command{Use: use, Short: short, Args: check}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			options.Profile = application.path
			return runWorkflowCommand(cmd, args, options, application.chat != nil && application.chat.showSetup)
		}

		workflowFlags(cmd, &options)
		flags := cmd.PersistentFlags()
		flags.StringVar(&options.Directory, "dir", ".", "Workflow project directory")
		flags.String("output", "console", "Output format: console, json or quiet")
		flags.Bool("debug", false, "Print workflow diagnostics to stderr")
		root.AddCommand(cmd)
		return cmd
	}

	application.inferenceCommands(add("workflows", "List workflows and manage inference workflows", cobra.NoArgs))
	add("backends", "List workflow model and command availability", cobra.NoArgs)
	add("roles", "List resolved workflow roles", cobra.NoArgs)
	add("teams", "List workflow teams", cobra.NoArgs)
	add("ecosystems", "List workflow project relationships", cobra.NoArgs)
	add("doctor", "Check workflow definitions and backend availability offline", cobra.NoArgs)
	add("validate NAME", "Validate a workflow without running it", cobra.ExactArgs(1))
	initCmd := add("init", "Create a starter workflow without overwriting files", cobra.NoArgs)
	initCmd.Flags().Bool("project", false, "Initialize the project workflow directory")
	initCmd.Flags().Bool("global", false, "Initialize the profile workflow directory")
	initCmd.MarkFlagsMutuallyExclusive("project", "global")
	initCmd.MarkFlagsOneRequired("project", "global")
	run := add("run NAME [key=value ...]", "Execute a workflow", cobra.MinimumNArgs(1))
	runs := add("runs", "List, inspect or resume encrypted workflow runs", cobra.NoArgs)
	for _, cmd := range []*cobra.Command{run, runs} {
		cmd.PersistentFlags().Bool("passphrase", false, "Unlock the listener vault with a passphrase")
	}

	run.Flags().Bool("dry-run", false, "Preview without running commands, calling models or opening the vault")
	resume := &cobra.Command{Use: "resume ID", Short: "Resume unfinished steps or decide a pending local apply", Args: cobra.ExactArgs(1), RunE: runs.RunE}
	resume.Flags().Bool("dry-run", false, "Preview the saved request against the current workflow")
	resume.Flags().String("approve", "", "Apply the pending change with this exact review digest")
	resume.Flags().String("deny", "", "Deny the pending change with this exact review digest")
	resume.MarkFlagsMutuallyExclusive("dry-run", "approve", "deny")
	runs.AddCommand(resume,
		&cobra.Command{Use: "show ID", Args: cobra.ExactArgs(1), Short: "Read a saved workflow run", RunE: runs.RunE},
		&cobra.Command{Use: "list", Args: cobra.NoArgs, Short: "List saved runs", RunE: runs.RunE})
}

func runWorkflowCommand(cmd *cobra.Command, args []string, options workflow.Options, showSetup bool) error {
	format, _ := cmd.Flags().GetString("output")
	if format != "console" && format != "json" && format != "quiet" {
		return errors.New("expected --output console, json or quiet")
	}

	printValue := func(value any, err error) error {
		if format == "quiet" || value == nil {
			return err
		}

		encoder := json.NewEncoder(cmd.OutOrStdout())
		if format == "console" {
			if run, ok := value.(*workflow.Run); ok && run != nil {
				cmd.Printf("%s %s: %s\n", run.Name, run.ID, run.State)
				if review := run.Approval; review != nil {
					cmd.Printf("Project: %q\nStep: %s (source: %s)\nPatch: %q\nVerify: %q\nRollback: %t\n",
						run.Directory,
						review.Step,
						review.Source,
						review.Patch,
						review.Verify,
						review.Rollback)
					for _, target := range review.Targets {
						cmd.Printf("Target: %q (%#o)\n  Before SHA-256: %s\n  After SHA-256:  %s\n",
							target.Path,
							target.Mode,
							target.Before,
							target.After)
					}

					cmd.Printf("Expires: %s\nReview digest: %s\n",
						review.Expires,
						review.Digest)
					return err
				}

				for _, step := range run.Steps {
					cmd.Printf("\n%s (%d ms)\n%s\n", step.Name, step.DurationMS, step.Output)
					if step.Error != "" {
						cmd.Println(step.Error)
					}
				}

				return err
			}

			encoder.SetIndent("", "  ")
		}

		return errors.Join(err, encoder.Encode(value))
	}

	path, err := filepath.Abs(options.Profile)
	if err != nil {
		return err
	}

	options.Profile = path
	config, err := gateway.Load(path)
	if err != nil {
		return err
	}

	if err := authorizeAdmin(cmd, config); err != nil {
		return err
	}

	settings := config.Runtime.WithDefaults()
	if !cmd.Flags().Changed("output") {
		format = settings.WorkflowOutput
	}

	if !cmd.Flags().Changed("dir") && settings.WorkflowDirectory != "" {
		options.Directory = settings.WorkflowDirectory
	}

	if !cmd.Flags().Changed("team") {
		options.Team = settings.WorkflowTeam
	}

	if cmd.Name() == "init" {
		dir := filepath.Dir(path)
		if project, _ := cmd.Flags().GetBool("project"); project {
			dir = filepath.Join(options.Directory, ".llmgw")
		}

		name := filepath.Join(dir, "workflows", "ask.yaml")
		if err := (profile.Document{Settings: workflow.Starter()}).Write(name, true); err != nil {
			return err
		}

		return printValue(name, nil)
	}

	var history *workflow.History
	var prior *workflow.Run
	var approval string
	var request workflow.Request
	dry, _ := cmd.Flags().GetBool("dry-run")
	if cmd.Name() == "runs" || cmd.Parent().Name() == "runs" || cmd.Name() == "run" && !dry {
		if config.APIKeys != nil {
			store, err := openVault(cmd, config.APIKeys)
			if err != nil {
				return err
			}

			history, err = workflow.NewHistory(path, store)
			if err != nil {
				return err
			}
		}

		switch cmd.Name() {
		case "runs", "list":
			return printValue(history.List(""))
		case "show":
			return printValue(history.Read(args[0]))
		case "resume":
			if cmd.Flags().Changed("dir") || cmd.Flags().Changed("team") {
				return errors.New("resume uses the original project directory and team")
			}

			if cmd.Flags().Changed("deny") {
				digest, _ := cmd.Flags().GetString("deny")
				return printValue(history.Deny(args[0], digest))
			}

			approval, _ = cmd.Flags().GetString("approve")
			if cmd.Flags().Changed("approve") && approval == "" {
				return errors.New("--approve requires the pending review digest")
			}

			prior, err = history.Read(args[0])
			if err != nil {
				return err
			}

			options.Directory, options.Team, request = prior.Directory, prior.Team, prior.Request
		}
	}

	if config.ProviderVault != nil && (cmd.Name() == "run" && !dry || cmd.Name() == "resume") {
		if err := bindProviders(cmd, &config); err != nil {
			return err
		}
	}

	runner, err := workflow.Open(options, config, config.WorkflowModels())
	if err != nil {
		return err
	}

	if debug, _ := cmd.Flags().GetBool("debug"); debug || !cmd.Flags().Changed("debug") && *settings.WorkflowDebug {
		cmd.PrintErrf("project=%s team=%s ecosystem=%s history=%t\n", runner.Directory, runner.Team, runner.Ecosystem, history != nil)
	}

	switch cmd.Name() {
	case "workflows":
		names := runner.Names()
		if showSetup {
			names = append(names, "setup (system, disabled)")
		}

		for _, entry := range config.WorkflowCatalog() {
			if entry.Status != "deleted" {
				names = append(names, entry.Name)
			}
		}
		return printValue(names, nil)
	case "backends":
		return printValue(runner.BackendsStatus(), nil)
	case "roles":
		return printValue(runner.Roles, nil)
	case "teams":
		return printValue(runner.Teams, nil)
	case "ecosystems":
		return printValue(runner.Ecosystems, nil)
	case "doctor":
		for _, name := range runner.Names() {
			if _, err := runner.Plan(workflow.Request{Name: name}, true); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}

		return printValue(map[string]any{"workflows": runner.Names(), "backends": runner.BackendsStatus(), "team": runner.Team, "ecosystem": runner.Ecosystem}, nil)
	case "validate":
		return printValue(runner.Plan(workflow.Request{Name: args[0]}, true))
	case "run":
		request = workflow.Request{Name: args[0], Args: make(map[string]string)}
		for _, arg := range args[1:] {
			key, value, ok := strings.Cut(arg, "=")
			if _, duplicate := request.Args[key]; key == "" || !ok || duplicate {
				return errors.New("use distinct key=value arguments")
			}

			request.Args[key] = value
		}
	}

	var plan *workflow.Plan
	if prior != nil {
		plan, err = runner.Resume(prior)
	} else {
		plan, err = runner.Plan(request, false)
	}

	if err != nil {
		return err
	}

	if dry {
		return printValue(plan, nil)
	}

	var run *workflow.Run
	if approval != "" {
		run, err = plan.Approve(cmd.Context(), prior, history, approval)
	} else {
		run, err = plan.Execute(cmd.Context(), prior, history)
	}

	if run == nil {
		return err
	}

	if err == nil && run.Approval != nil {
		err = fmt.Errorf("workflow paused for approval; inspect with llmgw runs show %s", run.ID)
	}

	return printValue(run, err)
}
