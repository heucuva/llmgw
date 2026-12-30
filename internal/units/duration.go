package units

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Duration time.Duration

var durationPart = regexp.MustCompile(`^([0-9]+(?:\.[0-9]*)?|\.[0-9]+)\s*([a-z\x{00b5}\x{03bc}]+)`)

func ParseDuration(text string) (time.Duration, error) {
	const (
		hoursPerDay = 24
		daysPerWeek = 7
	)
	remaining := strings.TrimSpace(text)
	if parsed, err := time.ParseDuration(remaining); err == nil {
		return parsed, nil
	}

	remaining = strings.ToLower(strings.TrimPrefix(remaining, "+"))
	var normalized strings.Builder
	for remaining != "" {
		part := durationPart.FindStringSubmatch(remaining)
		if part == nil {
			return 0, fmt.Errorf("invalid duration %q", text)
		}

		number, unit := part[1], part[2]
		switch unit {
		case "ns", "nsec", "nsecs", "nanosecond", "nanoseconds":
			unit = "ns"
		case "us", "\u00b5s", "\u03bcs", "usec", "usecs", "microsecond", "microseconds":
			unit = "us"
		case "ms", "msec", "msecs", "millisecond", "milliseconds":
			unit = "ms"
		case "s", "sec", "secs", "second", "seconds":
			unit = "s"
		case "m", "min", "mins", "minute", "minutes":
			unit = "m"
		case "h", "hr", "hrs", "hour", "hours":
			unit = "h"
		case "d", "day", "days", "w", "wk", "wks", "week", "weeks":
			count, err := strconv.ParseUint(number, 10, 32)
			if err != nil {
				return 0, errors.New("expected a whole number of days or weeks")
			}

			if unit[0] == 'w' {
				count *= daysPerWeek
			}

			number, unit = strconv.FormatUint(count*hoursPerDay, 10), "h"
		default:
			return 0, fmt.Errorf("unknown duration unit %q", unit)
		}

		normalized.WriteString(number)
		normalized.WriteString(unit)
		remaining = strings.TrimSpace(remaining[len(part[0]):])
	}

	return time.ParseDuration(normalized.String())
}

func (duration *Duration) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*duration = 0
		return nil
	}

	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("expected a duration string: %w", err)
	}

	parsed, err := ParseDuration(text)
	if err != nil || parsed <= 0 {
		return fmt.Errorf("expected a positive duration such as 15m or 1 hr 30 min, got %q", text)
	}

	*duration = Duration(parsed)
	return nil
}

func (duration Duration) MarshalText() ([]byte, error) {
	value := time.Duration(duration)
	text := value.String()
	if value >= time.Hour && value%time.Hour == 0 {
		text = strings.TrimSuffix(text, "0m0s")
	} else if value >= time.Minute && value%time.Minute == 0 {
		text = strings.TrimSuffix(text, "0s")
	}

	return []byte(text), nil
}
