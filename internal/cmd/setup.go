package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/telemetry"
	"github.com/heucuva/llmgw/internal/workflow/setup"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func (application *app) setup() *cobra.Command {
	var output, plannerCache, adminSettings string
	var rotateAdmin bool
	var planner, readLoop, watchdog, runtimeSettings, costs string
	var operations, collectors string
	var listen, classifierURL, classifierModel, workerModel, escalation, classification string
	var modelTemplates string
	var definitions, models, pools, remove, removePools []string
	var allowRemote, pull, explicitDefaults, nonInteractive, web bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Run guided gateway setup (configuration flags select scripted setup)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			configure := func(config *gateway.Config) error {
				if flags.Changed("admin") {
					var settings adminauth.Config
					if err := codec.Decode([]byte(adminSettings), &settings); err != nil {
						return fmt.Errorf("--admin: %w", err)
					}

					config.Admin = &settings
				}

				if flags.Changed("listen") {
					config.Listen = listen
				}

				if flags.Changed("allow-remote") {
					config.AllowRemote = allowRemote
				}

				if flags.Changed("explicit-defaults") {
					config.ExplicitDefaults = explicitDefaults
				}

				if flags.Changed("runtime") {
					if err := codec.Decode([]byte(runtimeSettings), &config.Runtime); err != nil {
						return fmt.Errorf("--runtime: %w", err)
					}
				}

				if flags.Changed("operations") {
					var policy *accounting.Policy
					if err := codec.Decode([]byte(operations), &policy); err != nil {
						return fmt.Errorf("--operations: %w", err)
					}
					config.Operations = policy
				}
				if flags.Changed("telemetry") {
					var policy *telemetry.Policy
					if err := codec.Decode([]byte(collectors), &policy); err != nil {
						return fmt.Errorf("--telemetry: %w", err)
					}
					config.Telemetry = policy
				}
				if flags.Changed("costs") {
					var policy gateway.CostPolicy
					if err := codec.Decode([]byte(costs), &policy); err != nil {
						return fmt.Errorf("--costs: %w", err)
					}

					config.Costs = policy
				}

				if flags.Changed("planner") {
					if err := codec.Decode([]byte(planner), &config.Planner); err != nil {
						return fmt.Errorf("--planner: %w", err)
					}
				}

				if flags.Changed("reasoning-watchdog") {
					if err := codec.Decode([]byte(watchdog), &config.Watchdog); err != nil {
						return fmt.Errorf("--reasoning-watchdog: %w", err)
					}
				}

				if flags.Changed("read-loop") {
					if err := codec.Decode([]byte(readLoop), &config.ReadLoop); err != nil {
						return fmt.Errorf("--read-loop: %w", err)
					}
				}

				if flags.Changed("planner-cache") {
					if err := codec.Decode([]byte(plannerCache), &config.PlannerCache); err != nil {
						return fmt.Errorf("--planner-cache: %w", err)
					}
				}

				if flags.Changed("classification") {
					var policy gateway.ClassificationPolicy
					if err := codec.Decode([]byte(classification), &policy); err != nil {
						return fmt.Errorf("--classification: %w", err)
					}

					config.Classification = policy
				}

				if flags.Changed("escalation") {
					var policy gateway.EscalationPolicy
					if err := codec.Decode([]byte(escalation), &policy); err != nil {
						return fmt.Errorf("--escalation: %w", err)
					}

					if policy.Cooldown <= 0 {
						return errors.New("--escalation requires a positive cooldown")
					}

					group := config.Pool("exceptional")
					group.Defaults.Cooldown, group.Defaults.Schedule = policy.Cooldown, policy.Schedule
					group.Strategy = policy.Strategy
				}

				for _, name := range remove {
					config.RemoveModel(name)
				}

				for _, definition := range definitions {
					var endpoint gateway.Endpoint
					if err := codec.Decode([]byte(definition), &endpoint); err != nil {
						return fmt.Errorf("--endpoint: %w", err)
					}

					if err := config.SetEndpoint(endpoint); err != nil {
						return fmt.Errorf("--endpoint: %w", err)
					}
				}

				if flags.Changed("model-templates") || len(models) > 0 {
					var templates []byte
					if flags.Changed("model-templates") {
						templates = []byte(modelTemplates)
					}

					if err := config.UpdateModels(templates, models); err != nil {
						return err
					}
				}

				config.Pools = slices.DeleteFunc(config.Pools, func(group gateway.PoolConfig) bool {
					return slices.Contains(removePools, group.Name)
				})
				for _, definition := range pools {
					var group gateway.PoolConfig
					if err := codec.Decode([]byte(definition), &group); err != nil {
						return fmt.Errorf("--pool: %w", err)
					}

					if current := config.Pool(group.Name); current != nil {
						*current = group
					} else {
						config.Pools = append(config.Pools, group)
					}
				}

				*config = config.WithPools()
				classifiers := config.Pool("classification").Members
				if flags.Changed("classifier-url") || flags.Changed("classifier-model") {
					if len(classifiers) != 1 {
						return errors.New("expected one classifier; use --model and --pool to configure the classification pool")
					}

					classifier := config.Model(classifiers[0].Model)
					if classifier == nil {
						return errors.New("classification pool references an unknown model")
					}

					if flags.Changed("classifier-url") {
						classifier.BaseURL = classifierURL
						classifier.NPU = nil
					}

					if flags.Changed("classifier-model") {
						classifier.Model = classifierModel
					}
				}

				if flags.Changed("worker-model") {
					worker := config.Model(gateway.DefaultName)
					if worker == nil || slices.ContainsFunc(classifiers, func(member gateway.Member) bool { return member.Model == gateway.DefaultName }) {
						return errors.New("--worker-model requires an endpoint named local")
					}

					worker.Model = workerModel
				}

				return nil
			}

			options := setup.Options{
				Path: application.path, Output: output,
				Authorize: func(config gateway.Config, _ []byte) error { return authorizeAdmin(cmd, config) },
				Ask:       setupPrompt(cmd, application.path),
				ReadPassphrase: func(create bool) ([]byte, error) {
					cmd.PrintErrln("Listener vault:")
					return readPassphrase(cmd, create)
				},
				BeforeSave: func(previous, config gateway.Config) error {
					if pull {
						if err := application.pullModels(cmd.Context(), config, cmd.ErrOrStderr()); err != nil {
							return err
						}
					}

					if flags.Changed("admin") || rotateAdmin || !reflect.DeepEqual(previous.Admin, config.Admin) {
						return setupAdmin(cmd, previous.Admin, config.Admin, rotateAdmin)
					}

					return nil
				},
			}

			cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
				if flag.Changed && flag.Name != "web" && (flag.Name != "non-interactive" || nonInteractive) {
					options.Configure = configure
				}
			})

			var result setup.Result
			var err error
			if web {
				if options.Configure != nil {
					return errors.New("--web is interactive; omit --non-interactive and scripted setup flags")
				}

				result, err = application.webSetup(cmd, options)
			} else {
				result, err = setup.Run(cmd.Context(), options)
			}

			if errors.Is(err, setup.ErrCanceled) {
				cmd.Println("Setup canceled. Profile unchanged.")
				return nil
			}

			if err != nil {
				return err
			}

			if len(result.ListenerKey) != 0 {
				defer clear(result.ListenerKey)
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Listener key %s (shown once): %s\n",
					result.KeyName,
					result.ListenerKey); err != nil {
					return err
				}
			}

			if result.Backup != "" {
				cmd.Println("Backup:", result.Backup)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Configuration: %s\nAPI: http://%s/v1\nRemote routing: %t\n",
				result.Destination,
				result.Config.Listen,
				result.Config.AllowRemote)
			if len(result.MissingEnvs) != 0 {
				cmd.Println("Missing provider variables before serving:", strings.Join(result.MissingEnvs, ", "))
			}

			if application.chat != nil && output == "" && application.path != result.Destination {
				cmd.Println("Profile filename changed. Restart the CLI with the new profile.")
			}

			return nil
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&web, "web", false, "open a temporary, wizard-only setup page in your default browser")
	flags.BoolVar(&nonInteractive, "non-interactive", false, "use the scripted workflow with current settings or new defaults")
	flags.StringVar(&adminSettings, "admin", "", "replace administration policy (JSON); initialize a new dedicated vault if selected")
	flags.BoolVar(&rotateAdmin, "rotate-admin-key", false, "replace the generated admin key and print it once")
	flags.StringVar(&output, "output", "", "convert an existing profile to a new .json, .yaml or .yml file")
	flags.StringVar(&listen, "listen", "", "loopback IP:port for the gateway")
	flags.StringVar(&classifierURL, "classifier-url", "", "local OpenAI-compatible classifier base URL including /v1")
	flags.StringVar(&classifierModel, "classifier-model", "", "classifier model name")
	flags.StringVar(&workerModel, "worker-model", "", "model for the local endpoint")
	flags.StringVar(&classification, "classification", "", "replace classifier prompts, labels, categories and retry pool (JSON object)")
	flags.StringVar(&modelTemplates, "model-templates", "", "replace named model templates (JSON object)")
	flags.StringArrayVar(&models, "model", nil, "add or replace a named model without changing memberships (JSON, repeatable)")
	flags.StringArrayVar(&pools, "pool", nil, "add or replace a pool and its members (JSON, repeatable)")
	flags.StringVar(&runtimeSettings, "runtime", "", "update listener, client, telemetry, web and Ollama settings (JSON)")
	flags.StringVar(&costs, "costs", "", "replace cost tracking, monthly budget and per-million model prices (JSON)")
	flags.StringVar(&operations, "operations", "", "replace encrypted operational ledger and limits (JSON or null)")
	flags.StringVar(&collectors, "telemetry", "", "replace optional Prometheus and OTLP policy (JSON or null)")
	flags.StringVar(&planner, "planner", "", "update planner soft_rounds, controls, budgets and prompt (JSON)")
	flags.StringVar(&readLoop, "read-loop", "", "update read, search, edit and command limits, resets and guidance (JSON)")
	flags.StringVar(&watchdog, "reasoning-watchdog", "", "update reasoning detection and same-pool recovery (JSON)")
	flags.StringVar(&plannerCache, "planner-cache", "", "set encrypted planner cache, search and eviction settings (JSON)")
	flags.StringArrayVar(&removePools, "remove-pool", nil, "remove a named pool or reset a built-in pool (repeatable)")
	flags.StringVar(&escalation, "escalation", "", "shared exceptional worker policy (JSON object)")
	flags.StringArrayVar(&definitions, "endpoint", nil, "import a legacy worker and its workload memberships (JSON, repeatable)")
	flags.StringArrayVar(&remove, "remove", nil, "remove a model and its memberships (repeatable)")
	flags.BoolVar(&allowRemote, "allow-remote", false, "permit routing to explicitly remote workers")
	flags.BoolVar(&explicitDefaults, "explicit-defaults", false, "show defaults and classifier examples as YAML comments or explicit JSON fields")
	flags.BoolVar(&pull, "pull", false, "download configured local Ollama models")
	cmd.MarkFlagsMutuallyExclusive("output", "pull")
	cmd.MarkFlagsMutuallyExclusive("admin", "rotate-admin-key", "output")
	return cmd
}

