package memory

import (
	"regexp"
	"strings"
)

// Reject whole entries: replacing just the matching value could leave fragments
// in quotes, history, embeddings or subsequent automatic capture.
var credentialPattern = regexp.MustCompile(`(?i)(-----BEGIN [^-\n]*PRIVATE KEY|bearer\s+[a-z0-9._~+/=-]{6,}|basic\s+[a-z0-9+/]{12,}={0,2}|` +
	`(?:password|passwd|passphrase|api[_ -]?key|authorization|token|secret|cookie|credential)["']?\s*(?:[:=]|\bis\b)\s*\S|` +
	`llmgw_[a-z0-9_-]{6,}|sk-[a-z0-9_-]{8,}|gh[pousr]_[a-z0-9_]{8,}|github_pat_|AKIA[A-Z0-9]{16}|` +
	`eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+|://[^/\s:@]+:[^/\s@]+@)`)

func Sensitive(text string) bool {
	return strings.ContainsRune(text, 0) || credentialPattern.MatchString(text)
}
