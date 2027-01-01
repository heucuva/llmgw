package gateway

import (
	"errors"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/heucuva/llmgw/internal/units"
)

var errWorkClock = errors.New("expected one future deadline, anchored interval, zoned five-field cron or registered event source")

type workTrigger struct {
	At        time.Time      `json:"at,omitzero"`
	Every     units.Duration `json:"every,omitempty"`
	Cron      string         `json:"cron,omitempty"`
	Zone      string         `json:"zone,omitempty"`
	Source    string         `json:"source,omitempty"`
	Misfire   string         `json:"misfire,omitempty"`
	Overlap   string         `json:"overlap"`
	Condition string         `json:"condition,omitempty"`
	Quiet     bool           `json:"quiet,omitempty"`
}

type workCron struct {
	location  *time.Location
	fields    [5]uint64
	eitherDay bool
}

func cronBits(field string, low, high int) (uint64, error) {
	var bits uint64
	for part := range strings.SplitSeq(field, ",") {
		span, stride, stepped := strings.Cut(part, "/")
		step := 1
		var err error
		if stepped {
			step, err = strconv.Atoi(stride)
			if err != nil || step < 1 || step > high-low+1 {
				return 0, errWorkClock
			}
		}

		first, last := low, high
		if span != "*" {
			from, to, ranged := strings.Cut(span, "-")
			first, err = strconv.Atoi(from)
			if err != nil || first < low || first > high {
				return 0, errWorkClock
			}

			if ranged {
				last, err = strconv.Atoi(to)
				if err != nil || last < first || last > high {
					return 0, errWorkClock
				}
			} else if !stepped {
				last = first
			}
		}

		for i := first; i <= last; i += step {
			bits |= 1 << i
		}
	}

	return bits, nil
}

func (trigger workTrigger) parseCron() (workCron, error) {
	fields := strings.Fields(trigger.Cron)
	if len(fields) != 5 || len(trigger.Cron) > 256 || trigger.Zone == "" || trigger.Zone == "Local" {
		return workCron{}, errWorkClock
	}

	location, err := time.LoadLocation(trigger.Zone)
	if err != nil {
		return workCron{}, errWorkClock
	}

	clock := workCron{location: location, eitherDay: !strings.HasPrefix(fields[2], "*") && !strings.HasPrefix(fields[4], "*")}
	for i, bounds := range [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}} {
		clock.fields[i], err = cronBits(fields[i], bounds[0], bounds[1])
		if err != nil {
			return workCron{}, err
		}
	}

	return clock, nil
}

// Walk real instants, not constructed local times: gaps have no matching
// instant, and both sides of a fold are distinct scheduled occurrences.
func (clock workCron) next(after time.Time) time.Time {
	t := after.UTC().Truncate(time.Minute).Add(time.Minute)
	until := t.AddDate(8, 1, 0)
	for t.Before(until) {
		local := t.In(clock.location)
		dom := clock.fields[2]&(1<<local.Day()) != 0
		dow := clock.fields[4]&(1<<local.Weekday()) != 0
		day := dom && dow || clock.eitherDay && (dom || dow)
		if day && clock.fields[3]&(1<<local.Month()) != 0 && clock.fields[1]&(1<<local.Hour()) != 0 {
			if clock.fields[0]&(1<<local.Minute()) != 0 {
				return t
			}

			t = t.Add(time.Minute)
			continue
		}

		next := t.Add(time.Duration(60-local.Minute()) * time.Minute)
		if _, transition := local.ZoneBounds(); !transition.IsZero() && transition.Before(next) {
			next = transition.UTC().Add(time.Minute - time.Nanosecond).Truncate(time.Minute)
		}

		t = next
	}

	return time.Time{}
}

func (trigger workTrigger) first(now time.Time) (time.Time, error) {
	if trigger.Overlap != "skip" && trigger.Overlap != "coalesce" {
		return time.Time{}, errWorkClock
	}

	switch trigger.Condition {
	case "", "previous_failed", "previous_completed", "session_idle":
	default:
		return time.Time{}, errWorkClock
	}

	if trigger.Source != "" {
		if trigger.At.IsZero() && trigger.Every == 0 && trigger.Cron == "" && trigger.Zone == "" && trigger.Misfire == "" && routeName.MatchString(trigger.Source) {
			return time.Time{}, nil
		}

		return time.Time{}, errWorkClock
	}

	if trigger.Misfire != "skip" && trigger.Misfire != "once" {
		return time.Time{}, errWorkClock
	}

	if trigger.Cron != "" {
		clock, err := trigger.parseCron()
		if err == nil && trigger.At.IsZero() && trigger.Every == 0 {
			if due := clock.next(now); !due.IsZero() {
				return due, nil
			}
		}

		return time.Time{}, errWorkClock
	}

	if trigger.Zone != "" || !trigger.At.After(now) || trigger.Every != 0 && trigger.Every < units.Duration(time.Minute) {
		return time.Time{}, errWorkClock
	}

	return trigger.At.UTC(), nil
}

func (trigger workTrigger) advance(due, now time.Time) time.Time {
	if trigger.Every > 0 {
		period := time.Duration(trigger.Every)
		return now.Add(period - now.Sub(due)%period)
	}

	if trigger.Cron != "" {
		if clock, err := trigger.parseCron(); err == nil {
			return clock.next(now)
		}
	}

	return time.Time{}
}
