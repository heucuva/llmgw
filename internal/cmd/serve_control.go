package cmd

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

const (
	serveControlPath = "/doctor/gateway"
	serveControlWait = 2 * time.Minute
)

type serveRequest struct {
	revision string
	done     chan bool
}

func (session *serveSession) completeControl(ready bool) {
	if session.pending != nil {
		session.pending.done <- ready
		session.pending = nil
	}
}

// The one-use code never travels to a listener. Bind both proofs to the
// operation, absolute profile path, listener address and reviewed settings.
func serveProof(secret, action, path, listen, revision string) string {
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "llmgw.serve.v1\x00%s\x00%s\x00%s\x00%s", action, path, listen, revision)
	return hex.EncodeToString(mac.Sum(nil))
}

func offerServeControl(cmd *cobra.Command, path, listen, action string) (<-chan *serveRequest, func()) {
	path, err := filepath.Abs(path)
	if err != nil {
		cmd.PrintErrln("Doctor control unavailable: cannot resolve the profile.")
		return nil, func() {}
	}

	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		cmd.PrintErrln("Doctor control unavailable:", err)
		return nil, func() {}
	}

	secret := rand.Text()
	host := local.Addr().String()
	requests := make(chan *serveRequest)
	stopped := make(chan struct{})
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 4096, WriteTimeout: serveControlWait}
	server.SetKeepAlivesEnabled(false)
	server.Handler = http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		revision := req.Header.Get("If-Match")
		proof := serveProof(secret, action, path, listen, revision)
		if req.Method != http.MethodPost || req.Host != host || req.RequestURI != serveControlPath ||
			req.Header.Get("Origin") != "" || req.Header.Get("Sec-Fetch-Site") != "" || req.ContentLength != 0 ||
			!hmac.Equal([]byte(proof), []byte(req.Header.Get("X-LLMGW-Proof"))) {
			out.WriteHeader(http.StatusForbidden)
			return
		}

		request := &serveRequest{revision: revision, done: make(chan bool, 1)}
		select {
		case requests <- request:
		case <-stopped:
			out.WriteHeader(http.StatusConflict)
			return
		case <-req.Context().Done():
			return
		}

		select {
		case ready := <-request.done:
			if !ready {
				out.WriteHeader(http.StatusConflict)
				return
			}

			out.Header().Set("X-LLMGW-Proof", serveProof(secret, "ready", path, listen, revision))
			out.WriteHeader(http.StatusNoContent)
		case <-cmd.Context().Done():
			out.WriteHeader(http.StatusServiceUnavailable)
		case <-req.Context().Done():
		}
	})
	go func() {
		if err := server.Serve(local); err != nil && !errors.Is(err, net.ErrClosed) {
			cmd.PrintErrln("Doctor control stopped:", err)
		}
	}()
	fmt.Fprintf(cmd.ErrOrStderr(), "Doctor %s code (private, one use): %d-%s\n", action, local.Addr().(*net.TCPAddr).Port, secret)
	return requests, func() {
		close(stopped)
		// Leave the accepted connection alive until the new listener is ready.
		local.Close()
	}
}

func (session *serveSession) acceptControl(cmd *cobra.Command, request *serveRequest, path string, current gateway.Config, restart bool) bool {
	next, err := gateway.Load(path)
	if err != nil || next.Listen != current.Listen || next.Fingerprint() != request.revision || session.pending != nil ||
		overrideClassifier(cmd, &next) != nil || bindEnvironment(cmd, &next) != nil {
		request.done <- false
		return false
	}

	if session.admin != nil {
		if err := session.admin.RequestStart(restart); err != nil {
			cmd.PrintErrln("Doctor control refused:", err)
			request.done <- false
			return false
		}
	} else if !reflect.DeepEqual(current.APIKeys, next.APIKeys) || !reflect.DeepEqual(current.ProviderVault, next.ProviderVault) ||
		!reflect.DeepEqual(current.AssistantVault, next.AssistantVault) || !reflect.DeepEqual(current.Sessions, next.Sessions) {
		cmd.PrintErrln("Storage or session settings changed. Relaunch serve.")
		request.done <- false
		return false
	}

	session.pending = request
	return true
}

func (application *app) waitForStart(cmd *cobra.Command, session *serveSession, cfg gateway.Config) error {
	var requests <-chan *serveRequest
	if !session.admin.SetupOnly {
		incoming, closeControl := offerServeControl(cmd, application.path, cfg.Listen, "start")
		defer closeControl()
		requests = incoming
	}

	for {
		select {
		case <-cmd.Context().Done():
			return nil
		case <-session.webDone:
			return session.webErr
		case request := <-requests:
			session.acceptControl(cmd, request, application.path, cfg, false)
		case <-session.actions:
			return nil
		}
	}
}

func useServeCode(ctx context.Context, code, action, path string, cfg gateway.Config) error {
	port, secret, _ := strings.Cut(strings.TrimSpace(code), "-")
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 || len(secret) != len(rand.Text()) {
		return errors.New("enter the current private code printed by serve, not a listener or administrator key")
	}

	path, err = filepath.Abs(path)
	if err != nil {
		return errors.New("cannot resolve the gateway profile")
	}

	host := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(number)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+host+serveControlPath, nil)
	if err != nil {
		return err
	}

	revision := cfg.WithPools().Fingerprint()
	req.Header.Set("If-Match", revision)
	req.Header.Set("X-LLMGW-Proof", serveProof(secret, action, path, cfg.Listen, revision))
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: serveControlWait, CheckRedirect: chatClient.CheckRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not confirm the gateway transition; check the serve terminal before retrying")
	}

	defer resp.Body.Close()
	proof := serveProof(secret, "ready", path, cfg.Listen, revision)
	if resp.StatusCode != http.StatusNoContent || !hmac.Equal([]byte(proof), []byte(resp.Header.Get("X-LLMGW-Proof"))) {
		return errors.New("gateway did not confirm the change; verify the code, profile and serve terminal, or restart manually")
	}

	return nil
}
