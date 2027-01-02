package memory

import (
	"strings"
	"unicode"
)

// DoctorReference selects only shipped product information. It never reads
// a profile, diagnostic finding, conversation store or working directory.
func DoctorReference(question string) string {
	const maxQuestionBytes = 16 << 10
	if len(question) > maxQuestionBytes {
		question = question[:maxQuestionBytes]
	}

	words := make(map[string]bool)
	for word := range strings.FieldsFuncSeq(strings.ToLower(question), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		words[word] = true
	}
	has := func(terms string) bool {
		for term := range strings.FieldsSeq(terms) {
			if words[term] {
				return true
			}
		}
		return false
	}

	if !has("llmgw webchat livez readyz") && !(words["doctor"] && has("gateway check checks fix repair repairs chat findings")) {
		return ""
	}

	const overview = "llmgw is a local-first, OpenAI-compatible gateway for a pool of language models. " +
		"A classifier estimates the workload and the gateway routes it to an available, compatible worker. " +
		"Clients can keep one endpoint while the operator changes models, pools, limits and fallback rules. " +
		"It can combine local Ollama, LAN inference servers and hosted providers. Routing may send data off the machine."
	const quickstart = "Use llmgw setup for a guided profile, llmgw serve to run it, llmgw cli to chat, and llmgw doctor to check it. " +
		"Point OpenAI-compatible clients at the listener's /v1 base URL with model llmgw. See README.md and docs/clients.md."
	topics := [...]struct{ terms, text string }{
		{"doctor checks check deep fix repairs findings diagnostics", "llmgw doctor --web and --interactive offer reviewed repairs. /check --deep checks provider catalogs without inference. /fix reviews warnings; /fix --suggestions includes optional changes. A doctor-owned gateway stops when doctor ends. See docs/operations.md."},
		{"livez readyz health readiness liveness", "Authenticated /livez and /readyz probes need health:read. Doctor can generate a short-lived key for a dedicated health-only identity. A health key is not a chat key. See docs/operations.md."},
		{"memory memories recall notes knowledge", "Private memory uses an encrypted assistant vault. Active recall needs operator enablement, user permissions, eligible notes and per-turn consent. A user can pause recall. See docs/sessions.md."},
		{"webchat chat conversations sessions", "WebChat is an optional local browser client for saved conversations. Request a one-time code with llmgw webchat using the primary listener. In doctor, /chat opts into model messages, /help shows commands and /back leaves chat. See docs/clients.md."},
		{"access listener grants roles permissions keys admin vault", "Listener keys identify users. listener_access supports permissions, roles and groups. Superuser grants listener permissions, not administrator authentication or another owner's data. Provider credentials are separate. See docs/security.md."},
		{"routing route routes classifier models providers pools fallback", "Configure models and pools in the profile. Routing accounts for API and model capabilities, workload, availability and configured policy. The optional planner can delegate multi-step work. See docs/routing.md and docs/planning.md."},
		{"setup config configuration env install start serve", quickstart},
	}
	notes := []string{overview}
	const maxTopics = 2
	for _, topic := range topics {
		if has(topic.terms) {
			notes = append(notes, topic.text)
			if len(notes) == 1+maxTopics {
				break
			}
		}
	}
	if len(notes) == 1 {
		notes = append(notes, quickstart)
	}

	return strings.Join(notes, "\n")
}
