package memory

import (
	"strings"
	"time"
	"unicode"

	"github.com/heucuva/llmgw/internal/routing"
)

type NoteOrganization struct {
	Kind     string `json:"kind,omitempty"`
	Date     string `json:"date,omitempty"`
	Category string `json:"category,omitempty"`
	Agent    string `json:"agent,omitempty"`
}

func (fields NoteOrganization) ValidFilter() bool {
	if fields.Date != "" {
		if _, err := time.Parse(time.DateOnly, fields.Date); err != nil {
			return false
		}
	}

	const maxCategory = 128
	return (fields.Kind == "" || fields.Kind == "daily" || fields.Kind == "preference") &&
		(fields.Agent == "" || routing.Name.MatchString(fields.Agent)) && len(fields.Category) <= maxCategory &&
		strings.TrimSpace(fields.Category) == fields.Category && !strings.ContainsFunc(fields.Category, unicode.IsControl) &&
		!Sensitive(fields.Category)
}

func (fields NoteOrganization) Valid() bool {
	return fields.ValidFilter() && (fields.Kind == "daily") == (fields.Date != "")
}

func (filter NoteOrganization) Matches(fields NoteOrganization) bool {
	return (filter.Kind == "" || filter.Kind == fields.Kind) && (filter.Date == "" || filter.Date == fields.Date) &&
		(filter.Category == "" || strings.EqualFold(filter.Category, fields.Category)) && (filter.Agent == "" || filter.Agent == fields.Agent)
}
