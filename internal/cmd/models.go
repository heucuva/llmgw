package cmd

import (
	"encoding/json"
	"errors"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func (application *app) models() *cobra.Command {
	const defaultProbeTokens = 64
	var discover, target string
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

			checking := cmd.Flags().Changed("probe")
			if checking && (target == "" || probe.Capability == "") || !checking && (cmd.Flags().Changed("probe-tokens") || cmd.Flags().Changed("probe-prompt")) {
				return errors.New("capability checks require --probe REGISTRATION and --capability NAME")
			}

			name := discover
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

			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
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
	command.MarkFlagsMutuallyExclusive("discover", "probe")
	return command
}
