package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/tmaxmax/go-sse"
)

type liveDelta struct {
	cursor string
	text   string
}

type liveTurn struct {
	mu          sync.Mutex
	key         string
	limit, size int
	previous    string
	events      []liveDelta
	changed     chan struct{}
	finished    bool
	commit      string
}

func newLiveTurn(key string, limit int) *liveTurn {
	return &liveTurn{key: key, limit: limit, changed: make(chan struct{})}
}

func (live *liveTurn) publish(text string) {
	if text == "" {
		return
	}

	live.mu.Lock()
	defer live.mu.Unlock()
	event := liveDelta{rand.Text(), text}
	live.events = append(live.events, event)
	live.size += len(text)
	const maxEvents = 1024
	for live.size > live.limit || len(live.events) > maxEvents {
		live.size -= len(live.events[0].text)
		live.previous = live.events[0].cursor
		live.events[0] = liveDelta{}
		live.events = live.events[1:]
	}

	close(live.changed)
	live.changed = make(chan struct{})
}

func (live *liveTurn) end(commit string) {
	live.mu.Lock()
	defer live.mu.Unlock()
	live.finished, live.commit = true, commit
	if commit == "" {
		live.events = nil
	}

	close(live.changed)
}

type sessionStream struct {
	usage                  *json.RawMessage
	live                   *liveTurn
	text                   strings.Builder
	start, offset          int
	stopped, done, invalid bool
}

// The router writes arbitrary transport fragments. Only parse complete SSE
// frames; never forward upstream headers, reasoning, calls or error payloads.
func (stream *sessionStream) consume(body []byte) {
	for !stream.invalid {
		end := bytes.IndexByte(body[stream.offset:], '\n')
		if end < 0 {
			return
		}

		end += stream.offset + 1
		blank := end-stream.offset == 1 || end-stream.offset == 2 && body[stream.offset] == '\r'
		stream.offset = end
		if !blank {
			continue
		}

		frame := body[stream.start:end]
		stream.start = end
		for event, err := range sse.Read(bytes.NewReader(frame), &sse.ReadConfig{MaxEventSize: len(frame)}) {
			if err != nil || !stream.accept(event.Data) {
				stream.invalid = true
				return
			}
		}
	}
}

