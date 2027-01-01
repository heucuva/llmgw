package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func (chat conversation) afterCursor(cursor string) (int, bool) {
	if cursor == "" {
		return 0, true
	}

	start := slices.IndexFunc(chat.Turns, func(turn sessionTurn) bool { return turn.Cursor == cursor }) + 1
	return start, start != 0
}

func (handler *Handler) sessionEvents(out http.ResponseWriter, req *http.Request) {
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	values := req.Header.Values("Last-Event-ID")
	cursor := req.Header.Get("Last-Event-ID")
	if len(values) > 1 || cursor != "" && !apikey.ValidName(cursor) {
		writeError(out, http.StatusBadRequest, "expected a single session event cursor")
		return
	}

	settings := handler.Runtime()
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(settings.RequestTimeout))
	defer cancel()
	deadline, _ := ctx.Deadline()
	controller := http.NewResponseController(out)
	_ = controller.SetWriteDeadline(deadline)
	defer controller.SetWriteDeadline(time.Time{})
	ticker := time.NewTicker(time.Duration(settings.ProgressInterval))
	defer ticker.Stop()
	var revision string
	for ctx.Err() == nil {
		handler.mu.Lock()
		stopped := handler.closing || handler.drained != nil
		handler.mu.Unlock()
		if stopped {
			return
		}

		var chat conversation
		err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
			session := index.Sessions[id]
			if session == nil || session.Owner != owner || session.Username != entry.Username {
				return false, errSessionMissing
			}

			chat = session.Conversation
			return false, nil
		})
		if err != nil {
			if revision == "" {
				sessionError(out, err)
			}

			return
		}

		start, found := chat.afterCursor(cursor)
		if !found {
			if revision == "" {
				writeError(out, http.StatusGone, "session cursor unavailable; read the session again")
			}

			return
		}

		if revision == "" {
			out.Header().Set("Content-Type", "text/event-stream")
			if req.Method == http.MethodHead {
				return
			}
		}

		if revision != chat.Revision {
			for _, turn := range chat.Turns[start:] {
				if turn.Cursor == "" {
					continue
				}

				data := planJSON(map[string]string{"id": turn.ID})
				if _, err := fmt.Fprintf(out, "id: %s\nevent: turn\ndata: %s\n\n", turn.Cursor, data); err != nil {
					return
				}

				cursor = turn.Cursor
			}

			revision = chat.Revision
			data := planJSON(map[string]any{"revision": revision, "turns": len(chat.Turns)})
			if _, err := fmt.Fprintf(out, "event: session\ndata: %s\n\n", data); err != nil {
				return
			}
		} else if _, err := io.WriteString(out, ": keepalive\n\n"); err != nil {
			return
		}

		if controller.Flush() != nil {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
