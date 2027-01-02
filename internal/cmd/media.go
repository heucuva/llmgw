package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

type talkDevice struct {
	capture func(context.Context, io.Writer, time.Duration) ([]byte, error)
	play    func(context.Context, []byte) error
}

var localTalk talkDevice

func mediaCommand(talk bool) *cobra.Command {
	var in gateway.MediaRequest
	var listen, input, output, promptFile string
	var mic, play bool
	var duration time.Duration
	name, actions := "media", []string{"capabilities", "list", "upload", "get", "delete", "convert", "extract", "run"}
	if talk {
		name, actions = "talk", []string{"capabilities", "listen", "say", "reply", "queue", "delegate", "realtime"}
	}

	cmd := &cobra.Command{
		Use: name + " " + strings.Join(actions, "|"), Short: "Use the local listener's private " + name + " service", ValidArgs: actions,
		Args: cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			action := args[0]
			voiceInput := action == "listen" || action == "realtime"
			if cmd.Flags().Changed("config") || mic && (!voiceInput || input != "" || duration <= 0 || duration > time.Minute) ||
				(input != "" || mic) != (voiceInput || action == "upload") || (output != "") != (action == "get") ||
				play && !slices.Contains([]string{"say", "realtime", "reply"}, action) || in.History && action != "realtime" {
				return errors.New("check action and flags: use --listen, one explicit input for upload or recognition, and --output only for get")
			}

			if mic && localTalk.capture == nil || play && localTalk.play == nil {
				return errors.New("live microphone and speaker support requires Windows")
			}

			if talk && slices.Contains([]string{"realtime", "reply", "queue", "delegate"}, action) {
				if !apikey.ValidName(in.Session) || !apikey.ValidName(in.Revision) {
					return errors.New("select a session ID and reviewed revision")
				}
				if in.Turn == "" {
					in.Turn = rand.Text()
				}
				if !apikey.ValidName(in.Turn) {
					return errors.New("invalid turn ID")
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "Turn:", in.Turn)
			}

			settings := gateway.DefaultConfig().Runtime.WithDefaults()
			chat, err := directChatClient(cmd, listen, settings)
			if err != nil {
				return err
			}
			defer chat.client.CloseIdleConnections()
			chat.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

			read := func(path string) ([]byte, error) {
				full, err := filepath.Abs(path)
				if err != nil {
					return nil, err
				}
				return gateway.ReadLocalFile(full, int64(settings.RequestBytes))
			}
			if promptFile != "" {
				data, err := read(promptFile)
				if err != nil {
					return err
				}
				in.Prompt = string(data)
				clear(data)
			}

			if input != "" {
				in.Data, err = read(input)
				if !talk && in.Name == "" {
					in.Name = filepath.Base(input)
				}
			} else if mic {
				if !cmd.Flags().Changed("api-key-file") && !cmd.Flags().Changed("api-key-env") {
					return errors.New("use --api-key-file or --api-key-env with microphone input")
				}
				in.Data, err = localTalk.capture(cmd.Context(), cmd.ErrOrStderr(), duration)
			}
			defer clear(in.Data)
			if err != nil {
				return err
			}

			in.Activated = talk && action != "capabilities"
			return chat.runMedia(cmd.Context(), action, in, output, play)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&listen, "listen", gateway.DefaultConfig().Listen, "Numeric loopback IP:port")
	flags.StringVar(&input, "input", "", "Input file; Talk accepts 24 kHz mono PCM16 WAV")
	flags.StringVar(&promptFile, "text-file", "", "Prompt, speech text or reviewed transcript file")
	flags.StringVar(&in.Pool, "pool", "", "Named processing pool")
	flags.StringVar(&in.Persona, "persona", "", "Registered voice persona")
	flags.BoolVar(&in.AllowRemote, "allow-remote", false, "Allow this operation to send content to the named hosted pool")
	if talk {
		flags.BoolVar(&mic, "mic", false, "Hold Space in a Windows console to record one turn; M or Escape discards")
		flags.DurationVar(&duration, "max-record", 30*time.Second, "Recording cutoff (up to 1m)")
		flags.BoolVar(&play, "play", false, "Play synthesized speech on Windows; Ctrl+C stops")
		flags.StringVar(&in.Session, "session", "", "Selected owner session")
		flags.StringVar(&in.Revision, "revision", "", "Selected session revision")
		flags.StringVar(&in.Turn, "turn", "", "Unique turn ID")
		flags.BoolVar(&in.History, "allow-history", false, "Send previous selected text to Realtime for this activation")
		flags.StringVar(&in.Agent, "agent", "", "Authorized child agent")
		flags.StringVar(&in.AgentRevision, "agent-revision", "", "Reviewed child agent revision")
	} else {
		flags.StringVar(&in.ID, "id", "", "Owner file ID")
		flags.StringVar(&in.Name, "name", "", "Output filename")
		flags.StringVar(&in.Type, "type", "", "Upload or conversion MIME type")
		flags.StringVar(&output, "output", "", "New file for downloaded bytes")
	}

	clientTokenFlags(cmd)
	return cmd
}

