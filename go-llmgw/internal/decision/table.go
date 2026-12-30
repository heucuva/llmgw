package decision

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/heucuva/go-llmgw/internal/codec"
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

type compiledRule[Action any] struct {
	condition *vm.Program
	action    Action
}

type Table[Facts, Action any] struct {
	rules []compiledRule[Action]
}

func (table *Table[Facts, Action]) Compile(stage string, configured []Rule[Action], required bool, validate func(Action) error) error {
	var facts Facts
	rules := make([]compiledRule[Action], len(configured))
	for index, rule := range configured {
		var condition *vm.Program
		var err error
		if rule.When != "" {
			condition, err = expr.Compile(rule.When, expr.Env(facts), expr.AsBool(), expr.DisableAllBuiltins())
		} else if index != len(configured)-1 {
			err = errors.New("unconditional rule must be last")
		}

		if err == nil && validate != nil {
			err = validate(rule.Then)
		}

		if err != nil {
			return fmt.Errorf("rules.%s[%d]: %w",
				stage,
				index,
				err)
		}

		rules[index] = compiledRule[Action]{condition, rule.Then}
	}

	if required && (len(configured) == 0 || configured[len(configured)-1].When != "") {
		return fmt.Errorf("rules.%s requires a final unconditional rule", stage)
	}

	table.rules = rules
	return nil
}

func (table Table[Facts, Action]) Enabled() bool {
	return len(table.rules) != 0
}

func (table Table[Facts, Action]) Decide(facts Facts) (Action, error) {
	var zero Action
	for _, rule := range table.rules {
		if rule.condition != nil {
			matched, err := expr.Run(rule.condition, facts)
			if err != nil {
				return zero, err
			}

			if matched != true {
				continue
			}
		}

		return rule.action, nil
	}

	return zero, nil
}