func printSetupReview(out io.Writer, review *setup.Review) {
	fmt.Fprintf(out, "Profile checks passed (offline). Listener: %s; remote routing: %t.\n",
		review.Listen,
		review.AllowRemote)
	if review.RequireKeys {
		fmt.Fprintln(out, "Saving prepares the listener vault and issues a key if none is active.")
		if review.Passphrase {
			fmt.Fprintln(out, "Enter the listener vault passphrase in this terminal when prompted.")
		}
	} else {
		fmt.Fprintln(out, "Listener access: all local clients (no API key).")
	}

	if review.AdminMode != "" {
		fmt.Fprintf(out, "Administration: %s, web console: %t.\n", review.AdminMode, review.Web)
	}

	if len(review.MissingEnvs) > 0 {
		fmt.Fprintln(out, "Set missing provider variables before serving:", strings.Join(review.MissingEnvs, ", "))
	}

	for _, note := range review.Notes {
		fmt.Fprintln(out, note)
	}

	for _, pool := range review.Pools {
		var names []string
		for _, member := range pool.Members {
			names = append(names, member.Name+" ("+member.Model+")")
		}

		fmt.Fprintf(out, "%s -> %s\n", pool.Name, strings.Join(names, ", "))
		if len(pool.Tasks) != 0 {
			fmt.Fprintln(out, "  Tasks:", strings.Join(pool.Tasks, ", "))
		}
	}

	if review.Backup {
		fmt.Fprint(out, "A verified backup will be kept before replacing this profile. ")
	}
}

