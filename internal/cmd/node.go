package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/checkedfile"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type nodeService struct {
	Command string `json:"command"`
	URL     string `json:"url"`
	Model   string `json:"model"`
}

type nodeHost struct {
	Exchange string                 `json:"exchange,omitempty"`
	Services map[string]nodeService `json:"services,omitempty"`
	Desktop  bool                   `json:"desktop,omitempty"`
	root     *os.Root
	out      io.Writer
}

var nodeNotify func(context.Context, string) error

func nodeCommand() *cobra.Command {
	var opts controlOptions
	var policy string
	var grants []string
	cmd := &cobra.Command{Use: "node host", Short: "Connect a paired node under device-local terminal control", Args: cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs), ValidArgs: []string{"host"}, PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, _ []string) error {
			account, err := opts.account(cmd, nil)
			if err != nil {
				return err
			}
			defer clear(account.Seed)
			if account.Role != "node" {
				return errors.New("a node identity is required")
			}
			host := nodeHost{out: cmd.ErrOrStderr()}
			if policy != "" {
				path, err := filepath.Abs(policy)
				if err != nil {
					return err
				}
				data, err := gateway.ReadLocalFile(path, 65536)
				if err != nil || codec.Decode(data, &host) != nil {
					return errors.New("invalid node policy")
				}
			}
			if err := host.prepare(account.Commands); err != nil {
				return err
			}
			if host.root != nil {
				defer host.root.Close()
			}
			for _, name := range grants {
				if !slices.Contains(account.Commands, name) {
					return errors.New("session grant not enrolled")
				}
			}
			path := "/dev/tty"
			if runtime.GOOS == "windows" {
				path = "CONIN$"
			}
			terminal, err := os.Open(path)
			if err != nil {
				return err
			}
			defer terminal.Close()
			if !term.IsTerminal(int(terminal.Fd())) {
				return errors.New("node approval requires a local terminal")
			}
			conn, _, err := opts.connect(cmd.Context(), account, "")
			if err != nil {
				return err
			}
			defer conn.CloseNow()
			id := fmt.Sprintf("%x", sha256.Sum256(ed25519.NewKeyFromSeed(account.Seed).Public().(ed25519.PublicKey)))
			return host.run(cmd.Context(), conn, id, account.Commands, grants, terminal)
		}}
	opts.flags(cmd)
	cmd.Flags().StringVar(&policy, "policy", "", "Device-local JSON exchange and model service configuration")
	cmd.Flags().StringSliceVar(&grants, "grant", nil, "Locally approve named commands for this run only")
	return cmd
}

func (n *nodeHost) prepare(commands []string) error {
	if n.Desktop && nodeNotify == nil {
		return errors.New("desktop notifications require Windows")
	}
	for name, svc := range n.Services {
		u, err := url.Parse(svc.URL)
		if err != nil || name == "" || svc.Model == "" || svc.Command != "chat" && svc.Command != "embed" || !net.ParseIP(u.Hostname()).IsLoopback() ||
			u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() == "" {
			return errors.New("expected named numeric loopback model endpoints")
		}
	}
	for _, command := range commands {
		switch command {
		case "notify":
		case "chat", "embed":
			found := false
			for _, svc := range n.Services {
				found = found || svc.Command == command
			}
			if !found {
				return fmt.Errorf("missing %s service", command)
			}
		case "file.get", "file.put":
			if n.Exchange == "" {
				return errors.New("missing dedicated exchange directory")
			}
		default:
			return errors.New("unsupported node command")
		}
	}
	if n.Exchange != "" {
		resolved := filepath.Clean(n.Exchange)
		if !filepath.IsAbs(resolved) || filepath.Dir(resolved) == resolved || strings.HasPrefix(resolved, `\\`) {
			return errors.New("exchange must be a dedicated absolute unlinked directory")
		}
		for part := resolved; part != filepath.Dir(part); part = filepath.Dir(part) {
			info, err := os.Lstat(part)
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("exchange path must contain only unlinked directories")
			}
		}
		var err error
		n.root, err = os.OpenRoot(resolved)
		return err
	}
	return nil
}

