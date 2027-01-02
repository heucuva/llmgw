package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/apikey"
)

type TalkEvent struct {
	Event    string       `json:"event"`
	Text     string       `json:"text,omitempty"`
	Audio    []byte       `json:"audio,omitempty"`
	Revision string       `json:"revision,omitempty"`
	Charge   *MediaCharge `json:"charge,omitempty"`
}

func (h *Handler) realtime(ctx context.Context, out http.ResponseWriter, entry apikey.Entry, in MediaRequest, client mediaProvider, duration float64) (*MediaCharge, error) {
	for _, scope := range []string{scopeSessionRead, scopeSessionWrite, scopeChat} {
		if !h.router.permissions.allows(entry.Username, scope) {
			return nil, errMediaDenied
		}
	}
	if !apikey.ValidName(in.Turn) || !apikey.ValidName(in.Session) || in.Prompt != "" {
		return nil, errMediaType
	}
	var chat conversation
	var flight *sessionFlight
	err := h.withSessionContext(ctx, entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		session := index.Sessions[in.Session]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}
		chat = session.Conversation
		if chat.Parent != "" || chat.Agent != "" || chat.Archived || session.waiting() || chat.Revision != in.Revision {
			return false, errSessionChanged
		}
		if session.Receipt != nil && session.Receipt.ID == in.Turn {
			return false, errTurnConflict
		}
		for _, past := range chat.Turns {
			if past.ID == in.Turn {
				return false, errTurnConflict
			}
		}
		var err error
		flight, err = h.claimSessionTurn(ctx, entry, chat, in.Turn, "", false, false)
		return false, err
	})
	if flight != nil {
		defer h.releaseSessionTurn(in.Session, flight)
	}
	if err != nil {
		return nil, err
	}
	var history []sessionTurn
	if in.History {
		history = chat.Turns[chat.contextStart:]
	}
	out.Header().Set("Content-Type", "application/x-ndjson")
	encoder := json.NewEncoder(out)
	send := func(event TalkEvent) error {
		if err := encoder.Encode(event); err != nil {
			return err
		}
		return http.NewResponseController(out).Flush()
	}
	turn := sessionTurn{ID: in.Turn}
	pcm, _, err := waveSamples(in.Data, true)
	if err != nil {
		return nil, err
	}
	seconds, err := client.stream(flight.ctx, pcm, history, in.Persona, &turn, send, time.Duration(h.config.Sessions.Media.MaxDuration))
	if err == nil {
		err = h.commitSessionTurn(flight, entry, &chat, &turn, "")
	}
	if err != nil {
		if ctx.Err() == nil {
			if writeErr := send(TalkEvent{Event: "interrupted"}); writeErr != nil {
				h.workLog("Talk client disconnected before final status")
			}
		}
		return nil, nil
	}
	charge := client.pool.charge(in.Pool, "", duration+seconds)
	if err := send(TalkEvent{Event: "done", Revision: chat.Revision, Charge: charge}); err != nil {
		h.workLog("Talk committed; client did not receive completion")
	}
	return charge, nil
}

