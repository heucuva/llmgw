package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/spf13/cobra"
)

func classifierFlags(cmd *cobra.Command) {
	cmd.Flags().String("classifier-npu", "", "run the sole classifier on xdna1, xdna2, intel or snapdragon for this session")
	cmd.Flags().String("npu-bin", "", "absolute native runtime directory for --classifier-npu (default: LLMGW_NPU_BIN or PATH)")
}

func overrideClassifier(cmd *cobra.Command, config *gateway.Config) error {
	if !cmd.Flags().Changed("classifier-npu") {
		if cmd.Flags().Changed("npu-bin") {
			return errors.New("--npu-bin requires --classifier-npu")
		}

		return nil
	}

	members := config.Pool("classification").Members
	if len(members) != 1 {
		return errors.New("--classifier-npu requires exactly one classifier; use model-level npu settings for multiple classifiers")
	}

	backend, _ := cmd.Flags().GetString("classifier-npu")
	dir, _ := cmd.Flags().GetString("npu-bin")
	model := config.Model(members[0].Model)
	if model.NPU == nil {
		model.NPU = &npu.Config{}
	}

	model.NPU.Backend = backend
	if cmd.Flags().Changed("npu-bin") {
		model.NPU.BinDir = dir
	}

	model.BaseURL, model.KeyEnv = "", ""
	return config.Validate()
}

func npuCommand() *cobra.Command {
	var config npu.Config
	var settings, runtimeSettings, binDir string
	var tokenLimit string
	var port string
	cmd := &cobra.Command{
		Use:   "npu <xdna1|xdna2|intel|snapdragon> <model:tag|file.gguf> [prompt]",
		Short: "Run an NPU prompt or serve a local Chat and Ollama text adapter",
		Example: `  llmgw npu xdna1 qwen2.5:0.5b "What is 2+2?" -n 16
  llmgw npu xdna1 qwen2.5:0.5b --serve=11436`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("settings") {
				if err := codec.Decode([]byte(settings), &config); err != nil {
					return fmt.Errorf("--settings: %w", err)
				}
			}

			if cmd.Flags().Changed("bin-dir") {
				config.BinDir = binDir
			}

			var timing gateway.Runtime
			if cmd.Flags().Changed("config") {
				path, _ := cmd.Flags().GetString("config")
				profile, err := gateway.Load(path)
				if err != nil {
					return err
				}

				timing = profile.Runtime
			}

			if cmd.Flags().Changed("runtime") {
				if err := codec.Decode([]byte(runtimeSettings), &timing); err != nil {
					return fmt.Errorf("--runtime: %w", err)
				}

				if err := timing.Validate(); err != nil {
					return err
				}
			}

			config.Backend = args[0]
			if err := config.Validate(); err != nil {
				return err
			}

			timing = timing.WithDefaults()
			if !cmd.Flags().Changed("tokens") {
				tokenLimit = strconv.Itoa(int(timing.NPUTokens))
			}

			tokens, err := units.ParseCount(tokenLimit)
			if err != nil {
				return fmt.Errorf("--tokens: %w", err)
			}

			if tokens < 1 {
				return errors.New("--tokens must be positive")
			}

			if !cmd.Flags().Changed("serve") {
				if len(args) != 3 {
					return errors.New("provide a prompt or --serve")
				}

				return config.Prompt(cmd.Context(), args[1], args[2], tokens, cmd.OutOrStdout(), cmd.ErrOrStderr())
			}

			if port == "default" {
				port = strconv.Itoa(int(timing.NPUPort))
				if len(args) == 3 {
					port = args[2]
				}
			} else if len(args) == 3 {
				return errors.New("cannot combine a prompt and --serve")
			}

			number, err := strconv.ParseUint(port, 10, 16)
			if err != nil || number == 0 {
				return errors.New("--serve requires a port from 1 to 65535, not a prompt")
			}

			listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
			if err != nil {
				return err
			}

			defer listener.Close()
			return serveNPU(cmd, listener, config, args[1], tokens, timing)
		},
	}
	flags := cmd.Flags()
	flags.StringVarP(&tokenLimit, "tokens", "n", strconv.Itoa(npu.DefaultTokens), "maximum generated tokens for a prompt or default Ollama output limit (e.g. 2k or 2Ki)")
	flags.StringVar(&port, "serve", "", "serve on loopback (default port 11435; use --serve=PORT to override)")
	flags.Lookup("serve").NoOptDefVal = "default"
	flags.StringVar(&binDir, "bin-dir", "", "absolute native runtime directory (default: LLMGW_NPU_BIN or PATH)")
	flags.StringVar(&settings, "settings", "", "native model npu settings (JSON)")
	flags.StringVar(&runtimeSettings, "runtime", "", "listener header_timeout, read_timeout and idle_timeout (JSON)")
	return cmd
}

func serveNPU(cmd *cobra.Command, listener net.Listener, config npu.Config, model string, tokens int, timing gateway.Runtime) error {
	ctx := cmd.Context()
	service, err := config.Start(ctx, model, cmd.ErrOrStderr())
	if err != nil {
		return err
	}

	defer service.Close()
	handler, err := service.Handler(tokens)
	if err != nil {
		return err
	}

	address := listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}

	server := http.Server{
		Handler: http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
			if (req.Host != address && req.Host != "localhost:"+port) || req.Header.Get("Origin") != "" {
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
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	fmt.Fprintf(cmd.ErrOrStderr(), "Serving %s at http://%s (Ctrl+C to stop)\n", service.Name(), address)
	select {
	case <-ctx.Done():
		return nil

	case <-service.Done():
		if ctx.Err() != nil {
			return nil
		}

		return errors.New("NPU backend exited")

	case err := <-done:
		return err
	}
}
