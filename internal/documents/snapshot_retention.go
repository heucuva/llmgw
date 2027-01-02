package documents

import (
	"encoding/json"
)

type SnapshotRetention struct {
	Count int
	Full  bool
}

func (retention SnapshotRetention) valid() bool {
	if retention.Full {
		return retention.Count == 0
	}

	return retention.Count > 0
}

func (retention *SnapshotRetention) UnmarshalJSON(data []byte) error {
	var setting SnapshotRetention
	if data[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil || text != fullHistory {
			return errRetention
		}

		setting.Full = true
	} else if err := json.Unmarshal(data, &setting.Count); err != nil || !setting.valid() {
		return errRetention
	}

	*retention = setting
	return nil
}

func (retention SnapshotRetention) MarshalJSON() ([]byte, error) {
	if !retention.valid() {
		return nil, errRetention
	}

	if retention.Full {
		return json.Marshal(fullHistory)
	}

	return json.Marshal(retention.Count)
}
