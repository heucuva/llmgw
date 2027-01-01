package gateway

import (
	"errors"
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
)

var errReminderQuota = errors.New("reminder quota reached")

type ReminderPolicy struct {
	MaxReminders int            `json:"max_reminders"`
	MaxBytes     units.ByteSize `json:"max_bytes"`
}

type storedReminder struct {
	Owner    string   `json:"owner"`
	Username string   `json:"username"`
	Reminder reminder `json:"reminder"`
}

type reminder struct {
	ID           string     `json:"id"`
	Revision     string     `json:"revision"`
	Created      time.Time  `json:"created_at"`
	Due          time.Time  `json:"due_at"`
	Acknowledged *time.Time `json:"acknowledged_at,omitempty"`
	Text         string     `json:"text,omitempty"`
}

type reminderSummary struct {
	reminder
	State string `json:"state"`
}

func (stored storedReminder) valid(id string) bool {
	item := stored.Reminder
	return apikey.ValidName(stored.Owner) && apikey.ValidName(stored.Username) && id == item.ID && apikey.ValidName(id) &&
		apikey.ValidName(item.Revision) && !item.Created.IsZero() && item.Due.After(item.Created) &&
		(item.Acknowledged == nil || !item.Acknowledged.Before(item.Due)) && strings.TrimSpace(item.Text) != ""
}

func (item reminder) state(now time.Time) string {
	if item.Acknowledged != nil {
		return reminderAcknowledged
	}

	if now.Before(item.Due) {
		return reminderScheduled
	}

	return reminderDue
}

func (index sessionIndex) listReminders(owner, username string, now time.Time, inbox bool) []reminderSummary {
	items := make([]reminderSummary, 0)
	for _, stored := range index.Reminders {
		if stored.Owner != owner || stored.Username != username {
			continue
		}

		item := stored.Reminder
		state := item.state(now)
		if inbox && state != reminderDue {
			continue
		}

		item.Text = ""
		items = append(items, reminderSummary{reminder: item, State: state})
	}

	slices.SortFunc(items, func(left, right reminderSummary) int {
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
