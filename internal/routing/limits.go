package routing

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/units"
)

const SampleSeparator = "\n...\n"

type Limits struct {
	Timeout          units.Duration `json:"timeout"`
	SampleRunes      units.Count    `json:"sample_runes"`
	SampleSeparator  string         `json:"sample_separator,omitempty"`
	Temperature      float64        `json:"temperature"`
	MaxTokens        units.Count    `json:"max_tokens"`
	MaxResponseBytes units.ByteSize `json:"max_response_bytes"`
	WatchNPU         *bool          `json:"watch_npu,omitempty"`
	NPURetries       *int           `json:"npu_retries,omitempty"`
	EffortOrder      []string       `json:"effort_order,omitempty"`
}

func (limits Limits) Validate() error {
	if limits.Timeout <= 0 {
		return errors.New("expected a positive timeout")
	}

	if int(limits.SampleRunes) < utf8.RuneCountInString(cmp.Or(limits.SampleSeparator, SampleSeparator))+2 {
		return errors.New("sample_runes must fit both ends of the sample")
	}

	if math.IsNaN(limits.Temperature) || limits.Temperature < 0 || limits.Temperature > 2 {
		return errors.New("temperature must be between 0 and 2")
	}

	if limits.MaxTokens <= 0 || limits.MaxResponseBytes <= 0 {
		return errors.New("expected positive max_tokens and max_response_bytes")
	}

	if limits.MaxResponseBytes >= math.MaxInt {
		return errors.New("max_response_bytes is too large")
	}

	if limits.NPURetries != nil && *limits.NPURetries < 0 {
		return errors.New("npu_retries cannot be negative")
	}

	for index, effort := range limits.EffortOrder {
		if !ValidEffort(effort) || slices.Contains(limits.EffortOrder[:index], effort) {
			return fmt.Errorf("invalid or duplicate effort %q", effort)
		}
	}

	return nil
}

func (limits Limits) Sample(text string) string {
	limit := int(limits.SampleRunes)
	if len(text) <= limit || (len(text) <= limit*utf8.UTFMax && utf8.RuneCountInString(text) <= limit) {
		return text
	}

	separator := limits.SampleSeparator
	if separator == "" {
		separator = SampleSeparator
	}

	available := limit - utf8.RuneCountInString(separator)
	head := available / 2
	tail := available - head
	begin, end := 0, len(text)
	for range head {
		_, size := utf8.DecodeRuneInString(text[begin:])
		begin += size
	}

	for range tail {
		_, size := utf8.DecodeLastRuneInString(text[:end])
		end -= size
	}

	return text[:begin] + separator + text[end:]
}

func ValidEffort(effort string) bool {
	switch effort {
	case "none", "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	}

	return false
}
