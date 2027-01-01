package units

import (
	"encoding/json"
	"testing"
)

func TestSlots(t *testing.T) {
	for text, want := range map[string]Slots{`"unlimited"`: UnlimitedSlots, "0": 0, "42": 42} {
		var slots Slots
		if err := json.Unmarshal([]byte(text), &slots); err != nil || slots != want {
			t.Fatalf("decode %s: %v, %v", text, slots, err)
		}

		if data, err := json.Marshal(slots); err != nil || string(data) != text {
			t.Fatalf("encode %v: %s, %v", slots, data, err)
		}
	}

	for _, invalid := range []string{`"many"`, `"2"`, "-1", "1.5", "null", "true"} {
		if json.Unmarshal([]byte(invalid), new(Slots)) == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}

	if UnlimitedSlots.Remaining(3) != UnlimitedSlots || Slots(2).Remaining(3) != 0 || Slots(3).Add(UnlimitedSlots) != UnlimitedSlots || (UnlimitedSlots-2).Add(3) != UnlimitedSlots-1 {
		t.Fatal("slot arithmetic lost a limit or overflowed")
	}
}
