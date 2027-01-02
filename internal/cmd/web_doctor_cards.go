package cmd

import "strings"

type doctorMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Retain only public prompts, selected labels and results, never submitted
// form data. Completed cards have no action descriptors on reconnect.
func (session *webDoctorSession) record(before webDoctorView, action string, dialog int) {
	s := session.screen
	add := func(role, text string) {
		session.history = append(session.history, doctorMessage{role, text})
	}
	if action == "message" {
		for _, line := range s.dialog[dialog:] {
			if text, ok := strings.CutPrefix(line, "You   "); ok {
				add("user", text)
			} else {
				add("assistant", strings.TrimPrefix(line, "llmgw   "))
			}
		}

		if len(s.dialog) == dialog+2 {
			return
		}
	} else {
		label := map[string]string{
			"deep": "/check --deep", "suggestions": "/fix --suggestions", "provider": "Credential step completed",
			"health": "Health key step completed", "code": "Gateway code submitted", "login": "Chat key submitted",
			"limits": "Review limits", "mapping": "Review grants",
		}[action]
		for _, card := range before.Cards {
			for _, button := range card.Actions {
				if button.Action == action {
					add("doctor", strings.TrimSpace(card.Title+"\n"+card.Text))
					label = button.Label
				}
			}
		}

		if label == "" {
			label = "/" + action
		}

		add("user", label)
	}

	added := s.log[len(before.Log):]
	for _, text := range added {
		add("doctor", text)
	}

	if s.status != "" && (len(added) == 0 || s.status != added[len(added)-1]) &&
		(s.status != before.Status || len(added) == 0) {
		add("doctor", s.status)
	}
}

// Only the local doctor may describe an interactive surface. Chat turns
// render as text; they cannot introduce a component or approve a repair.
type doctorCard struct {
	Component string         `json:"component"`
	Title     string         `json:"title"`
	Text      string         `json:"text,omitempty"`
	Preview   string         `json:"preview,omitempty"`
	Actions   []doctorButton `json:"actions,omitempty"`
}

type doctorButton struct {
	Action  string `json:"action"`
	Label   string `json:"label"`
	Primary bool   `json:"primary,omitempty"`
}

func (view webDoctorView) cards() []doctorCard {
	var cards []doctorCard
	if view.CanActivate {
		text := "No gateway is listening. Run one for checks and chat until doctor exits."
		if view.Alternate {
			text = "Gateway not verified. Use a free loopback port for checks and chat until doctor exits."
		}

		cards = append(cards, doctorCard{Component: "choices", Title: "Session gateway", Text: text,
			Actions: []doctorButton{{"temporary", "Start for this session", true}}})
	}

	if view.AdminKeyOption != "" {
		cards = append(cards, doctorCard{Component: "notice", Title: "Administrator key saved",
			Text: "Keep admin.key private. Restart the gateway and use this option for future commands:", Preview: view.AdminKeyOption})
	}

	if view.Kind == "" || view.Kind == "message" {
		return cards
	}

	card := doctorCard{Component: view.Kind, Title: view.Prompt, Preview: view.Preview}
	add := func(action, label string, primary bool) {
		card.Actions = append(card.Actions, doctorButton{action, label, primary})
	}
	switch view.Kind {
	case "confirm":
		card.Component, card.Title, card.Text = "choices", "Guided repair", view.Prompt
		if view.Gateway != "" {
			if view.Temporary {
				add("temporary", "Restart temporary gateway", true)
			} else if view.Gateway == "start" {
				add("serve", "Start via console", false)
				add("service", "Start service", false)
			} else {
				add("serve", "Restart gateway", true)
				add("service", "Restart service", false)
			}
		}

		accept, decline := "Yes", "No, skip"
		switch {
		case view.Control != "":
			accept, decline = "Confirm", "Back"
			if view.Control == "serve" {
				accept = "Enter code"
			}
		case view.Gateway == "start":
			accept = "Retry connection"
		case view.RetryHealth:
			accept = "Retry health checks"
		case view.Gateway != "":
			accept = "Choose health key"
		}

		add("no", decline, false)
		add("yes", accept, view.Gateway == "")
		add("cancel", "Stop review", false)
	case "health":
		card.Text = "Only for liveness and readiness checks. Never used for chat."
		if view.Generate != "" {
			card.Text += " " + view.Generate
			add("generate", "Generate temporary key", true)
		} else {
			card.Text += " Generation requires a listener vault with an unlock file."
		}
	case "provider":
		card.Text = "The value is written to the plaintext .env file only after you confirm."
	case "login":
		card.Text = "Only messages you send in chat go to the gateway. Inference may incur charges."
	}

	return append(cards, card)
}
