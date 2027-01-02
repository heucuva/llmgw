package cmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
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
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
	"golang.org/x/net/dns/dnsmessage"
)

type deviceAccount struct {
	gateway.DeviceInvite
	Address string `json:"address"`
	Seed    []byte `json:"seed"`
}

type controlOptions struct {
	identity, pass, ca string
}

func (o *controlOptions) flags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&o.identity, "identity", "", "Encrypted paired-device vault")
	f.StringVar(&o.pass, "unlock-file", "", "Protected device passphrase file instead of terminal prompt")
	f.StringVar(&o.ca, "ca", "", "TLS issuer PEM file for private control service")
}

func privateInput(path string) ([]byte, error) {
	full, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() || !deviceSecretAllowed(full, info) {
		return nil, errors.New("expected private regular file")
	}
	return gateway.ReadLocalFile(full, 16384)
}

func (o controlOptions) account(cmd *cobra.Command, initial *deviceAccount) (deviceAccount, error) {
	var account deviceAccount
	if o.identity == "" {
		return account, errors.New("--identity required")
	}
	path, err := filepath.Abs(o.identity)
	if err != nil {
		return account, err
	}
	cfg := apikey.Config{Vault: path}
	var secret []byte
	if o.pass != "" {
		secret, err = privateInput(o.pass)
		defer clear(secret)
		secret = bytes.TrimRight(secret, "\r\n")
	} else {
		secret, err = promptPassphrase(cmd, initial != nil, "device identity")
	}
	defer clear(secret)
	if err != nil || len(secret) == 0 {
		return account, errors.New("device passphrase required")
	}
	if initial != nil {
		if err := cfg.InitAssistant(secret); err != nil {
			return account, err
		}
	}
	store, err := cfg.OpenAssistant(secret)
	if err != nil {
		return account, err
	}
	const limit = 16384
	if initial != nil {
		account = *initial
		account.Seed = make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(account.Seed); err != nil {
			return account, err
		}
		data, err := json.Marshal(account)
		defer clear(data)
		if err != nil {
			return account, err
		}
		return account, store.CreateState(limit, data)
	}
	err = store.State(limit, false, func(data []byte) ([]byte, error) { return nil, codec.Decode(data, &account) })
	if err != nil || len(account.Seed) != ed25519.SeedSize {
		return account, errors.New("cannot unlock paired identity")
	}
	return account, nil
}

type wireFrame struct {
	Type    string          `json:"type"`
	Event   string          `json:"event"`
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload"`
	Error   struct {
		Message string `json:"message"`
	} `json:"error"`
}

func readControl(ctx context.Context, conn *websocket.Conn) (wireFrame, error) {
	kind, data, err := conn.Read(ctx)
	var frame wireFrame
	if err != nil {
		return frame, err
	}
	if kind != websocket.MessageText || json.Unmarshal(data, &frame) != nil {
		return frame, errors.New("invalid control frame")
	}
	return frame, nil
}

func requestFrame(id, name string, value any) (gateway.ControlRequest, error) {
	params, err := json.Marshal(value)
	return gateway.ControlRequest{Type: "req", ID: id, Method: name, Params: params}, err
}

func sendFrame(ctx context.Context, conn *websocket.Conn, request gateway.ControlRequest) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, body)
}

func remoteCall(ctx context.Context, conn *websocket.Conn, r gateway.ControlRequest) (json.RawMessage, error) {
	if err := sendFrame(ctx, conn, r); err != nil {
		return nil, err
	}
	for {
		frame, err := readControl(ctx, conn)
		if err != nil {
			return nil, err
		}
		if frame.Type == "event" {
			continue
		}
		if frame.Type != "res" || frame.ID != r.ID {
			return nil, errors.New("mismatched control response")
		}
		if !frame.OK {
			return nil, fmt.Errorf("control: %s", cleanText(frame.Error.Message))
		}
		return frame.Payload, nil
	}
}