func setupPrompt(cmd *cobra.Command, path string) func(setup.Prompt) (string, error) {
	read := plainSetupPrompt(cmd)
	if ui := newTerminalUI(cmd.InOrStdin(), cmd.OutOrStdout()); ui != nil {
		read = func(question setup.Prompt) (string, error) {
			if question.Review != nil {
				var review strings.Builder
				printSetupReview(&review, question.Review)
				fmt.Fprintln(ui.output, "\n"+strings.TrimSpace(cleanText(review.String())))
			}

			for _, destination := range question.Destinations {
				fmt.Fprintln(ui.output, cleanText(destination.Name+": "+destination.Endpoint))
			}

			detail := filepath.Base(path)
			if question.Flow != "setup" {
				detail += "   " + strings.ReplaceAll(question.Flow, "-", " ") + " / " + question.Stage
			}

			prompt := newTerminalPrompt("Setup", detail, question)
			value, err := ui.read(cmd.Context(), prompt)
			if errors.Is(err, io.EOF) || strings.TrimSpace(value) == "/cancel" {
				return "", setup.ErrCanceled
			}

			return value, err
		}
	}

	var catalog string
	return func(prompt setup.Prompt) (string, error) {
		if err := cmd.Context().Err(); err != nil {
			return "", err
		}

		if prompt.ID == "source" {
			for _, name := range []string{"models.json", "models.yaml", "models.yml"} {
				candidate := filepath.Join(filepath.Dir(path), name)
				if info, err := os.Lstat(candidate); err == nil && info.Mode().IsRegular() && candidate != path {
					catalog = candidate
					prompt.Title += "\nModel file found: " + catalog + " (choose import to use it)"
					break
				}
			}
		}

		if prompt.ID == "file" {
			prompt.Default = catalog
		}

		value, err := read(prompt)
		if err != nil || prompt.ID != "file" {
			return value, err
		}

		value = strings.TrimSpace(value)
		if value == "" {
			value = prompt.Default
		}

		data, err := os.ReadFile(strings.Trim(value, `"'`))
		return string(data), err
	}
}

