package decision

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
)

type Rule[Action any] struct {
	When string `json:"when,omitempty"`
	Then Action `json:"then"`
}

func (rule *Rule[Action]) UnmarshalJSON(data []byte) error {
	var entry struct {
		When json.RawMessage
		Then *Action
	}

	if err := codec.Decode(data, &entry); err != nil {
		return err
	}

	if entry.Then == nil {
		return errors.New("rule requires a then action")
	}

	var condition string
	if entry.When != nil && (json.Unmarshal(entry.When, &condition) != nil || strings.TrimSpace(condition) == "") {
		return errors.New("when must be a nonblank expression; omit it for an unconditional rule")
	}

	*rule = Rule[Action]{When: condition, Then: *entry.Then}
	return nil
}
