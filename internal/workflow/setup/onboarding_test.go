package setup

import (
	"strings"
	"testing"

	"github.com/heucuva/llmgw/internal/gateway"
)

func TestSetupDailyAgent(t *testing.T) {
	s := session{}
	s.Config = gateway.DefaultConfig()
	answers := map[string]string{
		"listener-access": `{"users":{"owner":["chat","sessions:read","chat:daily"]}}`,
		"templates":       `{"editor":{"version":1,"instructions":"Check wording."}}`,
		"template":        "template:editor", "agent-name": "desk", "agent-user": "owner", "agent-instructions": "Use plain English.",
	}
	s.Ask = func(p Prompt) (string, error) { return answers[p.ID], nil }
	if err := s.onboarding(); err != nil {
		t.Fatal(err)
	}
	if s.Config.Agents["desk"].Template != "editor" || s.Config.Onboarding().Checks["daily_users"] != 1 || !strings.Contains(strings.Join(s.notes, " "), "models --probe") {
		t.Fatal("missing guided daily configuration")
	}
}
