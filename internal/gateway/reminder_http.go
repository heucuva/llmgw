package gateway

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

var (
	reminderTime       = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)
	errReminderTime    = errors.New("expected a future RFC 3339 due_at with an explicit offset")
	errReminderMissing = errors.New("reminder unavailable")
	errReminderChanged = errors.New("expected the current reminder ETag in If-Match")
	errReminderNotDue  = errors.New("only a due reminder can be acknowledged")
)

func (handler *Handler) serveReminder(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directNativeRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct local reminder access required")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	create := req.Method == http.MethodPost && id == ""
	var item reminder
	if create {
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
		defer clear(data)
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "reminder request too large")
			return
		}

		var input struct {
			Due      string          `json:"due_at"`
			Text     string          `json:"text"`
			Interval json.RawMessage `json:"interval"`
		}
		if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || strings.TrimSpace(input.Text) == "" {
			writeError(out, http.StatusBadRequest, "expected reminder text and due_at")
			return
		}

		due, err := time.Parse(time.RFC3339Nano, input.Due)
		if err != nil || !reminderTime.MatchString(input.Due) || due.UTC().Year() > 9999 {
			writeError(out, http.StatusBadRequest, errReminderTime.Error())
			return
		}

		item = reminder{ID: rand.Text(), Revision: rand.Text(), Due: due.UTC(), Text: input.Text}
		if input.Interval != nil {
			if json.Unmarshal(input.Interval, &item.Interval) != nil || item.Interval < minReminderInterval {
				writeError(out, http.StatusBadRequest, errReminderInterval.Error())
				return
			}

			item.State = reminderScheduled
		}
	} else if req.ContentLength != 0 {
		writeError(out, http.StatusBadRequest, "expected an empty request body")
		return
	}

	var items []reminder
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		limits := *policy.Reminders
		if create {
			if !item.Due.After(now) {
				return false, errReminderTime
			}

			if item.Interval != 0 && !limits.allowsInterval(item.Interval) {
				return false, errReminderInterval
			}

			item.Created = now
			return true, index.addReminder(limits, storedReminder{Owner: owner, Username: entry.Username, Reminder: item})
		}

		if id == "" {
			items = index.listReminders(owner, entry.Username, now, req.Pattern == "GET /v1/reminders/inbox", limits)
			return false, nil
		}

		stored, exists := index.Reminders[id]
		if !exists || stored.Owner != owner || stored.Username != entry.Username {
			return false, errReminderMissing
		}

		item = stored.Reminder
		if item.Interval != 0 {
			item.State = item.state(now, limits)
		}

		if req.Method == http.MethodGet || req.Method == http.MethodHead {
			return false, nil
		}

		match := req.Header.Values("If-Match")
		if len(match) != 1 || match[0] != `"`+item.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
			return false, errReminderChanged
		}

		if req.Method == http.MethodDelete {
			delete(index.Reminders, id)
			return true, nil
		}

		switch req.Pattern {
		case "POST /v1/reminders/{id}/pause":
			if item.State != reminderScheduled && item.State != reminderDue {
				return false, errReminderSeries
			}

			item.State = reminderPaused

		case "POST /v1/reminders/{id}/resume":
			if item.State != reminderPaused {
				return false, errReminderSeries
			}

			if err := item.advance(now); err != nil {
				return false, err
			}

		case "POST /v1/reminders/{id}/acknowledge":
			if item.state(now, limits) != reminderDue {
				return false, errReminderNotDue
			}

			if item.Interval == 0 {
				item.Acknowledged = &now
			} else if err := item.advance(now); err != nil {
				return false, err
			}

		default:
			return false, errReminderSeries
		}

		item.Revision = rand.Text()
		stored.Reminder = item
		index.Reminders[id] = stored
		return true, nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errReminderTime), errors.Is(err, errReminderInterval):
			writeError(out, http.StatusBadRequest, err.Error())
		case errors.Is(err, errReminderMissing):
			writeError(out, http.StatusNotFound, err.Error())
		case errors.Is(err, errReminderChanged):
			writeError(out, http.StatusPreconditionFailed, err.Error())
		case errors.Is(err, errReminderNotDue), errors.Is(err, errReminderSeries), errors.Is(err, errReminderRange):
			writeError(out, http.StatusConflict, err.Error())
		case errors.Is(err, errReminderQuota):
			writeError(out, http.StatusInsufficientStorage, err.Error())
		default:
			sessionError(out, err)
		}

		return
	}

	if item.Interval != 0 && handler.reminders != nil && (req.Method == http.MethodPost || req.Method == http.MethodDelete) {
		handler.reminders.reschedule()
	}

	if req.Method == http.MethodDelete {
		out.WriteHeader(http.StatusNoContent)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	if items != nil {
		json.NewEncoder(out).Encode(map[string][]reminder{"data": items})
		return
	}

	out.Header().Set("ETag", `"`+item.Revision+`"`)
	if create {
		out.Header().Set("Location", "/v1/reminders/"+item.ID)
		out.WriteHeader(http.StatusCreated)
	}

	json.NewEncoder(out).Encode(item)
}