func (o controlOptions) destination(address string) (*url.URL, *http.Client, error) {
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "wss" && !(u.Scheme == "ws" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, nil, errors.New("expected wss URL or numeric loopback ws URL")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
	if o.ca != "" {
		data, err := os.ReadFile(o.ca)
		tlsConfig.RootCAs = x509.NewCertPool()
		if err != nil || !tlsConfig.RootCAs.AppendCertsFromPEM(data) {
			return nil, nil, errors.New("cannot load control CA")
		}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}, CheckRedirect: chatClient.CheckRedirect}
	return u, client, nil
}

func (o controlOptions) admin(ctx context.Context, a deviceAccount, r gateway.ControlRequest) (json.RawMessage, error) {
	if a.Role != "admin" {
		return nil, errors.New("HTTP requires an admin device")
	}
	u, client, err := o.destination(a.Address)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	u.Scheme = map[string]string{"ws": "http", "wss": "https"}[u.Scheme]
	client.Timeout = 10 * time.Second
	post := func(path string, input, output any) error {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.JoinPath(path).String(), bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("admin request: HTTP %d", res.StatusCode)
		}
		return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(output)
	}
	var challenge struct{ Nonce string }
	if err := post("challenge", struct{}{}, &challenge); err != nil {
		return nil, err
	}
	if challenge.Nonce == "" {
		return nil, errors.New("missing admin challenge")
	}

	proof := gateway.ControlConnect{Min: 1, Max: 1, DeviceInvite: a.DeviceInvite}
	key := ed25519.NewKeyFromSeed(a.Seed)
	defer clear(key)
	proof.Sign(key, challenge.Nonce, r.Binding())
	var frame wireFrame
	if err := post("rpc", map[string]any{"connect": proof, "request": r}, &frame); err != nil {
		return nil, err
	}
	if frame.ID != r.ID || frame.Type != "res" || !frame.OK {
		return nil, errors.New("signed admin request refused")
	}
	return frame.Payload, nil
}

func (o controlOptions) connect(ctx context.Context, a deviceAccount, invite string) (*websocket.Conn, json.RawMessage, error) {
	u, client, err := o.destination(a.Address)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return nil, nil, err
	}
	conn.SetReadLimit(4 << 20)
	frame, err := readControl(ctx, conn)
	var challenge struct{ Nonce string }
	if err != nil || frame.Event != "connect.challenge" || json.Unmarshal(frame.Payload, &challenge) != nil || challenge.Nonce == "" {
		conn.CloseNow()
		return nil, nil, errors.New("control challenge missing")
	}
	c := gateway.ControlConnect{DeviceInvite: a.DeviceInvite, Min: 1, Max: 1}
	c.Client.ID, c.Client.Mode, c.Client.Platform, c.Client.Version = "llmgw", "cli", runtime.GOOS, "1"
	c.Auth.Token = invite
	key := ed25519.NewKeyFromSeed(a.Seed)
	defer clear(key)
	c.Sign(key, challenge.Nonce, "")
	request, err := requestFrame(rand.Text(), "connect", c)
	if err != nil {
		conn.CloseNow()
		return nil, nil, err
	}
	hello, err := remoteCall(ctx, conn, request)
	if err != nil {
		conn.CloseNow()
		return nil, nil, err
	}
	var accepted struct {
		Type     string
		Protocol int
		Auth     gateway.DeviceInvite
	}
	if json.Unmarshal(hello, &accepted) != nil || accepted.Type != "hello-ok" || accepted.Protocol != 1 || accepted.Auth.Role != a.Role || !slices.Equal(accepted.Auth.Scopes, a.Scopes) {
		conn.CloseNow()
		return nil, nil, errors.New("control version or grant mismatch")
	}
	return conn, hello, nil
}

