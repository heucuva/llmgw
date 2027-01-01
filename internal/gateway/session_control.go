package gateway

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/apikey"
)

const sessionProtocol = "llmgw.session.v1"

func directLoopbackRequest(req *http.Request, listen string) bool {
	local, ok := req.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	remote, _, err := net.SplitHostPort(req.RemoteAddr)
	if !ok || local == nil || !local.IP.IsLoopback() || local.String() != listen || req.Host != listen ||
		err != nil || !net.ParseIP(remote).IsLoopback() || req.URL.RawQuery != "" {
		return false
	}

	for name := range req.Header {
		name = strings.ToLower(name)
		if name == "forwarded" || name == "via" || name == "x-real-ip" || strings.HasPrefix(name, "x-forwarded-") {
			return false
		}
	}

	return true
}

func directControlRequest(req *http.Request, listen string) bool {
	return req.ContentLength == 0 && directNativeRequest(req, listen)
}

func directNativeRequest(req *http.Request, listen string) bool {
	if !directLoopbackRequest(req, listen) || len(req.Header.Values("Origin")) != 0 {
		return false
	}

	for name := range req.Header {
		if strings.HasPrefix(strings.ToLower(name), "sec-fetch-") {
			return false
		}
	}

	return true
}

func (handler *Handler) sessionControl(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directControlRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct loopback control required")
		return
	}

	protocols := req.Header.Values("Sec-WebSocket-Protocol")
	if req.Method != http.MethodGet || len(protocols) != 1 || protocols[0] != sessionProtocol {
		writeError(out, http.StatusBadRequest, "expected WebSocket subprotocol "+sessionProtocol)
		return
	}

	cursor := req.Header.Get("Last-Event-ID")
	if len(req.Header.Values("Last-Event-ID")) > 1 || cursor != "" && !apikey.ValidName(cursor) {
		writeError(out, http.StatusBadRequest, "expected a single session event cursor")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	settings := handler.Runtime()
	deadline := time.Now().Add(time.Duration(settings.RequestTimeout))
	if !entry.Expires.IsZero() && entry.Expires.Before(deadline) {
		deadline = entry.Expires
	}

	ctx, cancel := context.WithDeadline(req.Context(), deadline)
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

	id := req.PathValue("id")
	ticker := time.NewTicker(time.Duration(settings.ProgressInterval))
	defer ticker.Stop()
	var conn *websocket.Conn
	var revision string
	var previous sessionReceipt
	for ctx.Err() == nil {
		var chat conversation
		var receipt sessionReceipt
		err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
			session := index.Sessions[id]
			if session == nil || session.Owner != owner || session.Username != entry.Username {
				return false, errSessionMissing
			}

			chat = session.Conversation
			receipt = handler.taskReceipt(session, now)
			return false, nil
		})
		if err != nil {
			if conn == nil {
				sessionError(out, err)
			}

			return
		}

		start, found := chat.afterCursor(cursor)
		if !found {
			if conn == nil {
				writeError(out, http.StatusGone, "session cursor unavailable; read the session again")
			}

			return
		}

		if conn == nil {
			conn, err = websocket.Accept(out, req, &websocket.AcceptOptions{Subprotocols: []string{sessionProtocol}})
			if err != nil {
				return
			}

			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				defer cancel()
				if _, _, err := conn.Reader(ctx); err == nil {
					conn.Close(websocket.StatusPolicyViolation, "read-only control stream")
				}
			}()
			defer func() {
				cancel()
				conn.CloseNow()
				<-readerDone
			}()

			if cursor == "" {
				start = len(chat.Turns)
			}
		}

		if chat.Revision != revision || receipt != previous {
			writeCtx, stop := context.WithTimeout(ctx, time.Duration(settings.IdleTimeout))
			err = writeControlSnapshot(writeCtx, conn, chat, start, receipt, int64(settings.EventBytes))
			stop()
			if err != nil {
				return
			}

			revision, previous = chat.Revision, receipt
			if len(chat.Turns) > 0 {
				cursor = chat.Turns[len(chat.Turns)-1].Cursor
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func writeControlSnapshot(ctx context.Context, conn *websocket.Conn, chat conversation, start int, receipt sessionReceipt, limit int64) error {
	write := func(metadata map[string]any) error {
		data := planJSON(metadata)
		if int64(len(data)) > limit {
			return http.ErrContentLength
		}

		return conn.Write(ctx, websocket.MessageText, data)
	}
	var cursor string
	for index, turn := range chat.Turns {
		if turn.Cursor == "" {
			continue
		}

		cursor = turn.Cursor
		if index >= start {
			if err := write(map[string]any{"type": "turn", "cursor": cursor}); err != nil {
				return err
			}
		}
	}

	return write(map[string]any{
		"type": "session", "revision": chat.Revision, "turns": len(chat.Turns), "cursor": cursor, "task": receipt.metadata(),
	})
}
