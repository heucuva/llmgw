package decision

import (
	"encoding/json"
	"testing"
)

func TestDecisionTable(t *testing.T) {
	type facts struct {
		Count int `expr:"count"`
	}

	var table Table[facts, bool]
	var rules []Rule[bool]
	if err := json.Unmarshal([]byte(`[{"when":"count > 1","then":false},{"then":true}]`), &rules); err != nil {
		t.Fatal(err)
	}

	if err := table.Compile("test", rules, true, nil); err != nil {
		t.Fatal(err)
	}

	for count, want := range map[int]bool{1: true, 2: false} {
		if got, err := table.Decide(facts{Count: count}); err != nil || got != want {
			t.Fatalf("count %d: got %t, want %t: %v",
				count,
				got,
				want,
				err)
		}
	}

	if err := table.Compile("test", rules[:1], true, nil); err == nil {
		t.Fatal("accepted a required stage without a fallback")
	}

	if err := table.Compile("test", nil, false, nil); err != nil || table.Enabled() {
		t.Fatal("empty optional stage should be disabled")
	}

	for _, raw := range []string{`{}`, `{"then":null}`, `{"when":" ","then":false}`, `{"then":true,"extra":1}`} {
		if json.Unmarshal([]byte(raw), new(Rule[bool])) == nil {
			t.Errorf("accepted invalid rule %s", raw)
		}
	}
}