func (chat *conversation) runMedia(ctx context.Context, action string, in gateway.MediaRequest, output string, play bool) error {
	encoder := json.NewEncoder(chat.out)
	if action == "reply" {
		if strings.TrimSpace(in.Prompt) == "" || in.Pool == "" {
			return errors.New("reply requires reviewed text and a speech pool")
		}
		var turn cliTurn
		revision, err := chat.sessionRequest(ctx, "POST", "/"+in.Session+"/turns", map[string]string{"id": in.Turn, "user": in.Prompt}, `"`+in.Revision+`"`, 200, &turn)
		if err != nil {
			return err
		}
		if err := encoder.Encode(map[string]any{"assistant": turn.Assistant, "revision": strings.Trim(revision, `"`)}); err != nil {
			return err
		}

		for text := []rune(turn.Assistant); len(text) > 0; {
			n := min(350, len(text))
			in.Prompt, text = string(text[:n]), text[n:]
			if strings.TrimSpace(in.Prompt) != "" {
				if err := chat.runMedia(ctx, "say", in, "", play); err != nil {
					return err
				}
			}
		}
		return nil
	}

	payload, err := json.Marshal(in)
	defer clear(payload)
	if err != nil || len(payload) > int(chat.settings.RequestBytes) {
		return errors.New("invalid or oversized media request")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", chat.baseURL+"/media/"+action, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := chat.send(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("media request rejected: HTTP %d", response.StatusCode)
	}

	limit := int64(chat.settings.ReplyBytes)
	if action == "realtime" {
		decoder := json.NewDecoder(io.LimitReader(response.Body, limit*2+65536))
		for {
			var event gateway.TalkEvent
			if decoder.Decode(&event) != nil || event.Event == "interrupted" {
				return errors.New("realtime interrupted; refresh before starting another turn")
			}
			if event.Event == "audio" && play {
				if err := localTalk.play(ctx, gateway.MediaWAV(event.Audio)); err != nil {
					return err
				}
				continue
			}
			if err := encoder.Encode(event); err != nil {
				return err
			}
			if event.Event == "done" {
				return nil
			}
		}
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	defer clear(data)
	if err != nil || int64(len(data)) > limit || !json.Valid(data) {
		return errors.New("invalid or oversized media reply")
	}
	if output == "" && !play {
		return encoder.Encode(json.RawMessage(data))
	}
	var result struct {
		Data   []byte
		File   gateway.MediaInfo
		Charge gateway.MediaCharge
	}
	if json.Unmarshal(data, &result) != nil || len(result.Data) == 0 {
		return errors.New("missing media bytes")
	}
	defer clear(result.Data)
	if play {
		if err := localTalk.play(ctx, result.Data); err != nil {
			return err
		}
		return encoder.Encode(result.Charge)
	}

	file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(result.Data)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(output))
	}
	return encoder.Encode(result.File)
}