func (n *nodeHost) execute(ctx context.Context, input gateway.NodeCall) (gateway.NodeResult, error) {
	result := gateway.NodeResult{ID: input.ID}
	if !input.Valid() || ctx.Err() != nil {
		return result, errors.New("invalid or canceled command")
	}
	switch input.Command {
	case "notify":
		if n.Desktop {
			return result, nodeNotify(ctx, input.Text)
		}
		_, err := fmt.Fprintf(n.out, "Notification: %s\n", input.Text)
		return result, err
	case "file.get", "file.put":
		if n.root == nil || !checkedfile.Valid(input.Name) {
			return result, errors.New("exchange unavailable")
		}
		if input.Command == "file.get" {
			info, err := checkedfile.Check(n.root, input.Name)
			if err != nil || info.Size() > gateway.NodeFileLimit {
				return result, errors.New("invalid exchange file")
			}
			file, err := n.root.Open(input.Name)
			if err != nil {
				return result, err
			}
			defer file.Close()
			actual, err := file.Stat()
			if err != nil || !os.SameFile(info, actual) || !singleDeviceFile(file) {
				return result, errors.New("file changed")
			}
			result.Data, err = io.ReadAll(io.LimitReader(file, gateway.NodeFileLimit+1))
			if err != nil || len(result.Data) > gateway.NodeFileLimit {
				return result, errors.New("file exceeds transfer limit")
			}
			return result, ctx.Err()
		}
		file, err := n.root.OpenFile(input.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return result, err
		}
		created, err := file.Stat()
		if err == nil && ctx.Err() == nil {
			_, err = file.Write(input.Data)
		}
		if err = errors.Join(err, file.Close(), ctx.Err()); err != nil {
			if info, check := n.root.Lstat(input.Name); check == nil && created != nil && os.SameFile(created, info) {
				return result, errors.Join(err, n.root.Remove(input.Name))
			}
			return result, err
		}
	case "chat", "embed":
		svc := n.Services[input.Service]
		if svc.Command != input.Command {
			return result, errors.New("service not registered")
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(input.Request, &body); err != nil {
			return result, err
		}
		model, err := json.Marshal(svc.Model)
		if err != nil {
			return result, err
		}
		body["model"] = model
		data, err := json.Marshal(body)
		if err != nil {
			return result, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", svc.URL, bytes.NewReader(data))
		if err != nil {
			return result, err
		}
		req.Header.Set("Content-Type", "application/json")
		transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 65536}
		res, err := transport.RoundTrip(req)
		if err != nil {
			return result, err
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(res.Body, gateway.NodeFileLimit+1))
		if err != nil || res.StatusCode != 200 || len(raw) > gateway.NodeFileLimit || !json.Valid(raw) {
			return result, errors.New("local model rejected request")
		}
		result.Response = raw
	}
	return result, nil
}

func (n *nodeHost) run(parent context.Context, conn *websocket.Conn, id string, commands, grants []string, terminal io.Reader) error {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	fmt.Fprintln(n.out, "Node online:", id, "commands:", commands, "session grants:", grants)
	fmt.Fprintln(n.out, "allow ID | deny ID | off COMMAND (withdraw) | stop")
	lines := make(chan string)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(terminal)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			fmt.Fprintln(n.out, "terminal:", err)
		}
	}()
	events := make(chan wireFrame)
	workers.Go(func() {
		defer close(events)
		for {
			frame, err := readControl(ctx, conn)
			if err != nil {
				return
			}
			select {
			case events <- frame:
			case <-ctx.Done():
				return
			}
		}
	})
	waiting := map[string]gateway.NodeCall{}
	running := map[string]context.CancelFunc{}
	replies := make(chan gateway.NodeResult, 4)
	run := func(call gateway.NodeCall) {
		delete(waiting, call.ID)
		op, stop := context.WithTimeout(ctx, 2*time.Minute)
		running[call.ID] = stop
		workers.Go(func() {
			result, err := n.execute(op, call)
			if err != nil {
				fmt.Fprintln(n.out, "Command failed:", call.ID, err)
				result = gateway.NodeResult{ID: call.ID}
			}
			result.OK = err == nil && op.Err() == nil
			select {
			case replies <- result:
			case <-ctx.Done():
			}
		})
	}
	send := func(id, method string, value any) error {
		frame, err := requestFrame(id, method, value)
		if err != nil {
			return err
		}
		return sendFrame(ctx, conn, frame)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok || line == "stop" {
				return nil
			}
			action, key, _ := strings.Cut(line, " ")
			if action == "off" && slices.Contains(commands, key) {
				commands = slices.DeleteFunc(commands, func(c string) bool { return c == key })
				for _, stop := range running {
					stop()
				}
				clear(running)
				clear(waiting)
				if err := send(rand.Text(), "node.permissions", map[string]any{"commands": commands}); err != nil {
					return err
				}
				fmt.Fprintln(n.out, "Withdrawn:", key, "all pending work stopped")
				continue
			}
			input, found := waiting[key]
			if !found || action != "allow" && action != "deny" {
				fmt.Fprintln(n.out, "Unknown decision or expired request")
				continue
			}
			delete(waiting, key)
			if action == "allow" {
				run(input)
			} else if err := send(key, "node.result", gateway.NodeResult{ID: key}); err != nil {
				return err
			}
		case frame, ok := <-events:
			if !ok {
				return errors.New("node disconnected; grants ended")
			}
			if frame.Event == "tick" {
				continue
			}
			var input gateway.NodeCall
			if codec.Decode(frame.Payload, &input) != nil || !apikey.ValidName(input.ID) {
				return errors.New("invalid node event")
			}
			if frame.Event == "node.cancel" {
				delete(waiting, input.ID)
				if stop := running[input.ID]; stop != nil {
					stop()
					delete(running, input.ID)
				}
				continue
			}
			if frame.Event != "node.invoke" || input.Device != id || !slices.Contains(commands, input.Command) || !input.Valid() || len(waiting)+len(running) >= 4 || waiting[input.ID].ID != "" || running[input.ID] != nil {
				return errors.New("unapproved node event")
			}
			if slices.Contains(grants, input.Command) {
				run(input)
				continue
			}
			waiting[input.ID] = input
			fmt.Fprintf(n.out, "Review %s: %s file=%q bytes=%d service=%q request=%d bytes notification=%q\n", input.ID, input.Command, input.Name, len(input.Data), input.Service, len(input.Request), input.Text)
		case result := <-replies:
			if stop := running[result.ID]; stop != nil {
				stop()
				delete(running, result.ID)
				if err := send(result.ID, "node.result", result); err != nil {
					return err
				}
			}
		}
	}
}