func controlCommand() *cobra.Command {
	var o controlOptions
	var listen, address, file, method, id, output string
	var signedHTTP bool
	cmd := &cobra.Command{Use: "control invite|devices|revoke|pair|call|watch|discover", Short: "Manage local invitations or use paired control RPC",
		Args: cobra.ExactArgs(1), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			action := args[0]
			ctx := cmd.Context()
			if output != "" && action != "invite" {
				return errors.New("--output is only for one-use invitations")
			}
			if action == "discover" {
				if address != "" {
					u, client, err := o.destination(address)
					if err != nil {
						return err
					}
					defer client.CloseIdleConnections()
					client.Timeout = 5 * time.Second
					u.Scheme = map[string]string{"ws": "http", "wss": "https"}[u.Scheme]
					res, err := client.Get(u.JoinPath(".well-known/llmgw").String())
					if err != nil {
						return err
					}
					defer res.Body.Close()
					var discovery struct {
						Protocol int    `json:"protocol"`
						TLS      bool   `json:"tls"`
						Service  string `json:"service"`
					}
					if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&discovery) != nil || discovery.Protocol != 1 {
						return errors.New("unrecognized control service")
					}
					return json.NewEncoder(cmd.OutOrStdout()).Encode(discovery)
				}
				return discoverControl(ctx, cmd.OutOrStdout())
			}
			data := json.RawMessage("{}")
			var err error
			if file != "" {
				full, err := filepath.Abs(file)
				if err != nil {
					return err
				}
				if action == "pair" {
					data, err = privateInput(full)
				} else {
					data, err = gateway.ReadLocalFile(full, 4<<20)
				}
				if err != nil || !json.Valid(data) {
					return errors.New("expected readable JSON input (pairing requires a private invitation file)")
				}
				defer clear(data)
			}
			switch action {
			case "invite", "devices", "revoke":
				chat, err := directChatClient(cmd, listen, gateway.DefaultConfig().Runtime.WithDefaults())
				if err != nil {
					return err
				}
				defer chat.client.CloseIdleConnections()
				var result json.RawMessage
				if err := chat.privateAction(ctx, "control/"+action, data, &result); err != nil {
					return err
				}
				if output != "" {
					path, err := filepath.Abs(output)
					if err != nil {
						return err
					}
					return apikey.WriteRecoveryFile(path, result)
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			case "pair", "call", "watch":
			default:
				return errors.New("unrecognized control action")
			}
			var initial *deviceAccount
			var code string
			if action == "pair" {
				var receipt struct {
					gateway.DeviceInvite
					Invite string
				}
				if address == "" || json.Unmarshal(data, &receipt) != nil || receipt.Invite == "" || receipt.Role == "operator" {
					return errors.New("supply native --address and one-use --input invitation")
				}
				code = receipt.Invite
				initial = &deviceAccount{DeviceInvite: receipt.DeviceInvite, Address: address}
			}
			account, err := o.account(cmd, initial)
			if err != nil {
				return err
			}
			defer clear(account.Seed)
			if signedHTTP {
				if action != "call" || method == "" {
					return errors.New("--http requires call --method")
				}
				if id == "" {
					id = rand.Text()
				}
				if !apikey.ValidName(id) {
					return errors.New("invalid request ID")
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "Request:", id)
				result, err := o.admin(ctx, account, gateway.ControlRequest{Type: "req", ID: id, Method: method, Params: data})
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			conn, hello, err := o.connect(ctx, account, code)
			if err != nil {
				return err
			}
			defer conn.CloseNow()
			out := json.NewEncoder(cmd.OutOrStdout())
			if action == "call" {
				if method == "" || account.Role == "node" {
					return errors.New("non-node identity and --method required")
				}
				if id == "" {
					id = rand.Text()
				}
				if !apikey.ValidName(id) {
					return errors.New("invalid request id")
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "Request:", id)
				result, err := remoteCall(ctx, conn, gateway.ControlRequest{Type: "req", ID: id, Method: method, Params: data})
				if err != nil {
					return err
				}
				return out.Encode(result)
			}
			if err := out.Encode(hello); err != nil {
				return err
			}
			if action == "pair" {
				return nil
			}
			if account.Role == "node" {
				return errors.New("use node host for node devices")
			}
			for {
				frame, err := readControl(ctx, conn)
				if err != nil {
					return err
				}
				if frame.Event == "snapshot.changed" {
					req, err := requestFrame(rand.Text(), "snapshot", struct{}{})
					if err != nil {
						return err
					}
					result, err := remoteCall(ctx, conn, req)
					if err != nil {
						return err
					}
					if err := out.Encode(result); err != nil {
						return err
					}
				}
			}
		}}
	o.flags(cmd)
	cmd.Flags().BoolVar(&signedHTTP, "http", false, "Use signed HTTP for a paired admin call")
	clientTokenFlags(cmd)
	cmd.Flags().StringVar(&listen, "listen", gateway.DefaultConfig().Listen, "Local primary listener")
	cmd.Flags().StringVar(&address, "address", "", "Control WebSocket URL for enrollment")
	cmd.Flags().StringVar(&file, "input", "", "Private invitation or RPC parameters JSON file")
	cmd.Flags().StringVar(&output, "output", "", "Create a private invitation file instead of writing to stdout")
	cmd.Flags().StringVar(&method, "method", "", "Advertised RPC method")
	cmd.Flags().StringVar(&id, "id", "", "Idempotency key for a mutation")
	return cmd
}