func plainSetupPrompt(cmd *cobra.Command) func(setup.Prompt) (string, error) {
	input := bufio.NewReader(cmd.InOrStdin())
	return func(prompt setup.Prompt) (string, error) {
		fmt.Fprintf(cmd.OutOrStdout(), "\n[%s] ", prompt.Flow)
		if prompt.Review != nil {
			printSetupReview(cmd.OutOrStdout(), prompt.Review)
		}

		fmt.Fprintln(cmd.OutOrStdout(), prompt.Title)
		for _, destination := range prompt.Destinations {
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", destination.Name, destination.Endpoint)
		}

		if prompt.Multiline {
			fmt.Fprintln(cmd.OutOrStdout(), "For multiple lines, start with --- and end with ... on separate lines.")
		}

		for index, option := range prompt.ChoiceButtons {
			fmt.Fprintf(cmd.OutOrStdout(), "  %d. %s: %s\n",
				index+1,
				option.Value,
				option.Description)
		}

		if prompt.Default != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "[%s] ", prompt.Default)
		}

		readLine := func() (string, error) {
			line, err := input.ReadString('\n')
			if err == io.EOF && line == "" || strings.TrimSpace(line) == "/cancel" {
				return "", setup.ErrCanceled
			}

			if err != nil && err != io.EOF {
				return "", err
			}

			return line, nil
		}

		fmt.Fprint(cmd.OutOrStdout(), "> ")
		line, err := readLine()
		if err != nil {
			return "", err
		}

		value := strings.TrimSpace(line)
		if prompt.Multiline && (value == "---" || value == "pools:" || strings.HasPrefix(value, "- ")) {
			var block strings.Builder
			if value != "---" {
				block.WriteString(line)
				fmt.Fprintln(cmd.OutOrStdout(), "End with ... on a separate line.")
			}

			for {
				line, err := readLine()
				if err != nil {
					return "", err
				}

				if strings.TrimSpace(line) == "..." {
					return block.String(), nil
				}

				block.WriteString(line)
			}
		}

		return value, nil
	}
}
