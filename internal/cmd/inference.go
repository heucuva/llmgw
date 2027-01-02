package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/profile"
	"github.com/spf13/cobra"
)

func (application *app) inferenceCommands(parent *cobra.Command) {
	flags := parent.PersistentFlags()
	flags.Bool("live", false, "Use the running admin console and reload workflow edits")
	flags.Uint16("web-port", 0, "Override the profile's console port")
	flags.String("console-key-env", "", "Read the active console session key from this environment variable")
	flags.String("console-key-file", "", "Read the active console session key from this private file")
	parent.MarkFlagsMutuallyExclusive("console-key-file", "console-key-env")
	local := parent.RunE
	parent.RunE = func(cmd *cobra.Command, args []string) error {
		if liveWorkflows(cmd) {
			return application.inferenceCommand(cmd, args)
		}

		return local(cmd, args)
	}

	add := func(use, description string, args cobra.PositionalArgs) *cobra.Command {
		command := &cobra.Command{Use: use, Short: description, Args: args, RunE: application.inferenceCommand}
		parent.AddCommand(command)
		return command
	}
	add("list", "List inference workflows, including disabled and deleted built-ins", cobra.NoArgs)
	show := add("show NAME", "Inspect the definition and effective settings", cobra.ExactArgs(1))
	show.Flags().Bool("definition", false, "Print only the editable definition for create or edit")
	add("create NAME FILE", "Add a new inference workflow from JSON or YAML", cobra.ExactArgs(2))
	add("edit NAME FILE", "Replace a definition from JSON or YAML without changing enablement", cobra.ExactArgs(2))
	add("enable NAME", "Enable an inference workflow", cobra.ExactArgs(1))
	add("disable NAME", "Disable without losing the definition", cobra.ExactArgs(1))
	remove := add("delete NAME", "Remove a workflow or suppress a built-in", cobra.ExactArgs(1))
	restore := add("restore NAME", "Discard overrides and restore a built-in", cobra.ExactArgs(1))
	for _, command := range []*cobra.Command{remove, restore} {
		command.Flags().Bool("yes", false, "Confirm discarding the saved definition")
	}
	run := add("run NAME PROMPT...", "Run inference on the live gateway without client tools", cobra.MinimumNArgs(2))
	clientTokenFlags(run)
	run.Flags().StringToString("input", nil, "Workflow selection as name=value (repeatable)")
	run.Flags().String("api-key-name", "", "Select an active listener key by USER/NAME in the admin console")
	run.MarkFlagsMutuallyExclusive("api-key-name", "api-key-file", "api-key-env")
	add("history [ID]", "List recent workflows or inspect a manual run on the live console", cobra.MaximumNArgs(1))
}

func liveWorkflows(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	live, _ := flags.GetBool("live")
	return live || cmd.Name() == "run" || cmd.Name() == "history" || flags.Changed("console-key-file") || flags.Changed("console-key-env") || flags.Changed("web-port")
}