func (chat *conversation) privateAction(ctx context.Context, path string, input, output any) error {
	data, err := json.Marshal(input)
	defer clear(data)
	if err != nil || len(data) > int(chat.settings.RequestBytes) {
		return errors.New("invalid or oversized client request")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", chat.baseURL+"/"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := chat.send(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("request rejected: HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, int64(chat.settings.ReplyBytes)+1))
	defer clear(body)
	if err != nil || len(body) > int(chat.settings.ReplyBytes) || json.Unmarshal(body, output) != nil {
		return errors.New("invalid or oversized response")
	}
	return nil
}

const controlService = "_llmgw._tcp.local."

func controlBeacon(addr *net.TCPAddr, p *gateway.ControlPolicy) ([]byte, error) {
	service, err := dnsmessage.NewName(p.Discovery + "." + controlService)
	if err != nil {
		return nil, err
	}
	name, err := dnsmessage.NewName(p.Discovery + ".local.")
	if err != nil {
		return nil, err
	}
	header := func(n dnsmessage.Name) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: 12}
	}
	message := dnsmessage.Message{Header: dnsmessage.Header{Response: true, Authoritative: true}, Answers: []dnsmessage.Resource{
		{Header: header(dnsmessage.MustNewName(controlService)), Body: &dnsmessage.PTRResource{PTR: service}},
		{Header: header(service), Body: &dnsmessage.SRVResource{Target: name, Port: uint16(addr.Port)}},
		{Header: header(name), Body: &dnsmessage.AResource{A: [4]byte(addr.IP.To4())}},
	}}
	return message.Pack()
}

func announceControl(ctx context.Context, p *gateway.ControlPolicy) (func(), error) {
	addr, err := net.ResolveTCPAddr("tcp4", p.Listen)
	if err != nil {
		return nil, err
	}
	packet, err := controlBeacon(addr, p)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: addr.IP}, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(packet); err != nil {
		conn.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := conn.Write(packet); err != nil {
					fmt.Fprintln(os.Stderr, "control discovery stopped:", err)
					return
				}
			}
		}
	}()
	return func() { cancel(); conn.Close(); <-done }, nil
}

func discoverControl(ctx context.Context, out io.Writer) error {
	conn, err := net.ListenMulticastUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := conn.SetReadDeadline(time.Now().Add(7 * time.Second)); err != nil {
		return err
	}
	found := map[string]string{}
	var buffer [2048]byte
	for {
		n, from, err := conn.ReadFromUDP(buffer[:])
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return json.NewEncoder(out).Encode(found)
		}
		if err != nil {
			return err
		}
		var message dnsmessage.Message
		if message.Unpack(buffer[:n]) != nil || !message.Response {
			continue
		}
		for _, answer := range message.Answers {
			srv, ok := answer.Body.(*dnsmessage.SRVResource)
			if ok && strings.HasSuffix(answer.Header.Name.String(), "."+controlService) && len(found) < 128 {
				found[answer.Header.Name.String()] = fmt.Sprintf("wss://%s:%d", from.IP, srv.Port)
			}
		}
	}
}
