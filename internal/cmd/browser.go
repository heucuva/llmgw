package cmd

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

//go:embed browser_preview.js
var previewScript string

type browserPreview struct {
	directory string
	htmlBytes int64
	textBytes int
	width     int
	height    int
	timeout   time.Duration
}

type browserSnapshot struct {
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

func browserCommand() *cobra.Command {
	const (
		htmlBytes = 1 << 20
		textBytes = 32 << 10
		width     = 1280
		height    = 720
		timeout   = 15 * time.Second
	)
	var options browserPreview
	preview := &cobra.Command{
		Use:               "preview PAGE.html --playwright DIRECTORY",
		Short:             "Render static local HTML in a fresh offline Chromium profile and print visible text as JSON",
		Args:              cobra.ExactArgs(1),
		PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			snapshot, err := options.render(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(snapshot)
		},
	}
	flags := preview.Flags()
	flags.StringVar(&options.directory, "playwright", "", "Absolute path to the trusted local node_modules/playwright package, with matching Chromium already installed")
	flags.Int64Var(&options.htmlBytes, "html-bytes", htmlBytes, "Maximum UTF-8 HTML file size in bytes")
	flags.IntVar(&options.textBytes, "text-bytes", textBytes, "Maximum rendered text size in bytes")
	flags.IntVar(&options.width, "width", width, "Viewport width in CSS pixels")
	flags.IntVar(&options.height, "height", height, "Viewport height in CSS pixels")
	flags.DurationVar(&options.timeout, "timeout", timeout, "Time limit for browser startup, rendering and shutdown")
	preview.MarkFlagRequired("playwright")
	browser := &cobra.Command{Use: "browser", Short: "Preview HTML offline or run a dedicated local browser"}
	browser.AddCommand(preview, interactiveBrowserCommand())
	return browser
}

func (options browserPreview) render(ctx context.Context, filename string) (*browserSnapshot, error) {
	const maxDimension = 16384
	if min(options.width, options.height) <= 0 || max(options.width, options.height) > maxDimension {
		return nil, errors.New("expected viewport dimensions between 1 and 16384 pixels")
	}

	if options.textBytes <= 0 || options.textBytes >= math.MaxInt32 || options.timeout.Milliseconds() <= 0 || options.timeout.Milliseconds() > math.MaxInt32 {
		return nil, errors.New("expected a positive text limit and timeout in milliseconds within browser limits")
	}

	if err := gateway.ValidateLocalPath(options.directory); err != nil {
		return nil, errors.New("--playwright requires an absolute local package directory")
	}

	path, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}

	data, err := gateway.ReadLocalFile(path, options.htmlBytes)
	if err != nil {
		return nil, err
	}

	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("expected UTF-8 HTML without NUL characters")
	}

	ctx, cancel := context.WithTimeout(ctx, options.timeout)
	defer cancel()
	text, err := options.run(ctx, data)
	if err != nil {
		return nil, err
	}

	truncated := len(text) > options.textBytes
	if truncated {
		end := options.textBytes
		for end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}

		text = text[:end]
	}

	return &browserSnapshot{Width: options.width, Height: options.height, Text: string(text), Truncated: truncated}, nil
}

func browserCache() (string, error) {
	cache := os.Getenv("PLAYWRIGHT_BROWSERS_PATH")
	if cache == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}

		cache = filepath.Join(dir, "ms-playwright")
	}

	if cache != "0" && gateway.ValidateLocalPath(cache) != nil {
		return "", errors.New("expected an absolute local PLAYWRIGHT_BROWSERS_PATH or 0")
	}

	return cache, nil
}

func (options browserPreview) run(ctx context.Context, data []byte) (text []byte, err error) {
	cache, err := browserCache()
	if err != nil {
		return nil, err
	}

	work, err := os.MkdirTemp("", "llmgw-browser-*")
	if err != nil {
		return nil, err
	}

	defer func() {
		if cleanup := os.RemoveAll(work); cleanup != nil {
			text = nil
			err = errors.Join(err, cleanup)
		}
	}()

	command := exec.CommandContext(ctx, "node", "-e", previewScript, "--", options.directory,
		strconv.Itoa(options.width), strconv.Itoa(options.height), strconv.Itoa(options.textBytes), strconv.FormatInt(options.timeout.Milliseconds(), 10))
	command.Dir = work
	command.Env = []string{"PLAYWRIGHT_BROWSERS_PATH=" + cache}
	for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TMPDIR", "TEMP", "TMP", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		command.Env = append(command.Env, name+"="+work)
	}

	command.Stdin = bytes.NewReader(data)
	output, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}

	if err := command.Start(); err != nil {
		return nil, err
	}

	text, readErr := io.ReadAll(io.LimitReader(output, int64(options.textBytes)+2))
	if readErr != nil || len(text) > options.textBytes+1 {
		_ = command.Process.Kill()
	}

	err = command.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil || readErr != nil || len(text) > options.textBytes+1 {
		return nil, errors.New("offline preview failed; check the Playwright package, installed Chromium and sandbox support")
	}

	return text, nil
}