func (application *app) inferenceCommand(cmd *cobra.Command, args []string) error {
	config, err := gateway.Load(application.path)
	if err != nil {
		return err
	}
	flags := cmd.Flags()
	action := cmd.Name()
	format, _ := flags.GetString("output")
	if !flags.Changed("output") {
		format = config.Runtime.WithDefaults().WorkflowOutput
	}
	if format != "quiet" && format != "console" && format != "json" {
		return errors.New("expected --output console, json or quiet")
	}
	printValue := func(value any) error {
		if format == "quiet" {
			return nil
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		if format == "console" {
			encoder.SetIndent("", "  ")
		}
		return encoder.Encode(value)
	}
	if action == "delete" || action == "restore" {
		if yes, _ := flags.GetBool("yes"); !yes {
			return errors.New("pass --yes to discard the saved definition")
		}
	}

	live := liveWorkflows(cmd)
	var library *gateway.WorkflowLibrary
	var client *workflowClient
	if live {
		client, err = workflowConsole(cmd, config)
		if err != nil {
			return err
		}
		library = new(gateway.WorkflowLibrary)
		err = client.workflowAPI(cmd, "GET", "", "", nil, library)
		if err == nil {
			var source []byte
			source, err = os.ReadFile(application.path)
			if err == nil && gateway.WorkflowRevision(source) != library.Revision {
				return errors.New("console profile does not match --config")
			}
		}
	} else {
		if err := authorizeAdmin(cmd, config); err != nil {
			return err
		}
		library, err = gateway.OpenWorkflowLibrary(application.path, gateway.AdminWorkflowPermissions)
	}
	if err != nil {
		return err
	}

	switch action {
	case "workflows", "list":
		entries := make([]map[string]any, 0, len(library.Entries))
		if application.chat != nil && application.chat.showSetup {
			entries = append(entries, map[string]any{"name": "setup", "status": "disabled", "builtin": true, "system": true})
		}

		for _, entry := range library.Entries {
			entries = append(entries, map[string]any{"name": entry.Name, "status": entry.Status, "builtin": entry.Builtin, "overridden": entry.Overridden})
		}
		return printValue(entries)
	case "show":
		for _, entry := range library.Entries {
			if entry.Name == args[0] {
				if definition, _ := flags.GetBool("definition"); definition {
					return printValue(entry.Definition)
				}

				return printValue(entry)
			}
		}
		return errors.New("unknown inference workflow")
	case "history":
		path := "/runs"
		if len(args) > 0 {
			if strings.ContainsAny(args[0], "./\\%?#") || args[0] == "" {
				return errors.New("invalid run ID")
			}
			path += "/" + args[0]
		}
		var result json.RawMessage
		if err := client.workflowAPI(cmd, "GET", path, "", nil, &result); err != nil {
			return err
		}
		return printValue(result)
	case "run":
		var result gateway.WorkflowResult
		values, err := flags.GetStringToString("input")
		if err != nil {
			return err
		}

		input := map[string]any{"name": args[0], "prompt": strings.Join(args[1:], " ")}
		if len(values) != 0 {
			input["inputs"] = values
		}

		if err := client.workflowAPI(cmd, "POST", "/run", library.Revision, input, &result); err != nil {
			return err
		}
		if format == "console" {
			cmd.Printf("%s %s: %s\n%s\n",
				result.Name,
				result.ID,
				result.State,
				cleanText(result.Output))
		} else if err := printValue(result); err != nil {
			return err
		}
		if result.Error != "" {
			return errors.New(cleanText(result.Error))
		}
		return nil
	}

	change := gateway.WorkflowChange{Action: action, Name: args[0]}
	if action == "create" || action == "edit" {
		change.Definition = new(gateway.WorkflowDefinition)
		if err := profile.Read(args[1], change.Definition); err != nil {
			return err
		}
	}
	var result map[string]string
	if live {
		err = client.workflowAPI(cmd, "PUT", "", library.Revision, change, &result)
	} else {
		var backup string
		backup, err = library.Save(library.Revision, change)
		result = map[string]string{"state": "saved", "backup": backup}
		if err == nil && format == "console" {
			cmd.PrintErrln("Saved to disk. For a running gateway, use Drain and reload or type reload in serve.")
		}
	}
	if err != nil {
		return err
	}
	return printValue(result)
}

type workflowClient struct {
	*conversation
	keyed bool
}

func workflowConsole(cmd *cobra.Command, config gateway.Config) (*workflowClient, error) {
	return runningConsole(cmd, config, "/api/inference-workflows")
}

func runningConsole(cmd *cobra.Command, config gateway.Config, path string) (*workflowClient, error) {
	var policy adminauth.Config
	if config.Admin != nil {
		policy = *config.Admin
	}
	policy = policy.WithDefaults()
	port := *policy.WebPort
	if cmd.Flags().Changed("web-port") {
		port, _ = cmd.Flags().GetUint16("web-port")
	}
	if port == 0 {
		return nil, errors.New("specify the running console's --web-port")
	}
	host := "127.0.0.1"
	if policy.Mode != adminauth.Ephemeral {
		host = "localhost"
	}
	client := newConversation(config)
	client.baseURL = fmt.Sprintf("http://%s:%d%s", host, port, path)
	client.client.Transport = &http.Transport{DisableKeepAlives: true}
	token, err := readToken(cmd, "console-key", "Console session key")
	client.token = token
	return &workflowClient{conversation: client, keyed: config.APIKeys != nil}, err
}

func (client *workflowClient) workflowListener(cmd *cobra.Command, req *http.Request) error {
	flags := cmd.Flags()
	if !client.keyed {
		if flags.Changed("api-key-name") || flags.Changed("api-key-file") || flags.Changed("api-key-env") {
			return errors.New("this profile does not use listener API keys")
		}

		return nil
	}

	if flags.Changed("api-key-name") {
		choice, _ := flags.GetString("api-key-name")
		_, name, ok := strings.Cut(choice, "/")
		if !ok || name == "" || strings.Contains(name, "/") || strings.ContainsAny(choice, " \t\r\n") {
			return errors.New("expected --api-key-name USER/NAME")
		}

		req.Header.Set("X-LLMGW-Key-Name", choice)
		return nil
	}

	token, err := clientToken(cmd)
	if err != nil {
		return err
	}

	secret, err := token.Open()
	if err != nil {
		return err
	}

	req.Header.Set("X-LLMGW-Key", string(secret.Bytes()))
	secret.Destroy()
	return nil
}

func (client *workflowClient) workflowAPI(cmd *cobra.Command, method, path, revision string, input, output any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(cmd.Context(), method, client.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if revision != "" {
		req.Header.Set("If-Match", revision)
	}
	if path == "/run" {
		if err := client.workflowListener(cmd, req); err != nil {
			return err
		}
	}

	client.client.Timeout = time.Duration(client.settings.RequestTimeout)
	response, err := client.send(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, int64(client.settings.ErrorBytes)))
		return fmt.Errorf("%s: %s", response.Status, cleanText(string(message)))
	}
	if response.Header.Get("X-LLMGW-History") == "failed" {
		cmd.PrintErrln("Run finished but encrypted history could not be saved.")
	}
	if response.Header.Get("X-LLMGW-Settings") == "failed" {
		cmd.PrintErrln("Could not save the listener preference.")
	}

	return json.NewDecoder(response.Body).Decode(output)
}
