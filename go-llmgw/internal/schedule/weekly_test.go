package schedule

import (
	"encoding/json"
	"testing"
	"time"
)

func testSchedule(t *testing.T, data string) *Weekly {
	t.Helper()
	var schedule Weekly
	if err := json.Unmarshal([]byte(data), &schedule); err != nil {
		t.Fatal(err)
	}

	return &schedule
}

func TestSchedule(t *testing.T) {
	const hours = `{"timezone":"UTC","days":["Sat","Monday"],"hours":["08:00-12:00","13:00-18:00","22:00-02:00"]}`
	schedule := testSchedule(t, hours)
	data, err := json.Marshal(schedule)
	if err != nil || string(data) != hours {
		t.Fatalf("schedule round trip: %s %v",
			data,
			err)
	}

	saturday := time.Date(2026, time.December, 26, 0, 0, 0, 0, time.UTC)
	var unrestricted *Weekly
	if !unrestricted.Valid() || !unrestricted.Open(saturday) || new(Weekly).Valid() || !schedule.Valid() {
		t.Fatal("only omitted or initialized schedules should be valid")
	}

	for offset, want := range map[time.Duration]bool{
		0: false, 8*time.Hour - time.Nanosecond: false, 8 * time.Hour: true,
		12 * time.Hour: false, 13 * time.Hour: true, 18 * time.Hour: false,
		22 * time.Hour: true, 24 * time.Hour: true, 26 * time.Hour: false,
		32 * time.Hour: false, 46 * time.Hour: false, 49 * time.Hour: false, 56 * time.Hour: true,
	} {
		instant := saturday.Add(offset)
		if schedule.Open(instant) != want {
			t.Errorf("at %v want open=%v",
				instant,
				want)
		}
	}

	local := testSchedule(t, `{"days":["Saturday"]}`)
	if !local.Open(time.Date(2026, time.December, 26, 23, 59, 0, 0, time.Local)) || local.Open(time.Date(2026, time.December, 27, 0, 0, 0, 0, time.Local)) {
		t.Fatal("days without hours must use full local days")
	}

	eastern := testSchedule(t, `{"timezone":"America/New_York","hours":["19:00-24:00"]}`)
	if !eastern.Open(saturday) || eastern.Open(saturday.Add(5*time.Hour)) || !eastern.Open(saturday.AddDate(0, -6, 0).Add(-time.Hour)) {
		t.Fatal("hours-only schedule ignored time zone or daylight saving time")
	}
}

func TestInvalidSchedule(t *testing.T) {
	for _, input := range []string{
		`{}`, `{"days":[]}`, `{"hours":[]}`, `{"days":["Mo"]}`, `{"days":["sun","Sunday"]}`,
		`{"timezone":"Not/A_Zone","days":["fri"]}`, `{"unknown":"mon","days":["mon"]}`,
		`{"hours":["08:00-08:00"]}`, `{"hours":["9:00-12:00"]}`, `{"hours":["24:00-09:00"]}`,
		`{"hours":["00:60-01:00"]}`, `{"hours":["01:00-25:00"]}`, `{"hours":["08:00"]}`,
		`{"hours":["10:00-18:00","10:00-18:00"]}`,
	} {
		var schedule Weekly
		if json.Unmarshal([]byte(input), &schedule) == nil {
			t.Errorf("accepted schedule %s", input)
		}
	}
}
