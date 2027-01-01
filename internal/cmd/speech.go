package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

type speechVoice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Language string `json:"language"`
	Default  bool   `json:"default"`
}

type speechEngine interface {
	voices(context.Context) ([]speechVoice, error)
	play(context.Context, string, []byte) error
}

func speechCommand(engine speechEngine) *cobra.Command {
	const (
		textBytes = 16 << 10
		timeout   = 10 * time.Minute
	)
	var voiceID string
	var limit int64
	var duration time.Duration
	var play bool
	speech := &cobra.Command{
		Use:               "speech",
		Short:             "Read plain text with a local Windows system voice",
		PersistentPreRunE: offlineInspection,
	}
	speech.PersistentFlags().DurationVar(&duration, "timeout", timeout, "Time limit for voice discovery and playback")
	voices := &cobra.Command{
		Use:   "voices",
		Short: "List installed system voices without speaking",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if duration <= 0 {
				return errors.New("expected a positive timeout")
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), duration)
			defer cancel()
			available, err := engine.voices(ctx)
			if err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(available)
		},
	}
	read := &cobra.Command{
		Use:   "read FILE.txt [--play]",
		Short: "Check one local UTF-8 file and the selected voice; speak once only with --play",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if duration <= 0 || cmd.Flags().Changed("voice") && voiceID == "" {
				return errors.New("expected a positive timeout and a nonempty voice ID when specified")
			}

			path, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}

			data, err := gateway.ReadLocalFile(path, limit)
			if err != nil {
				return err
			}

			defer clear(data)
			if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || len(bytes.TrimSpace(data)) == 0 {
				return errors.New("expected nonempty UTF-8 text without NUL characters")
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), duration)
			defer cancel()
			available, err := engine.voices(ctx)
			if err != nil {
				return err
			}

			for _, voice := range available {
				if voiceID == "" && !voice.Default || voiceID != "" && voice.ID != voiceID {
					continue
				}

				if play {
					if err := engine.play(ctx, voice.ID, data); err != nil {
						return err
					}
				}

				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"voice": voice, "bytes": len(data), "played": play})
			}

			return errors.New("selected Windows voice unavailable; check speech voices")
		},
	}
	read.Flags().StringVar(&voiceID, "voice", "", "Exact installed voice ID (default: Windows system voice)")
	read.Flags().Int64Var(&limit, "text-bytes", textBytes, "Maximum file size in UTF-8 bytes")
	read.Flags().BoolVar(&play, "play", false, "Speak the selected text once through the system audio output")
	speech.AddCommand(voices, read)
	return speech
}
