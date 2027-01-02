package cmd

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func hubCommand() *cobra.Command {
	var a gateway.HubArtifact
	var file, tokenEnv string
	var publish bool
	cmd := &cobra.Command{
		Use: "hub search|import|publish skill|template QUERY-OR-NAME", Short: "Explicitly search, import or publish compatible public ClawHub artifacts",
		Args: cobra.ExactArgs(3), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			action := args[0]
			a.Family, a.Name = args[1], args[2]
			var token string
			var input []byte
			if action == "publish" {
				if !publish || tokenEnv == "" || file == "" {
					return errors.New("public upload requires --publish-publicly, --token-env and --file")
				}
				token = os.Getenv(tokenEnv)
				path, err := filepath.Abs(file)
				if err != nil {
					return err
				}
				input, err = gateway.ReadLocalFile(path, 4_000_000)
				if err != nil {
					return err
				}
			} else if tokenEnv != "" || publish || action == "import" && file == "" {
				return errors.New("imports require --file; credentials are only used to publish")
			}
			reply, err := a.ClawHub(cmd.Context(), action, args[2], token, input)
			if err != nil {
				return err
			}
			if action == "import" {
				return newArtifact(file, reply)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(reply))
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&a.Version, "version", "", "Exact release version")
	flags.StringVar(&a.SHA256, "sha256", "", "Independent artifact digest")
	flags.StringVar(&a.DisplayName, "display-name", "", "Public title")
	flags.StringVar(&a.Changelog, "changelog", "", "Public change description")
	flags.StringVar(&file, "file", "", "Explicit input file or new import destination")
	flags.StringVar(&tokenEnv, "token-env", "", "Publisher token environment variable")
	flags.BoolVar(&publish, "publish-publicly", false, "Consent to upload this exact artifact to ClawHub")
	return cmd
}

func extensionControl() *cobra.Command {
	var input gateway.ExtensionControl
	cmd := &cobra.Command{
		Use:   "control NAME search|preview|install|upgrade|enable|disable|reload|health|status|rollback",
		Short: "Manage a configured slot through the running local administrator console",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := cmd.Flags().GetString("config")
			if err != nil {
				return err
			}
			cfg, err := gateway.Load(path)
			if err != nil {
				return err
			}
			if cfg.Extensions == nil || cfg.Extensions.Slots[args[0]].Capability == "" ||
				!slices.Contains([]string{"search", "preview", "install", "upgrade", "enable", "disable", "reload", "health", "status", "rollback"}, args[1]) {
				return errors.New("expected a configured extension slot and action")
			}
			client, err := runningConsole(cmd, cfg, "/api/extensions/"+url.PathEscape(args[0])+"/"+args[1])
			if err != nil {
				return err
			}
			data, err := json.Marshal(input)
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, client.baseURL, bytes.NewReader(data))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			reply, err := client.send(req)
			if err != nil {
				return err
			}
			defer reply.Body.Close()
			if reply.StatusCode != http.StatusOK {
				return fmt.Errorf("extension control: %s", reply.Status)
			}
			_, err = io.Copy(cmd.OutOrStdout(), reply.Body)
			return err
		},
	}
	flags := cmd.Flags()
	flags.Uint16("web-port", 0, "Port of the active local console")
	flags.String("console-key-env", "", "Read the temporary admin console key from this environment variable")
	flags.String("console-key-file", "", "Read the temporary admin console key from this private file")
	flags.StringVar(&input.Review, "review", "", "Exact install or upgrade review")
	flags.Uint64Var(&input.Revision, "revision", 0, "Exact package revision")
	flags.StringVar(&input.Query, "query", "", "Filter verified search results")
	cmd.MarkFlagsMutuallyExclusive("console-key-file", "console-key-env")
	cmd.MarkFlagRequired("web-port")
	return cmd
}

func newArtifact(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func extensionScaffold() *cobra.Command {
	return &cobra.Command{
		Use: "scaffold DIRECTORY", Short: "Create a minimal v2 JSON-lines service and manifest to edit",
		Args: cobra.ExactArgs(1), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			const source = `package main

import (
	"encoding/json"
	"errors"
	"os"

	"github.com/heucuva/llmgw/extension"
)

func main() {
	if extension.Serve(os.Stdin, os.Stdout, 1<<20, handle) != nil {
		os.Exit(1)
	}
}

func handle(req extension.Request) (json.RawMessage, error) {
	switch req.Operation {
	case "health":
		return json.RawMessage("true"), nil
	case extension.Service:
		return req.Input, nil
	default:
		return nil, errors.New("unsupported operation")
	}
}
`
			if err := os.Mkdir(args[0], 0700); err != nil {
				return err
			}
			if err := newArtifact(filepath.Join(args[0], "main.go"), []byte(source)); err != nil {
				return err
			}
			m := extension.Manifest{API: extension.Version, Name: "echo", Description: "Echo JSON", Revision: 1, Capability: extension.Service, Publisher: "example", Digest: "REPLACE_WITH_EXECUTABLE_SHA256"}
			data, err := json.MarshalIndent(m, "", "  ")
			if err != nil {
				return err
			}
			return newArtifact(filepath.Join(args[0], "manifest.json"), data)
		},
	}
}

func extensionPack() *cobra.Command {
	var keyFile, module string
	cmd := &cobra.Command{
		Use: "pack MANIFEST FEED-DIRECTORY", Short: "Sign and publish a new immutable package to a local private feed",
		Args: cobra.ExactArgs(2), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			read := func(path string, limit int64) ([]byte, error) {
				full, err := filepath.Abs(path)
				if err != nil {
					return nil, err
				}
				return gateway.ReadLocalFile(full, limit)
			}
			raw, err := read(args[0], 64<<10)
			if err != nil {
				return err
			}
			var m extension.Manifest
			if jsonv2.Unmarshal(raw, &m, jsonv2.RejectUnknownMembers(true)) != nil || m.Validate() != nil {
				return errors.New("invalid extension manifest")
			}
			var data []byte
			if module != "" {
				data, err = read(module, 48<<20)
				if err != nil {
					return err
				}
			}
			key, err := read(keyFile, 1024)
			if err != nil {
				return err
			}
			defer clear(key)
			seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(key)))
			defer clear(seed)
			if err != nil || len(seed) != ed25519.SeedSize {
				return errors.New("expected a private base64 Ed25519 seed file")
			}
			private := ed25519.NewKeyFromSeed(seed)
			defer clear(private)
			pkg, err := extension.Sign(m, data, private)
			if err != nil {
				return err
			}
			raw, err = json.Marshal(pkg)
			if err != nil {
				return err
			}
			name := fmt.Sprintf("%s-%d.llmgw", m.Name, m.Revision)
			if err := newArtifact(filepath.Join(args[1], name), raw); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"file": name, "publisher_key": private.Public(), "sha256": extension.Digest(raw)})
		},
	}
	cmd.Flags().StringVar(&keyFile, "seed-file", "", "Private base64 Ed25519 signing seed file")
	cmd.Flags().StringVar(&module, "module", "", "Reviewed WASI file (never a native binary)")
	cmd.MarkFlagRequired("seed-file")
	return cmd
}
