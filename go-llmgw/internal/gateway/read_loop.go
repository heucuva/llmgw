package gateway

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/heucuva/go-llmgw/internal/units"
)

const (
	defaultIdenticalReads   = 2
	defaultTotalReads       = 40
	defaultCorrections      = 1
	defaultMergeLines       = 400
	defaultPageLines        = 100
	defaultSequential       = 2
	defaultCacheRanges      = 64
	defaultCacheTTL         = units.Duration(5 * time.Minute)
	cacheViewPreview        = "preview"
	cacheViewMetadata       = "metadata"
	cacheViewDisabled       = "disabled"
	defaultCacheReject      = `(?i)^(?:<?(?:tool[ _-]?)?(?:error|failure|failed|denied|cancelled|canceled|aborted|truncated|enoent|eacces)\b|(?:permission|access) (?:is )?denied|(?:the )?file (?:not found|does not exist|is binary)|no such file|cannot (?:open|read|find)|unable to read|\{\s*"(?:error|isError|is_error)"\s*:)|(?:\[|<|\.{3}|\boutput |\bcontent |\bresult )\s*(?:truncated|omitted)\b`
	defaultPageMessage      = "You have already requested {limit} consecutive small ranges of this file. Stop paging. Use an available search tool to locate the relevant symbol, request one focused larger range if needed, or work from the evidence already returned."
	defaultFileGuidance     = "For text files prefer {reader} (filePath, startLine, endLine; inclusive, 1-based) over shell commands. Locate symbols with a declared search tool first when possible. Request one focused range of up to {lines} lines around the relevant code, not successive small pages. Batch independent reads when allowed. Reuse returned evidence."
	defaultRepeatMessage    = "This turn already attempted the same file read or search {limit} times."
	defaultTotalMessage     = "This turn reached {limit} file reads or searches without a recorded edit."
	defaultReadGuidance     = "Use the evidence already gathered to make the next requested edit, answer the user, or report the exact blocker."
	defaultReadStop         = "I stopped because I kept requesting file reads or searches without making progress. The blocked calls were not executed."
	defaultEditAttempts     = 1
	defaultCommandAttempts  = 1
	defaultActionHistory    = 256
	defaultBackgroundStarts = 1
	defaultCommandNotice    = "This command was already requested without an intervening edit. It was not run again. Use the earlier result or check the existing terminal instead of starting another copy."
	defaultBackgroundNotice = "The background launch limit for this user turn has been reached. No new job was started. Check the existing job; use a foreground command for a different one-shot build or test."
	defaultActionStop       = "I stopped after repeated or redundant tool requests. The blocked edits and commands were not executed. Check the previous results and any running terminals before continuing."
	defaultEditNotice       = "This edit repeats an earlier request or replaces text with itself. It was not executed. Check the current file and the previous result, then propose a different change or report the blocker."
	defaultEditFailure      = `(?i)^(?:<?(?:tool[ _-]?)?(?:error|failed|failure|denied|rejected|cancelled|canceled|aborted)\b|invalid (?:patch|context)|permission denied|access denied|could not (?:apply|find)|unable to (?:apply|find))|\+0\s+-0\b|\b(?:no (?:changes|edits)(?: were)? (?:made|applied|needed)|no changes\b|nothing (?:changed|to (?:change|replace))|patch failed|failed to (?:apply|replace)|old and new (?:strings?|text) are identical)\b`
)