func (m mediaProvider) stream(ctx context.Context, pcm []byte, history []sessionTurn, persona string, turn *sessionTurn, send func(TalkEvent) error, maxDuration time.Duration) (float64, error) {
	u, _ := url.Parse(m.endpoint)
	u.RawQuery = url.Values{"model": {m.pool.Model}}.Encode()
	headers := make(http.Header)
	if m.key != "" {
		headers.Set("Authorization", "Bearer "+m.key)
	}
	transport := mediaTransport()
	if !net.ParseIP(u.Hostname()).IsLoopback() {
		answers, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname()+".")
		if err != nil || len(answers) == 0 {
			return 0, errMediaProvider
		}
		for _, ip := range answers {
			if ip.Zone() != "" || researchGuard.SafeAddr(ip.Unmap()) != nil {
				return 0, errMediaDenied
			}
		}
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Control: researchGuard.Safe}).DialContext(ctx, network, net.JoinHostPort(answers[0].String(), "443"))
		}
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: client, HTTPHeader: headers})
	if err != nil {
		return 0, errMediaProvider
	}
	defer conn.CloseNow()
	// A canceled Read closes the socket immediately. Give the provider a
	// bounded opportunity to cancel generation before closing instead.
	readCtx, stopReading := context.WithCancel(context.WithoutCancel(ctx))
	defer stopReading()
	interrupted := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		defer stopReading()
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := conn.Write(stop, websocket.MessageText, []byte(`{"type":"response.cancel"}`)); err != nil {
			conn.CloseNow()
		}
	})
	defer func() {
		if !stopCancel() {
			<-interrupted
		}
	}()

	conn.SetReadLimit(m.limit*2 + 65536)
	write := func(event any) error {
		data := planJSON(event)
		defer clear(data)
		return conn.Write(ctx, websocket.MessageText, data)
	}
	voice := m.pool.Voices[persona]
	format := map[string]any{"type": "audio/pcm", "rate": 24000}
	session := map[string]any{"type": "realtime", "instructions": voice.Instructions, "output_modalities": []string{"audio"},
		"audio": map[string]any{"input": map[string]any{"format": format, "turn_detection": nil, "transcription": map[string]string{"model": "gpt-4o-mini-transcribe"}},
			"output": map[string]any{"format": format, "voice": voice.Voice}}}
	if err := write(map[string]any{"type": "session.update", "session": session}); err != nil {
		return 0, err
	}
	ready, complete := false, false
	var size, textBytes int64
	for {
		kind, data, err := conn.Read(readCtx)
		if err != nil || ctx.Err() != nil || kind != websocket.MessageText {
			return 0, errMediaProvider
		}
		var ev struct {
			Type, Delta, Transcript string
			Response                struct{ Status string }
		}
		if json.Unmarshal(data, &ev) != nil || ev.Type == "error" || ev.Type == "conversation.item.input_audio_transcription.failed" {
			return 0, errMediaProvider
		}
		clear(data)
		if ev.Type != "response.output_audio.delta" {
			textBytes += int64(len(ev.Delta) + len(ev.Transcript))
			if textBytes > m.limit {
				return 0, errMediaLimit
			}
		}

		if !ready {
			if ev.Type != "session.updated" {
				continue
			}
			ready = true
			for _, past := range history {
				for _, part := range []struct{ role, kind, text string }{{"user", "input_text", past.User}, {"assistant", "text", past.Assistant}} {
					item := map[string]any{"type": "message", "role": part.role, "content": []any{map[string]string{"type": part.kind, "text": part.text}}}
					if err := write(map[string]any{"type": "conversation.item.create", "item": item}); err != nil {
						return 0, err
					}
				}
			}
			for len(pcm) > 0 {
				n := min(len(pcm), 24000)
				if err := write(map[string]any{"type": "input_audio_buffer.append", "audio": pcm[:n]}); err != nil {
					return 0, err
				}
				pcm = pcm[n:]
			}
			if write(map[string]string{"type": "input_audio_buffer.commit"}) != nil || write(map[string]string{"type": "response.create"}) != nil {
				return 0, errMediaProvider
			}
			continue
		}
		var event TalkEvent
		switch ev.Type {
		case "conversation.item.input_audio_transcription.completed":
			if turn.User != "" || strings.TrimSpace(ev.Transcript) == "" {
				return 0, errMediaProvider
			}
			turn.User = ev.Transcript
			event = TalkEvent{Event: "user", Text: ev.Transcript}
		case "response.output_audio_transcript.done":
			if turn.Assistant != "" || complete {
				return 0, errMediaProvider
			}
			turn.Assistant = ev.Transcript
			event = TalkEvent{Event: "assistant", Text: ev.Transcript}
		case "response.output_audio_transcript.delta":
			event = TalkEvent{Event: "delta", Text: ev.Delta}
		case "response.output_audio.delta":
			chunk, err := base64.StdEncoding.DecodeString(ev.Delta)
			size += int64(len(chunk))
			if err != nil || complete || len(chunk) == 0 || len(chunk)%2 != 0 || size > m.limit || float64(size) > maxDuration.Seconds()*48000 {
				return 0, errMediaLimit
			}
			event = TalkEvent{Event: "audio", Audio: chunk}
		case "response.done":
			if ev.Response.Status != "completed" || size == 0 || strings.TrimSpace(turn.Assistant) == "" {
				return 0, errMediaProvider
			}
			complete = true
		default:
			continue
		}
		if event.Event != "" {
			if err := send(event); err != nil {
				return 0, err
			}
		}
		if complete && strings.TrimSpace(turn.User) != "" {
			return float64(size) / 48000, nil
		}
	}
}
