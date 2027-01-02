package decision

import (
	"errors"
	"fmt"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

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
