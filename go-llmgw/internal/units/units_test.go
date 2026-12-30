package units

import (
	"encoding/json"
	"testing"
	"time"
)

func TestByteSize(t *testing.T) {
	for input, want := range map[string]ByteSize{
		`268435456`:            268435456,
		`64000`:                64000,
		`"64000 B"`:            64000,
		`"64k"`:                65536,
		`"64KB"`:               65536,
		`"64kbytes"`:           65536,
		`"64Ki"`:               65536,
		`"256M"`:               256 << 20,
		`"1.5 g"`:              3 << 29,
		`"256 MiB"`:            268435456,
		`"256mib"`:             268435456,
		`"1.5 MB"`:             3 << 19,
		`"2mb"`:                2 << 20,
		`"1GB"`:                1 << 30,
		`"1 gb"`:               1 << 30,
		`"2GiB"`:               2 << 30,
		`"9007199254740993 B"`: 9007199254740993,
	} {
		var size ByteSize
		if err := json.Unmarshal([]byte(input), &size); err != nil || size != want {
			t.Errorf("size %s: got %d, want %d: %v",
				input,
				size,
				want,
				err)
		}
	}

	for _, input := range []string{`"1.5B"`, `"1.1KB"`, `"-1GB"`, `"8EB"`, `"8EiB"`, `"1 hour"`, `"1MB junk"`, `""`} {
		if json.Unmarshal([]byte(input), new(ByteSize)) == nil {
			t.Errorf("accepted invalid size %s", input)
		}
	}
}

func TestParseCount(t *testing.T) {
	for input, want := range map[string]int{"2k": 2000, "2Ki": 2048, "1.5M": 1500000} {
		if got, err := ParseCount(input); err != nil || got != want {
			t.Errorf("count %s: got %d, want %d: %v",
				input,
				got,
				want,
				err)
		}
	}

	for _, invalid := range []string{"1KB", "1.5", "1min", "8Ei"} {
		if _, err := ParseCount(invalid); err == nil {
			t.Errorf("accepted invalid count %q", invalid)
		}
	}
}

func TestDuration(t *testing.T) {
	for input, want := range map[string]time.Duration{
		`"1 \u00b5s 2 \u03bcs 3 us"`: 6 * time.Microsecond,
		`"1h30m"`:                    90 * time.Minute,
		`"1 HR 30 mins"`:             90 * time.Minute,
		`"1.5 seconds"`:              1500 * time.Millisecond,
		`"250 MS"`:                   250 * time.Millisecond,
		`"2 microseconds"`:           2 * time.Microsecond,
		`"1d"`:                       24 * time.Hour,
		`"1 week 2 days"`:            9 * 24 * time.Hour,
		`"250ms"`:                    250 * time.Millisecond,
		`"36h"`:                      36 * time.Hour,
	} {
		var duration Duration
		if err := json.Unmarshal([]byte(input), &duration); err != nil || time.Duration(duration) != want {
			t.Errorf("duration %s: got %v, want %v: %v",
				input,
				time.Duration(duration),
				want,
				err)
		}

		data, err := json.Marshal(duration)
		var restored Duration
		if err != nil || json.Unmarshal(data, &restored) != nil || restored != duration {
			t.Errorf("duration did not round trip: %s", data)
		}
	}
}