type ReadLoopPolicy struct {
	Enabled              *bool          `json:"enabled,omitempty"`
	MaxIdentical         int            `json:"max_identical,omitempty"`
	MaxReads             int            `json:"max_reads,omitempty"`
	MaxCorrections       *int           `json:"max_corrections,omitempty"`
	ReadTools            []string       `json:"read_tools,omitempty"`
	ShellTools           []string       `json:"shell_tools,omitempty"`
	MaxIdenticalCommands *int           `json:"max_identical_commands,omitempty"`
	ActionHistory        int            `json:"action_history,omitempty"`
	MaxBackgroundStarts  *int           `json:"max_background_starts,omitempty"`
	CommandNotice        string         `json:"command_notice,omitempty"`
	BackgroundNotice     string         `json:"background_notice,omitempty"`
	ActionStopReply      string         `json:"action_stop_reply,omitempty"`
	PreferNative         *bool          `json:"prefer_native,omitempty"`
	CacheRanges          *int           `json:"cache_ranges,omitempty"`
	CacheTTL             units.Duration `json:"cache_ttl,omitempty"`
	CacheView            string         `json:"cache_view,omitempty"`
	CacheReject          string         `json:"cache_reject,omitempty"`
	cacheReject          *regexp.Regexp
	MaxMergeLines        int      `json:"max_merge_lines,omitempty"`
	MaxSequential        *int     `json:"max_sequential,omitempty"`
	PageLines            int      `json:"page_lines,omitempty"`
	PageMessage          string   `json:"page_message,omitempty"`
	FileGuidance         string   `json:"file_guidance,omitempty"`
	EditTools            []string `json:"edit_tools,omitempty"`
	MaxIdenticalEdits    *int     `json:"max_identical_edits,omitempty"`
	EditNotice           string   `json:"edit_notice,omitempty"`
	EditFailure          string   `json:"edit_failure,omitempty"`
	editFailure          *regexp.Regexp
	RepeatMessage        string `json:"repeat_message,omitempty"`
	TotalMessage         string `json:"total_message,omitempty"`
	Guidance             string `json:"guidance,omitempty"`
	StopReply            string `json:"stop_reply,omitempty"`
}

func (policy ReadLoopPolicy) withDefaults() ReadLoopPolicy {
	if policy.Enabled == nil {
		policy.Enabled = new(true)
	}

	if policy.MaxCorrections == nil {
		policy.MaxCorrections = new(defaultCorrections)
	}

	if policy.MaxIdenticalEdits == nil {
		policy.MaxIdenticalEdits = new(defaultEditAttempts)
	}

	if policy.MaxIdenticalCommands == nil {
		policy.MaxIdenticalCommands = new(defaultCommandAttempts)
	}

	if policy.MaxBackgroundStarts == nil {
		policy.MaxBackgroundStarts = new(defaultBackgroundStarts)
	}

	policy.ActionHistory = cmp.Or(policy.ActionHistory, defaultActionHistory)
	policy.CommandNotice = cmp.Or(policy.CommandNotice, defaultCommandNotice)
	policy.BackgroundNotice = cmp.Or(policy.BackgroundNotice, defaultBackgroundNotice)
	policy.ActionStopReply = cmp.Or(policy.ActionStopReply, defaultActionStop)
	policy.EditNotice = cmp.Or(policy.EditNotice, defaultEditNotice)
	policy.EditFailure = cmp.Or(policy.EditFailure, defaultEditFailure)
	policy.editFailure, _ = regexp.Compile(policy.EditFailure)

	if policy.PreferNative == nil {
		policy.PreferNative = new(true)
	}

	if policy.MaxSequential == nil {
		policy.MaxSequential = new(defaultSequential)
	}

	if policy.CacheRanges == nil {
		policy.CacheRanges = new(defaultCacheRanges)
	}

	policy.CacheTTL = cmp.Or(policy.CacheTTL, defaultCacheTTL)
	policy.CacheView = cmp.Or(policy.CacheView, cacheViewPreview)
	policy.CacheReject = cmp.Or(policy.CacheReject, defaultCacheReject)
	policy.cacheReject, _ = regexp.Compile(policy.CacheReject)

	if len(policy.ReadTools) == 0 {
		policy.ReadTools = []string{"read_file", "grep_search", "file_search", "read", "grep", "glob"}
	}

	if len(policy.ShellTools) == 0 {
		policy.ShellTools = []string{"run_in_terminal", "powershell", "shell_command", "exec_command", "terminal", "shell", "execute_command"}
	}

	if len(policy.EditTools) == 0 {
		policy.EditTools = []string{"apply_patch", "replace_string_in_file", "multi_replace_string_in_file", "create_file", "edit", "write"}
	}

	policy.MaxIdentical = cmp.Or(policy.MaxIdentical, defaultIdenticalReads)
	policy.MaxMergeLines = cmp.Or(policy.MaxMergeLines, defaultMergeLines)
	policy.PageLines = cmp.Or(policy.PageLines, defaultPageLines)
	policy.PageMessage = cmp.Or(policy.PageMessage, defaultPageMessage)
	policy.FileGuidance = cmp.Or(policy.FileGuidance, defaultFileGuidance)
	policy.MaxReads = cmp.Or(policy.MaxReads, defaultTotalReads)
	policy.RepeatMessage = cmp.Or(policy.RepeatMessage, defaultRepeatMessage)
	policy.TotalMessage = cmp.Or(policy.TotalMessage, defaultTotalMessage)
	policy.Guidance = cmp.Or(policy.Guidance, defaultReadGuidance)
	policy.StopReply = cmp.Or(policy.StopReply, defaultReadStop)
	return policy
}

