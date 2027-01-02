package cmd

import (
	"context"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

var version = "dev"

func defaultProfile(dir string) (string, error) {
	const preferred = "config.yaml"
	for _, name := range []string{preferred, "config.yml", "config.json"} {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); err == nil {
			return path, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}

	return filepath.Join(dir, preferred), nil
}

func Execute(ctx context.Context) error {
	return newRoot().ExecuteContext(ctx)
}

type app struct {
	ready           func()
	supervised      bool
	path            string
	reuseOllamaOnly bool
	chat            *conversation
	openBrowser     func(string) error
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
			if application.path != "" || cmd.Name() == "webchat" || cmd.Name() == "media" || cmd.Name() == "talk" || cmd.Name() == "cli" && cmd.Flags().Changed("session") {
				return nil
			}

			dir, err := os.UserConfigDir()
			if err != nil {
				return err
			}

			application.path, err = defaultProfile(filepath.Join(dir, "llmgw"))
			return err
		},
	}
	root.PersistentFlags().StringVarP(&application.path, "config", "c", "", "JSON or YAML configuration file (default: user config directory/llmgw/config.yaml; also finds config.yml and config.json)")
	root.PersistentFlags().String("env-file", "", "Read fallback model provider credentials from a local file (doctor, serve, cli, models and workflows)")
	root.PersistentFlags().String("admin-key-file", "", "Private RSA PEM or generated admin key file for local administration")
	root.PersistentFlags().Bool("admin-browser", false, "Authorize this command with an enrolled passkey or OpenID Connect in a browser")
	root.MarkFlagsMutuallyExclusive("admin-key-file", "admin-browser")
	root.PersistentFlags().Bool("admin-passphrase", false, "Prompt for the separate admin vault passphrase, or add a recovery slot during setup")
	root.PersistentFlags().Bool("provider-passphrase", false, "Prompt for the separate provider vault passphrase, or add a recovery slot during providers init")
	root.PersistentFlags().Bool("assistant-passphrase", false, "Prompt for the assistant data vault passphrase, or add a recovery slot during assistant init")
	root.AddCommand(adminCommand())
	root.AddCommand(serviceCommand(), updateCommand(), migrationCommand())
	root.AddCommand(extensionsCommand(), skillsCommand(), browserCommand(), recoveryCommand(), diagnosticsCommand())
	root.AddCommand(application.models(), application.providers(), application.assistant())
	root.AddCommand(webChatCommand())
	root.AddCommand(application.acp())
	root.AddCommand(mediaCommand(false), mediaCommand(true))
	root.AddCommand(controlCommand(), nodeCommand())
	root.AddCommand(application.setup(), application.cli(), application.serve(), application.status(), application.cache(), npuCommand())
	application.workflowCommands(root)
	rootCommands.addTo(root)
	return root
}
