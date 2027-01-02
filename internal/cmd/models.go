package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func (application *app) models() *cobra.Command {
	const defaultProbeTokens = 64
	var discover, target string
	var refresh, cached, apply string
	var inventory bool
	var probe gateway.ModelProbe
	command := &cobra.Command{
		Use:   "models",
		Short: "List models offline, discover a catalog or check one model capability",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := gateway.Load(application.path)
			if err != nil {
				return err
			}

			if err := authorizeAdmin(cmd, config); err != nil {
				return err
			}

			if err := bindEnvironment(cmd, &config); err != nil {
				return err
			}

			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			if inventory {
				return encoder.Encode(gateway.ProviderInventory())
			}

			if cached != "" {
				result, err := config.CachedCatalog(application.path, cached)
				if err != nil {
					return err
				}

				return encoder.Encode(result)
			}

			if cmd.Flags().Changed("apply") && (refresh == "" || apply == "") {
				return errors.New("use --refresh REGISTRATION --apply REVISION")
			}

			checking := cmd.Flags().Changed("probe")
			if checking && (target == "" || probe.Capability == "") || !checking && (cmd.Flags().Changed("probe-tokens") || cmd.Flags().Changed("probe-prompt")) {
				return errors.New("capability checks require --probe REGISTRATION and --capability NAME")
			}

			name := discover
			if refresh != "" {
				name = refresh
			}
			if checking {
				name = target
			}

			if name != "" {
				if model := config.Model(name); model != nil && config.ProviderAccounts[model.Account].Vault {
					if err := bindProviders(cmd, &config); err != nil {
						return err
					}
				}
			}

			if refresh != "" {
				result, err := config.RefreshCatalog(cmd.Context(), application.path, refresh, apply)
				if err != nil {
					return err
				}

				return encoder.Encode(result)
			}

			if checking {
				if err := config.ProbeModel(cmd.Context(), target, probe); err != nil {
					return err
				}

				return encoder.Encode(map[string]any{"registration": target, "capability": probe.Capability, "matched": true})
			}

			models := make([]gateway.ProviderModel, 0, len(config.Models))
			if discover != "" {
				models, err = config.DiscoverModels(cmd.Context(), discover)
				if err != nil {
					return err
				}
			} else {
				for _, model := range config.Models {
					models = append(models, gateway.ProviderModel{
						Account: model.Account, Protocol: model.Protocol,
						ID: model.Model, Name: model.Name, MaxInput: int(model.MaxInputTokens), MaxOutput: int(model.MaxOutputTokens),
					})
				}
			}

			return encoder.Encode(models)
		},
	}
	command.Flags().StringVar(&discover, "discover", "", "Query one configured HTTP model catalog by registration name without changing the profile")
	command.Flags().StringVar(&target, "probe", "", "Send a potentially billable check to one HTTP model registration")
	command.Flags().StringVar(&probe.Capability, "capability", "", "Check chat or responses (optionally suffixed -stream, -tools or -structured), or embeddings")
	command.Flags().IntVar(&probe.OutputTokens, "probe-tokens", defaultProbeTokens, "Maximum output tokens for a generation check")
	command.Flags().StringVar(&probe.Prompt, "probe-prompt", "", "Override the synthetic check input with non-sensitive test text")
	command.MarkFlagsRequiredTogether("probe", "capability")
	command.Flags().BoolVar(&inventory, "inventory", false, "List transport coverage, not live provider certification")
	command.Flags().StringVar(&refresh, "refresh", "", "Preview one provider catalog refresh by registration")
	command.Flags().StringVar(&apply, "apply", "", "Save the reviewed --refresh revision without activating models")
	command.Flags().StringVar(&cached, "cached", "", "Read a previously reviewed catalog offline")
	command.MarkFlagsMutuallyExclusive("discover", "probe", "inventory", "cached", "refresh")
	command.AddCommand(application.runtimeCommand())
	return command
}

func (application *app) runtimeCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "runtime NAME status|start|stop|pull|load|unload",
		Short: "Manage a dedicated model through the running local admin console",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := gateway.Load(application.path)
			if err != nil {
				return err
			}

			name, action := args[0], args[1]
			if config.LocalRuntimes == nil || config.LocalRuntimes.Servers[name].Kind == "" ||
				!slices.Contains([]string{"status", "start", "stop", "pull", "load", "unload"}, action) {
				return errors.New("expected a registered runtime and a supported action")
			}

			client, err := runningConsole(cmd, config, "/api/runtimes/"+url.PathEscape(name)+"/"+action)
			if err != nil {
				return err
			}

			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, client.baseURL, nil)
			if err != nil {
				return err
			}

			response, err := client.send(req)
			if err != nil {
				return err
			}

			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				message, _ := io.ReadAll(io.LimitReader(response.Body, int64(client.settings.ErrorBytes)))
				return fmt.Errorf("%s: %s", response.Status, cleanText(string(message)))
			}

			var result gateway.LocalRuntimeStatus
			if err := json.NewDecoder(io.LimitReader(response.Body, int64(client.settings.ReplyBytes))).Decode(&result); err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	flags := command.Flags()
	flags.Uint16("web-port", 0, "Port of the active local console")
	flags.String("console-key-env", "", "Read the temporary admin console key from this environment variable")
	flags.String("console-key-file", "", "Read the temporary admin console key from this private file")
	command.MarkFlagsMutuallyExclusive("console-key-file", "console-key-env")
	command.MarkFlagRequired("web-port")
	return command
}