func (stream *sessionStream) accept(data string) bool {
	if stream.done {
		return false
	}

	if data == "[DONE]" {
		stream.done = true
		return stream.stopped
	}

	var chunk struct {
		Error   *json.RawMessage `json:"error"`
		Usage   *json.RawMessage `json:"usage"`
		Choices []struct {
			Index  int    `json:"index"`
			Finish string `json:"finish_reason"`
			Delta  struct {
				Role     string            `json:"role"`
				Content  string            `json:"content"`
				Tools    []json.RawMessage `json:"tool_calls"`
				Refusal  string            `json:"refusal"`
				Function *json.RawMessage  `json:"function_call"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if jsonv2.Unmarshal([]byte(data), &chunk) != nil || chunk.Error != nil {
		return false
	}

	if chunk.Usage != nil {
		stream.usage = chunk.Usage
	}
	if len(chunk.Choices) == 0 {
		return chunk.Usage != nil
	}

	c := chunk.Choices[0]
	d := c.Delta
	if stream.stopped || len(chunk.Choices) != 1 || c.Index != 0 || c.Finish != "" && c.Finish != "stop" ||
		d.Role != "" && d.Role != "assistant" || d.Function != nil || d.Refusal != "" || len(d.Tools) != 0 {
		return false
	}

	stream.text.WriteString(d.Content)
	stream.live.publish(d.Content)
	stream.stopped = c.Finish == "stop"
	return true
}

func (stream *sessionStream) finish(body []byte) ([]byte, int) {
	if stream.invalid || !stream.done || !stream.stopped || len(bytes.TrimSpace(body[stream.start:])) != 0 {
		return nil, http.StatusBadGateway
	}

	return planJSON(map[string]any{"usage": stream.usage, "choices": []any{map[string]any{
		"finish_reason": "stop", "message": textTurn("assistant", stream.text.String()),
	}}}), http.StatusOK
}

func (handler *Handler) sessionLive(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	cursor := req.Header.Get("Last-Event-ID")
	if req.Method != http.MethodGet || req.ContentLength != 0 || len(req.Header.Values("Last-Event-ID")) > 1 ||
		cursor != "" && !apikey.ValidName(cursor) {
		writeError(out, http.StatusBadRequest, "expected GET with at most one live cursor")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	settings := handler.Runtime()
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(settings.RequestTimeout))
	defer cancel()
	done := make(chan struct{})
	handler.mu.Lock()
	if handler.closing || handler.drained != nil || len(handler.controls) >= handler.config.Sessions.MaxControlConnections {
		handler.mu.Unlock()
		writeError(out, http.StatusServiceUnavailable, "live control unavailable")
		return
	}

	handler.controls[done] = cancel
	handler.mu.Unlock()
	defer func() {
		handler.mu.Lock()
		delete(handler.controls, done)
		close(done)
		handler.mu.Unlock()
	}()

	controller := http.NewResponseController(out)
	deadline, _ := ctx.Deadline()
	_ = controller.SetWriteDeadline(deadline)
	defer controller.SetWriteDeadline(time.Time{})
	ticker := time.NewTicker(time.Duration(settings.ProgressInterval))
	defer ticker.Stop()
	id, turn := req.PathValue("id"), req.PathValue("turn")
	var live *liveTurn
	var revision string
	first := true
	for ctx.Err() == nil {
		err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
			s := index.Sessions[id]
			if s == nil || s.Owner != owner || s.Username != entry.Username {
				return false, errSessionMissing
			}

			if first {
				handler.mu.Lock()
				defer handler.mu.Unlock()
				f := handler.turns[id]
				if f == nil || f.id != turn || f.live == nil || f.live.key != entry.ID || f.ctx.Err() != nil || !s.runningTask(f) {
					return false, errSessionMissing
				}

				live, revision = f.live, s.Conversation.Revision
			} else if revision != s.Conversation.Revision && !slices.ContainsFunc(s.Conversation.Turns, func(t sessionTurn) bool { return t.ID == turn }) {
				return false, errSessionMissing
			}

			return false, nil
		})
		if err != nil {
			if first {
				sessionError(out, err)
			}

			return
		}

		live.mu.Lock()
		start := 0
		if cursor != "" && cursor != live.previous {
			start = slices.IndexFunc(live.events, func(e liveDelta) bool { return e.cursor == cursor }) + 1
			if start == 0 && (!live.finished || live.commit != "") {
				live.mu.Unlock()
				if first {
					writeError(out, http.StatusGone, "live cursor unavailable; read the committed turn")
				}

				return
			}
		}

		events, wake := slices.Clone(live.events[start:]), live.changed
		finished, commit, gap := live.finished, live.commit, cursor == "" && live.previous != ""
		live.mu.Unlock()
		if first {
			out.Header().Set("Content-Type", "text/event-stream")
			first = false
		}

		if gap {
			if _, err := fmt.Fprint(out, "event: gap\ndata: {}\n\n"); err != nil {
				return
			}
		}

		for _, e := range events {
			if _, err := fmt.Fprintf(out, "id: %s\nevent: delta\ndata: %s\n\n", e.cursor, planJSON(map[string]string{"text": e.text})); err != nil {
				return
			}

			cursor = e.cursor
		}

		if finished {
			fmt.Fprintf(out, "event: end\ndata: %s\n\n", planJSON(map[string]string{"cursor": commit}))
			return
		}

		if _, err := fmt.Fprint(out, ": live\n\n"); err != nil || controller.Flush() != nil {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}
