package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
)

var webChatID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// Saved conversations require their own WebChat proof on every request.
// Neither their grants nor their turns are part of the shared doctor view.
func (session *webDoctorSession) savedChat(out http.ResponseWriter, req *http.Request, data []byte) {
	var input struct {
		Action     string `json:"action"`
		Credential string `json:"credential"`
		Session    string `json:"session"`
		Revision   string `json:"revision"`
		Turn       string `json:"turn"`
		Text       string `json:"text"`
		UseNotes   bool   `json:"useNotes"`
	}

	if codec.Decode(data, &input) != nil || !webChatID.MatchString(input.Credential) {
		http.Error(out, "Invalid WebChat request.", http.StatusBadRequest)
		return
	}

	method, path, scheme := http.MethodPost, "", "Bearer "
	var body []byte
	switch input.Action {
	case "login":
		path, scheme = "/v1/login", "Code "
	case "logout":
		path = "/v1/logout"
	case "list":
		method, path = http.MethodGet, "/v1/sessions"
	case "open", "turn":
		if !webChatID.MatchString(input.Session) {
			http.Error(out, "Invalid conversation.", http.StatusBadRequest)
			return
		}

		path = "/v1/sessions/" + input.Session
		if input.Action == "open" {
			method = http.MethodGet
		} else {
			if !webChatID.MatchString(input.Turn) || !webChatID.MatchString(input.Revision) ||
				strings.TrimSpace(input.Text) == "" || strings.HasPrefix(strings.TrimSpace(input.Text), "/") {
				http.Error(out, "Expected a message and current conversation revision.", http.StatusBadRequest)
				return
			}

			path += "/turns"
			turn := map[string]any{"id": input.Turn, "user": input.Text}
			if input.UseNotes {
				turn["allow_note_routing"] = true
				turn["recall"] = map[string]string{"mode": "keyword"}
			}
			body, _ = json.Marshal(turn)
		}
	default:
		http.Error(out, "Unsupported WebChat action.", http.StatusBadRequest)
		return
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	s := session.screen
	if session.revision == 0 || req.Header.Get("If-Match") != fmt.Sprintf(`"%d"`, session.revision) {
		http.Error(out, "Doctor session changed. Reconnect before continuing.", http.StatusPreconditionFailed)
		return
	}

	if !s.allowed || s.offline || s.cfg.Sessions == nil || s.cfg.Sessions.WebChat == nil ||
		s.cmd.Context().Err() != nil || !s.current() {
		http.Error(out, "WebChat is unavailable for this profile.", http.StatusForbidden)
		return
	}

	address := s.cfg.Sessions.WebChat.Listen
	local := s.temporary.running()
	if input.UseNotes && (input.Action != "turn" || !s.canRecallNotes()) {
		http.Error(out, "Private recall is not available for this request.", http.StatusForbidden)
		return
	}

	if local {
		address = s.temporary.host
	} else if s.temporary != nil && s.temporary.address != "" {
		http.Error(out, "The temporary gateway stopped.", http.StatusServiceUnavailable)
		return
	}

	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		http.Error(out, "WebChat requires a loopback listener.", http.StatusForbidden)
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(s.cfg.Runtime.WithDefaults().RequestTimeout))
	defer cancel()
	stop := context.AfterFunc(s.cmd.Context(), cancel)
	defer stop()
	base := "http://" + address
	call, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
	if err != nil {
		http.Error(out, "Invalid WebChat address.", http.StatusBadRequest)
		return
	}

	call.Header.Set("Authorization", scheme+input.Credential)
	call.Header.Set("Origin", base)
	if input.Action == "turn" {
		call.Header.Set("If-Match", `"`+input.Revision+`"`)
		call.Header.Set("Content-Type", "application/json")
	}

	if local {
		if s.temporary.webchat == nil {
			http.Error(out, "WebChat is not active.", http.StatusServiceUnavailable)
			return
		}

		call.RemoteAddr = req.RemoteAddr
		s.temporary.webchat.ServeHTTP(out, call)
		return
	}

	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: chatClient.CheckRedirect}
	response, err := client.Do(call)
	if err != nil {
		http.Error(out, "Cannot reach WebChat.", http.StatusBadGateway)
		return
	}

	defer response.Body.Close()
	if response.StatusCode >= 300 {
		http.Error(out, "WebChat request refused.", response.StatusCode)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", response.Header.Get("ETag"))
	out.WriteHeader(response.StatusCode)
	io.Copy(out, response.Body)
}
