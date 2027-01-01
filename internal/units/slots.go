package units

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
)

type Slots int

const UnlimitedSlots Slots = math.MaxInt

func (slots *Slots) UnmarshalJSON(data []byte) error {
	var label string
	if json.Unmarshal(data, &label) == nil && label == "unlimited" {
		*slots = UnlimitedSlots
		return nil
	}

	value, err := strconv.Atoi(string(data))
	if err != nil || value < 0 || Slots(value) == UnlimitedSlots {
		return errors.New(`capacity must be a nonnegative integer or "unlimited"`)
	}

	*slots = Slots(value)
	return nil
}

func (slots Slots) MarshalJSON() ([]byte, error) {
	if slots == UnlimitedSlots {
		return json.Marshal("unlimited")
	}

	return json.Marshal(int(slots))
}

func (slots Slots) String() string {
	if slots == UnlimitedSlots {
		return "unlimited"
	}

	return strconv.Itoa(int(slots))
}

func (slots Slots) Remaining(active int) Slots {
	if slots == UnlimitedSlots {
		return UnlimitedSlots
	}

	return max(0, slots-Slots(active))
}

func (slots Slots) Add(other Slots) Slots {
	if slots == UnlimitedSlots || other == UnlimitedSlots {
		return UnlimitedSlots
	}

	return slots + min(other, UnlimitedSlots-1-slots)
}
