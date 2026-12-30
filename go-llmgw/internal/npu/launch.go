package npu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	XDNA1         = "xdna1"
	XDNA2         = "xdna2"
	Intel         = "intel"
	Snapdragon    = "snapdragon"
	DefaultTokens = 128
	DefaultPort   = 11435
)

type launcher struct {
	config     Config
	backend    string
	executable string
	args       []string
	env        []string
	path       string
	name       string
}

func newLauncher(config Config, model string, server bool) (launcher, error) {
	if err := config.Validate(); err != nil {
		return launcher{}, err
	}

	path, err := resolveModel(model)
	if err != nil {
		return launcher{}, err
	}

	tool := "cli.exe"
	if server {
		tool = "server.exe"
	}

	config = config.WithDefaults()
	contextSize := strconv.Itoa(int(config.ContextTokens))
	launch := launcher{config: config, backend: config.Backend, executable: "llama-" + tool, path: path, name: model}
	if !config.Warmup {
		launch.args = []string{"--no-warmup"}
	}

	if modelTag.FindStringSubmatch(model) == nil {
		base := filepath.Base(path)
		launch.name = strings.TrimSuffix(base, filepath.Ext(base)) + ":latest"
	}

	dir := config.BinDir
	if dir == "" {
		dir = os.Getenv("LLMGW_NPU_BIN")
		if dir != "" && !filepath.IsAbs(dir) {
			return launcher{}, errors.New("LLMGW_NPU_BIN must be an absolute path")
		}
	}

	switch config.Backend {
	case XDNA1:
		placement := os.Getenv("PHOENIX_XDNA_PLACEMENT")
		if placement == "" {
			placement = "all"
		}

		if dir == "" {
			binary, err := exec.LookPath(launch.executable)
			if err != nil {
				return launcher{}, fmt.Errorf("set LLMGW_NPU_BIN to the absolute path of build/out/bin/Release: %w", err)
			}

			dir = filepath.Dir(binary)
		}

		plugin := filepath.Join(dir, "ggml-phoenix.dll")
		if _, err := os.Stat(plugin); err != nil {
			return launcher{}, err
		}

		launch.env = []string{"GGML_BACKEND_PATH=" + plugin, "PHOENIX_XDNA_PLACEMENT=" + placement}
		launch.args = append(launch.args, "--device", "XDNA1", "-ngl", "0", "--op-offload", "--fit", "off", "-c", contextSize)
		if placement == "all" || placement == "dense" {
			launch.args = append(launch.args, "--no-repack")
		}

	case XDNA2:
		launch.executable = "artlite-" + tool
		launch.args = nil

	case Intel:
		launch.env = []string{"GGML_OPENVINO_DEVICE=NPU"}
		launch.args = append(launch.args, "-c", contextSize)

	case Snapdragon:
		launch.args = append(launch.args, "--device", "HTP0", "-ngl", "all", "-c", contextSize)
	}

	if dir != "" {
		launch.executable = filepath.Join(dir, launch.executable)
	}

	launch.args = append(launch.args, "-m", path)
	if server && config.Backend != XDNA2 {
		launch.args = append(launch.args, "-np", strconv.Itoa(config.Parallel))
	}

	return launch, nil
}

func (launch launcher) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, launch.executable, args...)
	cmd.Env = append(os.Environ(), launch.env...)
	return cmd
}

func (launch launcher) checkDevice(ctx context.Context) error {
	if launch.backend != Intel {
		return nil
	}

	devices, err := launch.command(ctx, "--list-devices").CombinedOutput()
	if err != nil {
		return fmt.Errorf("list OpenVINO devices: %w", err)
	}

	if !bytes.Contains(devices, []byte("GGML_OPENVINO_DEVICE=NPU (selected)")) {
		return errors.New("Intel NPU not selected; check the OpenVINO build and driver")
	}

	return nil
}

var receipt = regexp.MustCompile(`\[Phoenix XDNA1\] closed pid=\d+ dispatches=([1-9]\d*)`)

func (config Config) Prompt(ctx context.Context, model, prompt string, tokens int, out, diagnostics io.Writer) error {
	launch, err := newLauncher(config, model, false)
	if err != nil {
		return err
	}

	if err := launch.checkDevice(ctx); err != nil {
		return err
	}

	args := launch.args
	if launch.backend != XDNA2 {
		args = append(args, "-st", "--simple-io")
	}

	args = append(args, "-p", prompt, "-n", strconv.Itoa(tokens))
	cmd := launch.command(ctx, args...)
	cmd.Stdout, cmd.Stderr = out, diagnostics
	if launch.backend != XDNA1 {
		return cmd.Run()
	}

	var trace bytes.Buffer
	cmd.Stderr = &trace
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("XDNA1 generation failed: %w", err)
	}

	match := receipt.FindSubmatch(trace.Bytes())
	if match == nil {
		return errors.New("no XDNA1 dispatches; check the Phoenix plugin, driver and model compatibility")
	}

	fmt.Fprintf(diagnostics, "XDNA1: %s completed NPU dispatches\n", match[1])
	return nil
}