func (policy ReadLoopPolicy) validate() error {
	policy = policy.withDefaults()
	if *policy.MaxIdenticalCommands < 0 || *policy.MaxBackgroundStarts < -1 {
		return errors.New("read_loop requires nonnegative max_identical_commands and max_background_starts of at least -1")
	}

	if policy.ActionHistory < max(1, *policy.MaxIdenticalCommands, *policy.MaxIdenticalEdits) {
		return errors.New("read_loop.action_history must be positive and cover both identical action limits")
	}

	if *policy.MaxIdenticalEdits < 0 || strings.TrimSpace(policy.EditNotice) == "" {
		return errors.New("read_loop requires nonnegative max_identical_edits and a nonblank edit_notice")
	}

	if policy.editFailure == nil || policy.editFailure.MatchString("") || strings.TrimSpace(policy.EditFailure) == "" {
		return errors.New("read_loop.edit_failure must be a valid nonblank pattern that does not match empty input")
	}

	if *policy.CacheRanges < 0 || policy.CacheTTL < 0 {
		return errors.New("read_loop cache_ranges and cache_ttl must be nonnegative")
	}

	switch policy.CacheView {
	case cacheViewPreview, cacheViewMetadata, cacheViewDisabled:
	default:
		return errors.New("read_loop.cache_view must be preview, metadata or disabled")
	}

	if policy.cacheReject == nil || policy.cacheReject.MatchString("") || strings.TrimSpace(policy.CacheReject) == "" {
		return errors.New("read_loop.cache_reject must be a valid nonblank pattern that does not match empty input")
	}

	if policy.MaxIdentical < 1 || policy.MaxReads < 1 || policy.MaxMergeLines < 1 || policy.PageLines < 1 || *policy.MaxCorrections < 0 || *policy.MaxSequential < 0 {
		return errors.New("read_loop limits must be positive and max_corrections and max_sequential nonnegative")
	}

	seen := make(map[string]bool)
	for _, tool := range slices.Concat(policy.ReadTools, policy.EditTools) {
		name := strings.ToLower(tool)
		if name == "" || strings.TrimSpace(name) != name || seen[name] {
			return errors.New("read_loop tool names must be nonblank, unique and disjoint")
		}

		seen[name] = true
	}

	for _, tool := range policy.ShellTools {
		if tool == "" || strings.TrimSpace(tool) != tool || matchesTool(policy.EditTools, tool) {
			return errors.New("read_loop shell_tools must be nonblank and distinct from edit tools")
		}
	}

	for _, message := range []string{policy.RepeatMessage, policy.TotalMessage, policy.Guidance, policy.StopReply, policy.FileGuidance, policy.PageMessage, policy.CommandNotice, policy.BackgroundNotice, policy.ActionStopReply} {
		if strings.TrimSpace(message) == "" {
			return errors.New("read_loop messages must be nonblank")
		}
	}

	return nil
}

type readWindow struct {
	Total            int            `json:"total,omitempty"`
	Seen             map[string]int `json:"seen,omitempty"`
	Edits            actionHistory  `json:"edits,omitempty"`
	Commands         actionHistory  `json:"commands,omitempty"`
	BackgroundStarts int            `json:"background_starts,omitempty"`
	Corrections      int            `json:"corrections,omitempty"`
	Paging           readSequence   `json:"paging,omitzero"`
}

func (policy ReadLoopPolicy) activeTools() []string {
	if policy.Enabled == nil || !*policy.Enabled {
		return nil
	}

	return policy.ReadTools
}

func matchesTool(names []string, name string) bool {
	return slices.ContainsFunc(names, func(tool string) bool { return strings.EqualFold(tool, name) })
}

func readFingerprint(call functionCall) string {
	decoder := json.NewDecoder(strings.NewReader(call.Function.Arguments))
	decoder.UseNumber()
	var args any
	if decoder.Decode(&args) != nil {
		args = call.Function.Arguments
	}

	sum := sha256.Sum256(planJSON([]any{strings.ToLower(call.Function.Name), args}))
	return hex.EncodeToString(sum[:])
}

