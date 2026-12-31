package inference

import (
	"errors"
	"slices"
	"testing"
)

type testTools struct {
	Toolbox
	state  State
	stages []string
	builds int
}

func (tools *testTools) State() State     { return tools.state }
func (tools *testTools) Round(number int) {}
func (tools *testTools) Notify() bool     { return false }
func (tools *testTools) Accept()          {}
func (tools *testTools) Finish() error    { return nil }

func (tools *testTools) Progress(name, phase string) error {
	tools.stages = append(tools.stages, name)
	return nil
}

func (tools *testTools) Generate(prompt string, required bool) (bool, error) {
	return required, nil
}

func (tools *testTools) Build() error {
	tools.builds++
	if tools.builds == 1 {
		return errors.New("invalid task")
	}

	tools.state.Workers = true
	tools.state.Delegated = true
	return nil
}

func (tools *testTools) Correct(reason error, retry int) {
	tools.stages = append(tools.stages, "correct")
}

func (tools *testTools) Dispatch(continuation bool) error {
	tools.state.Rounds++
	return nil
}

func (tools *testTools) Execute() error {
	tools.state.Workers = false
	return nil
}

func TestProgram(t *testing.T) {
	stages := Agent[string]()
	stages[2].Name = "dispatch"
	stages[3].DependsOn = []string{"dispatch"}
	program, err := Compile("custom", stages, nil)
	if err != nil {
		t.Fatal(err)
	}

	tools := &testTools{state: State{Adaptive: true, RequireAction: true, DelegationRetries: 1}}
	if err := program.Run(t.Context(), tools); err != nil {
		t.Fatal(err)
	}

	want := []string{"plan", "build-pipelines", "correct", "build-pipelines", "dispatch", "synthesize"}
	if !slices.Equal(tools.stages, want) {
		t.Fatalf("stages: %v", tools.stages)
	}
}
