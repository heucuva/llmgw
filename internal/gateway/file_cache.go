package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/units"
	cuckoo "github.com/panmari/cuckoofilter"
)

type fileCache struct {
	Reader  string        `json:"reader"`
	Entries []cachedRange `json:"entries,omitempty"`
	filter  *cuckoo.Filter
}

type cachedRange struct {
	Span    fileSpan  `json:"span"`
	Fetched time.Time `json:"fetched"`
	Source  int       `json:"source"`
	Turn    int       `json:"turn"`
}

func (plan *planState) prepareFiles(policy ReadLoopPolicy, owner string) {
	choice := string(plan.Options["tool_choice"])
	if owner == "" || plan.reader.name == "" || *policy.CacheRanges == 0 || choice != "" && choice != `"auto"` {
		plan.Files = fileCache{}
		return
	}

	for _, tool := range plan.Tools {
		if tool.Function.Name == plan.reader.name {
			digest := sha256.Sum256(planJSON([]any{tool.Function, policy.CacheReject}))
			key := hex.EncodeToString(digest[:])
			if plan.Files.Reader != key {
				plan.Files = fileCache{Reader: key}
			}

			plan.Files.trim(policy, time.Now())
			return
		}
	}

	plan.Files = fileCache{}
}

func (plan *planState) cacheBatch(policy ReadLoopPolicy, now time.Time) bool {
	if plan.Files.Reader == "" {
		return false
	}

	for index, pending := range plan.Pending {
		if span, ok := plan.reader.span(policy, pending.Call); ok {
			plan.Pending[index].coveredBy = plan.Files.covering(span, policy, now) + 1
			continue
		}

		name := pending.Call.Function.Name
		if name == plan.reader.name || !matchesTool(policy.ReadTools, name) || matchesTool(policy.ShellTools, name) {
			plan.Files = fileCache{}
			return false
		}
	}

	return true
}

func (plan *planState) returnedFile(pending pendingCall, policy ReadLoopPolicy) {
	if pending.ReadAt.IsZero() || plan.Files.Reader == "" {
		return
	}

	span, ok := nativeSpan(pending.Call)
	if !ok {
		return
	}

	source, turns := plannerCaller, len(plan.Messages)
	if pending.Component != plannerCaller {
		source = len(plan.Completed) + pending.Component
		turns = len(plan.Components[pending.Component].Messages)
	}

	entry := cachedRange{Span: span, Fetched: pending.ReadAt, Source: source, Turn: turns - len(pending.Joined) - 1}
	plan.rememberFile(entry, policy, time.Now())
}

func (cache *fileCache) trim(policy ReadLoopPolicy, now time.Time) {
	count := len(cache.Entries)
	cache.Entries = slices.DeleteFunc(cache.Entries, func(entry cachedRange) bool {
		return !freshRead(entry.Fetched, now, policy.CacheTTL)
	})
	if len(cache.Entries) > *policy.CacheRanges {
		cache.Entries = cache.Entries[len(cache.Entries)-*policy.CacheRanges:]
	}

	if len(cache.Entries) != count {
		cache.filter = nil
	}
}

func freshRead(fetched, now time.Time, ttl units.Duration) bool {
	return !fetched.IsZero() && !now.Before(fetched) && now.Sub(fetched) < time.Duration(ttl)
}

func (cache *fileCache) possible(path string) bool {
	if len(cache.Entries) == 0 {
		return false
	}

	if cache.filter == nil {
		filter := cuckoo.NewFilter(uint(len(cache.Entries)))
		for _, entry := range cache.Entries {
			key := []byte(entry.Span.Path)
			if !filter.Lookup(key) && !filter.Insert(key) {
				return true
			}
		}

		cache.filter = filter
	}

	return cache.filter.Lookup([]byte(path))
}

func (plan *planState) fileResult(entry cachedRange) json.RawMessage {
	if entry.Source < plannerCaller || entry.Turn < 0 {
		return nil
	}

	var messages []planTurn
	switch {
	case entry.Source == plannerCaller:
		messages = plan.Messages
	case entry.Source < len(plan.Completed):
		messages = plan.Completed[entry.Source].Messages
	default:
		index := entry.Source - len(plan.Completed)
		if index >= len(plan.Components) {
			return nil
		}

		messages = plan.Components[index].Messages
	}

	if entry.Turn >= len(messages) || messages[entry.Turn].Role != "tool" {
		return nil
	}

	return messages[entry.Turn].Content
}

func fileText(output json.RawMessage) (string, bool) {
	var text string
	if json.Unmarshal(output, &text) != nil {
		var parts []struct{ Type, Text string }
		if codec.Decode(output, &parts) != nil || len(parts) != 1 || parts[0].Type != "text" {
			return "", false
		}

		text = parts[0].Text
	}

	return text, strings.TrimSpace(text) != "" && !strings.ContainsRune(text, '\x00')
}

func (plan *planState) rememberFile(entry cachedRange, policy ReadLoopPolicy, now time.Time) {
	cache := &plan.Files
	text, ok := fileText(plan.fileResult(entry))
	valid := ok && strings.Count(strings.TrimSuffix(text, "\n"), "\n") == entry.Span.End-entry.Span.Start &&
		!policy.cacheReject.MatchString(strings.TrimSpace(text)) && freshRead(entry.Fetched, now, policy.CacheTTL)
	cache.Entries = slices.DeleteFunc(cache.Entries, func(old cachedRange) bool {
		return old.Span.Path == entry.Span.Path && (!valid || old.Span.Start <= entry.Span.End && entry.Span.Start <= old.Span.End)
	})
	cache.filter = nil
	if !valid {
		return
	}

	cache.Entries = append(cache.Entries, entry)
	cache.trim(policy, now)
}

func (cache *fileCache) covering(span fileSpan, policy ReadLoopPolicy, now time.Time) int {
	if !cache.possible(span.Path) {
		return -1
	}

	for index := len(cache.Entries) - 1; index >= 0; index-- {
		entry := cache.Entries[index]
		if entry.Span.Path == span.Path && entry.Span.Start <= span.Start && entry.Span.End >= span.End && freshRead(entry.Fetched, now, policy.CacheTTL) {
			return index
		}
	}

	return -1
}

func (plan *planState) cachedFile(span fileSpan, policy ReadLoopPolicy, now time.Time) json.RawMessage {
	cache := &plan.Files
	index := cache.covering(span, policy, now)
	if index < 0 {
		return nil
	}

	entry := cache.Entries[index]
	output := plan.fileResult(entry)
	if output == nil {
		return nil
	}

	if entry.Span != span {
		text, ok := fileText(output)
		lines := strings.SplitAfter(text, "\n")
		if !ok || span.End-entry.Span.Start >= len(lines) {
			return nil
		}

		output = planJSON(strings.Join(lines[span.Start-entry.Span.Start:span.End-entry.Span.Start+1], ""))
	}

	copy(cache.Entries[index:], cache.Entries[index+1:])
	cache.Entries[len(cache.Entries)-1] = entry
	return output
}
