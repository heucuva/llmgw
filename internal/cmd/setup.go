package cmd

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func (application *app) setup() *cobra.Command {
	var output, plannerCache, adminSettings string
	var rotateAdmin bool
	var planner, readLoop, watchdog, runtimeSettings, costs string
	var listen, classifierURL, classifierModel, workerModel, escalation, classification string
	var modelTemplates string
	var definitions, models, pools, remove, removePools []string
	var allowRemote, pull, explicitDefaults bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Initialize or update the gateway configuration",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := gateway.Load(application.path)
			if errors.Is(err, os.ErrNotExist) && output == "" {
				config = gateway.DefaultConfig()
			} else if err != nil {
				return err
			}

			previous := config.Admin
			if err := authorizeAdmin(cmd, config); err != nil {
				return err
			}

			flags := cmd.Flags()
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

			config = config.WithPools()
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

			if err := config.Validate(); err != nil {
				return err
			}

			if pull {
				if err := application.pullModels(cmd.Context(), config, cmd.ErrOrStderr()); err != nil {
					return err
				}
			}

			if flags.Changed("admin") || rotateAdmin {
				if err := setupAdmin(cmd, previous, config.Admin, rotateAdmin); err != nil {
					return err
				}
			}

			destination, save := application.path, config.Save
			if output != "" {
				destination, save = output, config.SaveNew
			}

			if err := save(destination); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Configuration: %s\nAPI: http://%s/v1\nRemote routing: %t\n",
				destination,
				config.Listen,
				config.AllowRemote)
			return nil
		},
	}
	flags := cmd.Flags()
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
