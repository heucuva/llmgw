package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/heucuva/go-llmgw/internal/codec"
)

const (
	daysPerWeek    = 7
	minutesPerHour = 60
	clockLayout    = "15:04"
)

type scheduleSpec struct {
	Timezone string   `json:"timezone,omitempty"`
	Days     []string `json:"days,omitempty"`
	Hours    []string `json:"hours,omitempty"`
}

type timeWindow struct {
	start int
	end   int
}

type Weekly struct {
	spec     scheduleSpec
	location *time.Location
	days     [daysPerWeek]bool
	windows  []timeWindow
}

func (schedule Weekly) MarshalJSON() ([]byte, error) {
	return json.Marshal(schedule.spec)
}

func (schedule *Weekly) UnmarshalJSON(data []byte) error {
	var spec scheduleSpec
	if err := codec.Decode(data, &spec); err != nil {
		return err
	}

	if spec.Days == nil && spec.Hours == nil {
		return errors.New("schedule needs days or hours; omit schedule for unrestricted operation")
	}

	if (spec.Days != nil && len(spec.Days) == 0) || (spec.Hours != nil && len(spec.Hours) == 0) {
		return errors.New("schedule days and hours cannot be empty lists")
	}

	parsed := Weekly{spec: spec, location: time.Local}
	if spec.Timezone != "" {
		location, err := time.LoadLocation(spec.Timezone)
		if err != nil {
			return fmt.Errorf("schedule timezone: %w", err)
		}

		parsed.location = location
	}

	for _, name := range spec.Days {
		day, ok := parseWeekday(name)
		if !ok || parsed.days[day] {
			return fmt.Errorf("invalid or duplicate schedule day %q", name)
		}

		parsed.days[day] = true
	}

	for _, hours := range spec.Hours {
		window, ok := parseWindow(hours)
		if !ok || slices.Contains(parsed.windows, window) {
			return fmt.Errorf("invalid or duplicate schedule hours %q; use HH:MM-HH:MM", hours)
		}

		parsed.windows = append(parsed.windows, window)
	}

	*schedule = parsed
	return nil
}

func parseWeekday(name string) (time.Weekday, bool) {
	for day := time.Sunday; day <= time.Saturday; day++ {
		full := day.String()
		if strings.EqualFold(name, full) || strings.EqualFold(name, full[:3]) {
			return day, true
		}
	}

	return 0, false
}

func parseWindow(hours string) (timeWindow, bool) {
	start, end, ok := strings.Cut(hours, "-")
	if !ok || len(start) != len(clockLayout) || len(end) != len(clockLayout) {
		return timeWindow{}, false
	}

	from, err := time.Parse(clockLayout, start)
	if err != nil {
		return timeWindow{}, false
	}

	window := timeWindow{start: from.Hour()*minutesPerHour + from.Minute()}
	if end == "24:00" {
		window.end = 24 * minutesPerHour
		return window, true
	}

	until, err := time.Parse(clockLayout, end)
	if err != nil {
		return timeWindow{}, false
	}

	window.end = until.Hour()*minutesPerHour + until.Minute()
	return window, window.start != window.end
}

func (schedule *Weekly) Valid() bool {
	return schedule == nil || schedule.location != nil
}

func (schedule *Weekly) Open(now time.Time) bool {
	if schedule == nil {
		return true
	}

	local := now.In(schedule.location)
	day := local.Weekday()
	today := schedule.spec.Days == nil || schedule.days[day]
	if len(schedule.windows) == 0 {
		return today
	}

	minute := local.Hour()*minutesPerHour + local.Minute()
	for _, window := range schedule.windows {
		if window.start < window.end {
			if today && minute >= window.start && minute < window.end {
				return true
			}

			continue
		}

		previous := (day + daysPerWeek - 1) % daysPerWeek
		yesterday := schedule.spec.Days == nil || schedule.days[previous]
		if (today && minute >= window.start) || (yesterday && minute < window.end) {
			return true
		}
	}

	return false
}
