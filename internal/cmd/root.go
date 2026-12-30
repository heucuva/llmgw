package cmd

import (
	"context"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

var version = "dev"

func Execute(ctx context.Context) error {
	return newRoot().ExecuteContext(ctx)
}

type app struct {
	path            string
	reuseOllamaOnly bool
	chat            *conversation
}

type commandGroup []func() *cobra.Command

func (group *commandGroup) register(template cobra.Command, configure ...func(*cobra.Command)) {
	*group = append(*group, func() *cobra.Command {
		cmd := template
		for _, setup := range configure {
			setup(&cmd)
		}

		return &cmd
	})
}

func (group commandGroup) addTo(parent *cobra.Command) {
	for _, build := range group {
		parent.AddCommand(build())
	}
}

var rootCommands commandGroup

func newRoot() *cobra.Command {
	return new(app).root()
}

func (application *app) root() *cobra.Command {
	root := &cobra.Command{
		Use:           "llmgw",
		Version:       version,
		Short:         "Classify requests locally and route them to available LLMs",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if application.path != "" {
				return nil
			}

			dir, err := os.UserConfigDir()
			if err != nil {
				return err
			}

			application.path = filepath.Join(dir, "llmgw", "config.json")
			return nil
		},
	}
	root.PersistentFlags().StringVarP(&application.path, "config", "c", "", "JSON or YAML configuration file (default: user config directory/llmgw/config.json)")
	root.PersistentFlags().String("admin-key-file", "", "Private RSA PEM or generated admin key file for local administration")
	root.PersistentFlags().Bool("admin-browser", false, "Authorize this command with an enrolled passkey or OpenID Connect in a browser")
	root.MarkFlagsMutuallyExclusive("admin-key-file", "admin-browser")
	root.PersistentFlags().Bool("admin-passphrase", false, "Prompt for the separate admin vault passphrase, or add a recovery slot during setup")
	root.AddCommand(adminCommand())
	root.AddCommand(application.setup(), application.cli(), application.serve(), application.status(), application.cache(), npuCommand())
	application.workflowCommands(root)
	rootCommands.addTo(root)
	return root
}
