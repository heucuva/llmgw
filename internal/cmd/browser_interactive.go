package cmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"code.dny.dev/ssrf"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/checkedfile"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

//go:embed browser_interactive.js
var interactiveScript string

const (
	browserStateLimit = 8 << 20
	browserFileLimit  = 8 << 20
	browserLineLimit  = 16 << 20
)

type browserOptions struct {
	directory, workspace, profile string
	origins                       []string
	timeout, lifetime             time.Duration
	approve                       func(string) bool
	unlock                        func(bool) ([]byte, error)
}

type browserAction struct {
	Action string `json:"action"`
	Tab    string `json:"tab,omitempty"`
	Ref    string `json:"ref,omitempty"`
	URL    string `json:"url,omitempty"`
	Value  string `json:"value,omitempty"`
	File   string `json:"file,omitempty"`
}

type browserState struct {
	Version int             `json:"version"`
	Origins []string        `json:"origins"`
	Storage json.RawMessage `json:"storage,omitempty"`
	Revoked bool            `json:"revoked,omitempty"`
}

type browserReply struct {
	Review  string          `json:"review,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
	File    []byte          `json:"file,omitempty"`
	Storage json.RawMessage `json:"storage,omitempty"`
	Done    bool            `json:"done,omitempty"`
}

func interactiveBrowserCommand() *cobra.Command {
	var options browserOptions
	cmd := &cobra.Command{
		Use: "run", Short: "Control a dedicated sandboxed Chromium over JSON lines; approvals use the local terminal",
		Args: cobra.NoArgs, PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inName, outName := "/dev/tty", "/dev/tty"
			if runtime.GOOS == "windows" {
				inName, outName = "CONIN$", "CONOUT$"
			}
			input, err := os.Open(inName)
			if err != nil {
				return errors.New("interactive browser requires a separate local approval terminal")
			}
			defer input.Close()
			if !term.IsTerminal(int(input.Fd())) {
				return errors.New("interactive browser requires a separate local approval terminal")
			}
			out, err := os.OpenFile(outName, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer out.Close()
			if stream, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(stream.Fd())) {
				return errors.New("pipe browser requests to stdin; the terminal is reserved for human review")
			}

			private := &cobra.Command{}
			private.SetIn(input)
			private.SetErr(out)
			options.unlock = func(create bool) ([]byte, error) { return promptPassphrase(private, create, "browser profile") }
			options.approve = func(detail string) bool {
				code := rand.Text()[:6]
				fmt.Fprintf(out, "\nBrowser review: %+q\nType %s to approve, or Enter to deny: ", detail, code)
				answer, err := term.ReadPassword(int(input.Fd()))
				fmt.Fprintln(out)
				return err == nil && string(answer) == code
			}

			return options.run(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&options.directory, "playwright", "", "Absolute path to a trusted local Playwright package with matching Chromium installed")
	flags.StringVar(&options.workspace, "workspace", "", "Dedicated existing directory for approved file transfers")
	flags.StringArrayVar(&options.origins, "origin", nil, "Exact allowed public HTTPS or numeric loopback origin (repeatable)")
	flags.StringVar(&options.profile, "profile", "", "Reusable isolated profile name; omit for a fresh ephemeral context")
	flags.DurationVar(&options.timeout, "timeout", 15*time.Second, "Playwright operation timeout")
	flags.DurationVar(&options.lifetime, "lifetime", 30*time.Minute, "Absolute browser lifetime, including manual handoff")
	for _, name := range []string{"playwright", "workspace", "origin"} {
		cmd.MarkFlagRequired(name)
	}
	return cmd
}

func (o browserOptions) destinations(ctx context.Context) (map[string]string, error) {
	if len(o.origins) == 0 || len(o.origins) > 32 {
		return nil, errors.New("expected 1-32 exact browser origins")
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	guard := ssrf.New(ssrf.WithPorts(443))
	pins := make(map[string]string)
	for _, raw := range o.origins {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || raw != u.Scheme+"://"+u.Host || raw != strings.ToLower(raw) || strings.ContainsAny(raw, "\\%") || pins[raw] != "" {
			return nil, errors.New("use distinct canonical origins without paths, credentials, queries or fragments")
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() && (u.Scheme == "http" || u.Scheme == "https") {
			pins[raw] = ip.String()
			continue
		}

		if u.Scheme != "https" || u.Port() != "" || !strings.Contains(u.Hostname(), ".") || strings.HasSuffix(u.Hostname(), ".") {
			return nil, errors.New("browser requires public HTTPS on port 443 or explicit numeric loopback")
		}
		answers, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname()+".")
		if err != nil || len(answers) == 0 {
			return nil, errors.New("browser origin did not resolve")
		}
		for _, ip := range answers {
			if ip.Zone() != "" || guard.SafeAddr(ip.Unmap()) != nil {
				return nil, errors.New("browser origin is not public")
			}
		}
		pins[raw] = answers[0].Unmap().String()
	}
	return pins, nil
}

func (o browserOptions) openProfile() (*apikey.AssistantStore, io.Closer, browserState, error) {
	state := browserState{Version: 1, Origins: slices.Sorted(slices.Values(o.origins))}
	if o.profile == "" {
		return nil, nil, state, nil
	}
	if !apikey.ValidName(o.profile) || !filepath.IsLocal(o.profile) {
		return nil, nil, state, errors.New("invalid browser profile name")
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return nil, nil, state, err
	}
	dir := filepath.Join(base, "llmgw", "browser-profiles")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, state, err
	}
	config := apikey.Config{Vault: filepath.Join(dir, o.profile+".vault")}
	_, err = os.Lstat(config.Vault)
	create := os.IsNotExist(err)
	pass, err := o.unlock(create)
	if err != nil {
		return nil, nil, state, err
	}
	defer clear(pass)
	if create {
		if err := config.InitAssistant(pass); err != nil {
			return nil, nil, state, err
		}
	}
	store, err := config.OpenAssistant(pass)
	if err != nil {
		return nil, nil, state, err
	}
	lock, err := store.LockSessions()
	if err != nil {
		return nil, nil, state, err
	}
	if create {
		data, _ := json.Marshal(state)
		err = store.CreateState(browserStateLimit, data)
	} else {
		err = store.State(browserStateLimit, false, func(data []byte) ([]byte, error) {
			var saved browserState
			if jsonv2.Unmarshal(data, &saved, jsonv2.RejectUnknownMembers(true)) != nil || saved.Version != 1 || saved.Revoked || !slices.Equal(saved.Origins, state.Origins) {
				return nil, errors.New("browser profile revoked, invalid or bound to other origins")
			}
			state = saved
			return nil, nil
		})
	}
	if err != nil {
		lock.Close()
		return nil, nil, state, err
	}
	return store, lock, state, nil
}

func browserUpload(root *os.Root, name string) ([]byte, error) {
	info, err := checkedfile.Check(root, name)
	if err != nil || info.Size() > browserFileLimit {
		return nil, errors.New("invalid or oversized upload")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("file changed")
	}
	data, err := io.ReadAll(io.LimitReader(file, browserFileLimit+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.New("inconsistent upload")
	}
	return data, nil
}

func browserSave(root *os.Root, name string, data []byte) error {
	if !checkedfile.Valid(name) || filepath.Base(name) != name || len(data) > browserFileLimit {
		return errors.New("invalid output file")
	}
	file, err := root.OpenFile(name, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, root.Remove(name))
	}
	return nil
}

func (o browserOptions) run(ctx context.Context, input io.Reader, output io.Writer) (err error) {
	if gateway.ValidateLocalPath(o.directory) != nil || gateway.ValidateLocalPath(o.workspace) != nil || o.timeout.Milliseconds() < 1 ||
		o.timeout > time.Minute || o.lifetime <= 0 || o.lifetime > 24*time.Hour {
		return errors.New("expected absolute local paths, timeout <= 1m and lifetime <= 24h")
	}
	cache, err := browserCache()
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(o.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	pins, err := o.destinations(ctx)
	if err != nil {
		return err
	}
	store, lock, state, err := o.openProfile()
	if err != nil {
		return err
	}
	if lock != nil {
		defer lock.Close()
	}
	work, err := os.MkdirTemp("", "llmgw-dedicated-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	ctx, cancel := context.WithTimeout(ctx, o.lifetime)
	defer cancel()
	if pipe, ok := input.(io.ReadCloser); ok {
		stop := context.AfterFunc(ctx, func() { pipe.Close() })
		defer stop()
	}

	cmd := exec.CommandContext(ctx, "node", "-e", interactiveScript, "--", o.directory)
	cmd.Dir = work
	cmd.Env = []string{"PLAYWRIGHT_BROWSERS_PATH=" + cache}
	if system := os.Getenv("SystemRoot"); system != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+system)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "TMPDIR", "TEMP", "TMP", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		cmd.Env = append(cmd.Env, key+"="+work)
	}
	child, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stream, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		child.Close()
		stop := time.AfterFunc(o.timeout, cancel)
		err = errors.Join(err, cmd.Wait(), ctx.Err())
		stop.Stop()
	}()

	commands := json.NewEncoder(child)
	replies := bufio.NewScanner(stream)
	replies.Buffer(nil, browserLineLimit)
	write := json.NewEncoder(output)
	if err := commands.Encode(map[string]any{"pins": pins, "timeout": o.timeout.Milliseconds(), "storage": state.Storage, "persistent": store != nil}); err != nil {
		return err
	}
	requests := bufio.NewScanner(input)
	requests.Buffer(nil, 64<<10)
	var action browserAction
	for {
		var reply browserReply
		for {
			if !replies.Scan() {
				return errors.Join(errors.New("dedicated browser stopped; check Playwright, Chromium and sandbox support"), replies.Err())
			}
			if json.Unmarshal(replies.Bytes(), &reply) != nil {
				return errors.New("invalid browser response")
			}
			if reply.Review == "" {
				break
			}
			approved := o.approve(reply.Review)
			if err := commands.Encode(map[string]bool{"approved": approved}); err != nil {
				return err
			}
			reply = browserReply{}
		}
		if reply.File != nil {
			if (action.Action != "download" && action.Action != "screenshot") || browserSave(root, action.File, reply.File) != nil {
				reply.Error = "workspace file not saved"
				reply.Result = nil
			}
			clear(reply.File)
			reply.File = nil
		}
		if reply.Done && store != nil && (action.Action == "close" || action.Action == "revoke") {
			state.Storage = reply.Storage
			state.Revoked = action.Action == "revoke"
			if state.Revoked {
				state.Storage = nil
			} else if len(state.Storage) == 0 {
				return errors.New("missing browser state")
			}
			err := store.State(browserStateLimit, true, func([]byte) ([]byte, error) { return json.Marshal(state) })
			if err != nil {
				return err
			}
		}
		reply.Storage = nil
		if err := write.Encode(reply); err != nil {
			return err
		}
		if reply.Done {
			return nil
		}

		for {
			action = browserAction{}
			if !requests.Scan() {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := requests.Err(); err != nil {
					return err
				}
				action.Action = "close"
			} else if jsonv2.Unmarshal(requests.Bytes(), &action, jsonv2.RejectUnknownMembers(true)) != nil {
				if err := write.Encode(browserReply{Error: "invalid browser action"}); err != nil {
					return err
				}
				continue
			}
			request := map[string]any{"command": action}
			if action.Action == "upload" {
				data, err := browserUpload(root, action.File)
				if err != nil {
					if err := write.Encode(browserReply{Error: "workspace file unavailable"}); err != nil {
						return err
					}
					continue
				}
				request["upload"] = data
				request["digest"] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
			if err := commands.Encode(request); err != nil {
				return err
			}
			break
		}
	}
}
