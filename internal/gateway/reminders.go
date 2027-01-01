package gateway

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	reminderScheduled    = "scheduled"
	reminderDue          = "due"
	reminderAcknowledged = "acknowledged"
	reminderPaused       = "paused"
	reminderSuspended    = "suspended"
	minReminderInterval  = units.Duration(time.Minute)
)

var (
	errReminderQuota    = errors.New("reminder quota reached")
	errReminderInterval = errors.New("expected an enabled interval at or above the configured minimum")
	errReminderSeries   = errors.New("this operation requires an active recurring reminder in the expected state")
	errReminderRange    = errors.New("next reminder time is outside the supported date range")
)

type ReminderPolicy struct {
	MaxReminders int            `json:"max_reminders"`
	MaxBytes     units.ByteSize `json:"max_bytes"`
	MinInterval  units.Duration `json:"min_interval,omitempty"`
}

func (policy ReminderPolicy) allowsInterval(interval units.Duration) bool {
	return policy.MinInterval >= minReminderInterval && interval >= policy.MinInterval
}

type storedReminder struct {
	Owner    string   `json:"owner"`
	Username string   `json:"username"`
	Reminder reminder `json:"reminder"`
}

type reminder struct {
	ID           string         `json:"id"`
	Revision     string         `json:"revision"`
	Created      time.Time      `json:"created_at"`
	Due          time.Time      `json:"due_at"`
	Acknowledged *time.Time     `json:"acknowledged_at,omitempty"`
	Text         string         `json:"text,omitempty"`
	Interval     units.Duration `json:"interval,omitempty"`
	State        string         `json:"state,omitempty"`
}

func (stored storedReminder) valid(id string) bool {
	item := stored.Reminder
	if item.Interval == 0 {
		if item.State != "" {
			return false
		}
	} else if item.Interval < minReminderInterval || item.Acknowledged != nil ||
		item.State != reminderScheduled && item.State != reminderDue && item.State != reminderPaused {
		return false
	}

	return apikey.ValidName(stored.Owner) && apikey.ValidName(stored.Username) && id == item.ID && apikey.ValidName(id) &&
		apikey.ValidName(item.Revision) && !item.Created.IsZero() && item.Due.After(item.Created) &&
		(item.Acknowledged == nil || !item.Acknowledged.Before(item.Due)) && strings.TrimSpace(item.Text) != ""
}

func (item reminder) state(now time.Time, policy ReminderPolicy) string {
	if item.Interval != 0 {
		if !policy.allowsInterval(item.Interval) {
			return reminderSuspended
		}

		if item.State == reminderPaused || item.State == reminderDue {
			return item.State
		}
	}

	if item.Acknowledged != nil {
		return reminderAcknowledged
	}

	if now.Before(item.Due) {
		return reminderScheduled
	}

	return reminderDue
}

func (item *reminder) advance(now time.Time) error {
	interval := time.Duration(item.Interval)
	if item.State == reminderDue && now.Before(item.Due) {
		now = item.Due
	}

	// Jump over missed slots without shifting the original phase or multiplying
	// the interval beyond the range of a time.Duration.
	for !item.Due.After(now) {
		elapsed := now.Sub(item.Due)
		item.Due = item.Due.Add(elapsed - elapsed%interval).Add(interval)
	}

	if item.Due.Year() > 9999 {
		return errReminderRange
	}

	item.State = reminderScheduled
	return nil
}

func (index sessionIndex) listReminders(owner, username string, now time.Time, inbox bool, policy ReminderPolicy) []reminder {
	items := make([]reminder, 0)
	for _, stored := range index.Reminders {
		if stored.Owner != owner || stored.Username != username {
			continue
		}

		item := stored.Reminder
		item.State = item.state(now, policy)
		if inbox && item.State != reminderDue {
			continue
		}

		item.Text = ""
		items = append(items, item)
	}

	slices.SortFunc(items, func(left, right reminder) int {
		if order := left.Due.Compare(right.Due); order != 0 {
			return order
		}

		return strings.Compare(left.ID, right.ID)
	})
	return items
}

func (index sessionIndex) addReminder(policy ReminderPolicy, item storedReminder) error {
	count, size := 1, len(item.Reminder.Text)
	for _, other := range index.Reminders {
		if other.Owner == item.Owner && other.Username == item.Username {
			count++
			size += len(other.Reminder.Text)
		}
	}

	if count > policy.MaxReminders || units.ByteSize(size) > policy.MaxBytes {
		return errReminderQuota
	}

	index.Reminders[item.Reminder.ID] = item
	return nil
}

func (index sessionIndex) scheduleReminders(policy ReminderPolicy, now time.Time) (time.Time, bool) {
	var next time.Time
	changed := false
	for id, stored := range index.Reminders {
		item := &stored.Reminder
		if item.State != reminderScheduled || !policy.allowsInterval(item.Interval) {
			continue
		}

		if !item.Due.After(now) {
			item.State = reminderDue
			index.Reminders[id] = stored
			changed = true
		} else if next.IsZero() || item.Due.Before(next) {
			next = item.Due
		}
	}

	return next, changed
}

type assistantWorker struct {
	wake   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}
}

func newAssistantWorker() (*assistantWorker, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	return &assistantWorker{wake: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}, ctx
}

func (worker *assistantWorker) stop() {
	if worker != nil {
		worker.cancel()
		<-worker.done
	}
}

func (worker *assistantWorker) reschedule() {
	if worker == nil {
		return
	}

	select {
	case worker.wake <- struct{}{}:
	default:
	}
}

func startReminderWorker(policy SessionPolicy, store *apikey.AssistantStore, logger *log.Logger, next time.Time) *assistantWorker {
	worker, ctx := newAssistantWorker()
	go func() {
		defer close(worker.done)
		for {
			var alarm <-chan time.Time
			if !next.IsZero() {
				alarm = time.After(time.Until(next))
			}

			select {
			case <-ctx.Done():
				return
			case <-worker.wake:
			case <-alarm:
			}

			err := policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
				var changed bool
				next, changed = index.scheduleReminders(*policy.Reminders, now)
				return changed, nil
			})
			if err != nil {
				if logger != nil {
					logger.Print("recurring reminder state unavailable; retrying in one minute")
				}

				next = time.Now().Add(time.Minute)
			}
		}
	}()
	return worker
}