func (window *readWindow) check(policy ReadLoopPolicy, call functionCall) string {
	return window.screen(policy, call, &window.Paging)
}

func (window *readWindow) screen(policy ReadLoopPolicy, call functionCall, paging *readSequence) string {
	if len(policy.activeTools()) == 0 {
		return ""
	}

	if matchesTool(policy.EditTools, call.Function.Name) {
		return window.checkEdit(policy, call)
	}

	span, shell := policy.shellRead(call)
	if shell {
		call.Function.Name, call.Function.Arguments = "read_file", string(planJSON(span))
	} else if matchesTool(policy.ShellTools, call.Function.Name) {
		return window.checkCommand(policy, call)
	} else if !matchesTool(policy.ReadTools, call.Function.Name) {
		return ""
	} else {
		span, _ = nativeSpan(call)
	}

	window.Total++
	if window.Total > policy.MaxReads {
		return policy.notice(true)
	}

	if window.Seen == nil {
		window.Seen = make(map[string]int)
	}

	key := readFingerprint(call)
	window.Seen[key]++
	if window.Seen[key] > policy.MaxIdentical {
		return policy.notice(false)
	}

	return paging.advance(policy, span)
}

func (policy ReadLoopPolicy) notice(total bool) string {
	message, limit := policy.RepeatMessage, policy.MaxIdentical
	if total {
		message, limit = policy.TotalMessage, policy.MaxReads
	}

	return strings.ReplaceAll(message, "{limit}", strconv.Itoa(limit)) + " " + policy.Guidance
}

func (window readWindow) exhausted(policy ReadLoopPolicy) bool {
	if window.Total >= policy.MaxReads {
		return true
	}

	for _, count := range window.Seen {
		if count >= policy.MaxIdentical {
			return true
		}
	}

	return false
}

func (policy ReadLoopPolicy) history(turns []planTurn) readWindow {
	var window readWindow
	if len(policy.activeTools()) == 0 {
		return window
	}

	start := len(turns)
	for start > 0 && turns[start-1].Role != "user" {
		start--
	}

	edits := make(map[string]bool)
	for _, turn := range turns[start:] {
		switch turn.Role {
		case "assistant":
			for _, call := range turn.ToolCalls {
				window.check(policy, call)
				if call.ID != "" && matchesTool(policy.EditTools, call.Function.Name) {
					edits[call.ID] = true
				}
			}

		case "tool":
			if edits[turn.ToolCallID] {
				window.editResult(policy, turn.Content)
				delete(edits, turn.ToolCallID)
			}
		}
	}

	return window
}

func (plan *planState) toolResult(pending pendingCall, output json.RawMessage) {
	messages := &plan.Messages
	if pending.Component != plannerCaller {
		messages = &plan.Components[pending.Component].Messages
	}

	*messages = append(*messages, planTurn{Role: "tool", ToolCallID: pending.Call.ID, Content: output})
	for _, id := range pending.Joined {
		turn := textTurn("tool", string(planJSON(map[string]string{"combined_with": pending.Call.ID, "arguments": pending.Call.Function.Arguments})))
		turn.ToolCallID = id
		*messages = append(*messages, turn)
	}
}

func (plan *planState) screenReads(policy ReadLoopPolicy, activity *requestLog) {
	now := time.Now()
	cacheable := plan.cacheBatch(policy, now)
	plan.Pending, _ = plan.reader.batch(policy, plan.Pending, activity)
	allowed := plan.Pending[:0]
	for _, pending := range plan.Pending {
		paging := &plan.Reads.Paging
		if pending.Component != plannerCaller {
			paging = &plan.Components[pending.Component].Paging
		}

		reason := plan.Reads.screen(policy, pending.Call, paging)
		if reason != "" {
			activity.denyTool(policy, pending.Call)
			plan.toolResult(pending, planJSON(reason))
			continue
		}

		if cacheable && pending.Component != plannerCaller && pending.Call.Function.Name == plan.reader.name {
			span, ok := plan.reader.span(policy, pending.Call)
			if ok && absoluteFile.MatchString(span.Path) && !strings.ContainsAny(span.Path, "\x00\r\n") {
				if output := plan.cachedFile(span, policy, now); output != nil {
					activity.readsCached++
					plan.toolResult(pending, output)
					continue
				}

				activity.readsMissed++
				pending.ReadAt = now
			}
		}

		allowed = append(allowed, pending)
	}

	plan.Pending = allowed
}
