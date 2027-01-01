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

	"github.com/heucuva/llmgw/internal/units"
)

const (
	defaultIdenticalReads   = 2
	defaultTotalReads       = 40
	defaultReadTTL          = units.Duration(5 * time.Minute)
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
	defaultEditAttempts     = 1
	defaultCommandAttempts  = 1
	defaultActionHistory    = 256
	defaultBackgroundStarts = 1
	defaultEditFailure      = `(?i)^(?:<?(?:tool[ _-]?)?(?:error|failed|failure|denied|rejected|cancelled|canceled|aborted)\b|invalid (?:patch|context)|permission denied|access denied|could not (?:apply|find)|unable to (?:apply|find))|\+0\s+-0\b|\b(?:no (?:changes|edits)(?: were)? (?:made|applied|needed)|no changes\b|nothing (?:changed|to (?:change|replace))|patch failed|failed to (?:apply|replace)|old and new (?:strings?|text) are identical)\b`
)

var (
	defaultReadGuidance = defaultMessages.ReadLoop.Guidance
	defaultReadStop     = defaultMessages.ReadLoop.StopReply
	defaultActionStop   = defaultMessages.ReadLoop.ActionStopReply
)

type WorkflowReadLimits struct {
	MaxIdentical   int            `json:"max_identical,omitempty"`
	MaxReads       int            `json:"max_reads,omitempty"`
	ReadTTL        units.Duration `json:"read_ttl,omitempty"`
	MaxCorrections *int           `json:"max_corrections,omitempty"`
	MaxSequential  *int           `json:"max_sequential,omitempty"`
	PageLines      int            `json:"page_lines,omitempty"`
}

func (limits WorkflowReadLimits) apply(policy ReadLoopPolicy) ReadLoopPolicy {
	policy.MaxIdentical = cmp.Or(limits.MaxIdentical, policy.MaxIdentical)
	policy.MaxReads = cmp.Or(limits.MaxReads, policy.MaxReads)
	policy.ReadTTL = cmp.Or(limits.ReadTTL, policy.ReadTTL)
	policy.MaxCorrections = cmp.Or(limits.MaxCorrections, policy.MaxCorrections)
	policy.MaxSequential = cmp.Or(limits.MaxSequential, policy.MaxSequential)
	policy.PageLines = cmp.Or(limits.PageLines, policy.PageLines)
	return policy
}

func (gateway *router) readPolicy(workflow string) ReadLoopPolicy {
	if gateway.registry != nil {
		if flow := gateway.registry.definitions[workflow]; flow != nil {
			return flow.ReadLoop.apply(gateway.readLoop)
		}
	}

	return gateway.readLoop
}

type ReadLoopPolicy struct {
	Enabled              *bool          `json:"enabled,omitempty"`
	MaxIdentical         int            `json:"max_identical,omitempty"`
	MaxReads             int            `json:"max_reads,omitempty"`
	ReadTTL              units.Duration `json:"read_ttl,omitempty"`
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
	policy.CommandNotice = cmp.Or(policy.CommandNotice, defaultMessages.ReadLoop.CommandNotice)
	policy.BackgroundNotice = cmp.Or(policy.BackgroundNotice, defaultMessages.ReadLoop.BackgroundNotice)
	policy.ActionStopReply = cmp.Or(policy.ActionStopReply, defaultActionStop)
	policy.EditNotice = cmp.Or(policy.EditNotice, defaultMessages.ReadLoop.EditNotice)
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
	policy.PageMessage = cmp.Or(policy.PageMessage, defaultMessages.ReadLoop.PageMessage)
	policy.FileGuidance = cmp.Or(policy.FileGuidance, defaultMessages.ReadLoop.FileGuidance)
	policy.MaxReads = cmp.Or(policy.MaxReads, defaultTotalReads)
	policy.ReadTTL = cmp.Or(policy.ReadTTL, defaultReadTTL)
	policy.RepeatMessage = cmp.Or(policy.RepeatMessage, defaultMessages.ReadLoop.RepeatMessage)
	policy.TotalMessage = cmp.Or(policy.TotalMessage, defaultMessages.ReadLoop.TotalMessage)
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

	if policy.ReadTTL < units.Duration(time.Second) || time.Duration(policy.ReadTTL)%time.Second != 0 {
		return errors.New("read_loop.read_ttl must be a positive whole number of seconds")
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

type callerReads struct {
	LastReadKey   string       `json:"last_read_key,omitempty"`
	Streak        int          `json:"streak,omitempty"`
	StreakBuckets readBuckets  `json:"streak_buckets,omitempty"`
	Paging        readSequence `json:"paging,omitzero"`
}

type readWindow struct {
	callerReads
	Total            int           `json:"total,omitempty"`
	Buckets          readBuckets   `json:"buckets,omitempty"`
	Edits            actionHistory `json:"edits,omitempty"`
	Commands         actionHistory `json:"commands,omitempty"`
	BackgroundStarts int           `json:"background_starts,omitempty"`
	Corrections      int           `json:"corrections,omitempty"`
}

type readBucket struct {
	Second int64 `json:"second"`
	Count  int   `json:"count"`
}

type readBuckets []readBucket

func (buckets *readBuckets) record(second int64) {
	last := len(*buckets) - 1
	if last < 0 || (*buckets)[last].Second < second {
		*buckets = append(*buckets, readBucket{Second: second})
		last++
	}

	(*buckets)[last].Count++
}

func (buckets *readBuckets) expire(cutoff, second int64, total *int) {
	if *total > 0 && len(*buckets) == 0 {
		*buckets = readBuckets{{Second: second, Count: *total}}
	}

	for len(*buckets) > 0 && (*buckets)[0].Second <= cutoff {
		*total -= (*buckets)[0].Count
		*buckets = (*buckets)[1:]
	}
}

func (window *readWindow) expire(policy ReadLoopPolicy, second int64, caller *callerReads) {
	cutoff := second - int64(time.Duration(policy.ReadTTL)/time.Second)
	window.Buckets.expire(cutoff, second, &window.Total)
	// Older handoffs stored one shared streak with no caller attribution.
	if len(caller.StreakBuckets) == 0 {
		caller.Streak = 0
	}

	caller.StreakBuckets.expire(cutoff, second, &caller.Streak)
	if caller.Streak == 0 {
		caller.LastReadKey = ""
	}

	paging := &caller.Paging
	paging.Buckets.expire(cutoff, second, &paging.Pages)
	if paging.Pages == 0 {
		*paging = readSequence{}
	}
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

type toolDenial struct {
	message string
	rule    string
	limit   int
	matches string
}

func (caller *callerReads) matchDetails(policy ReadLoopPolicy, tool string, span fileSpan) string {
	const maxTimes = 4
	var times []string
	for _, bucket := range caller.StreakBuckets {
		if len(times) == maxTimes {
			times = append(times, "(more omitted)")
			break
		}

		at := time.Unix(bucket.Second, 0).UTC().Format(time.RFC3339)
		if bucket.Count > 1 {
			at += " (x" + strconv.Itoa(bucket.Count) + ")"
		}

		times = append(times, at)
	}

	if span.Path != "" {
		tool += " (lines " + strconv.Itoa(span.Start) + "-" + strconv.Itoa(span.End) + ")"
	}

	ttl, _ := policy.ReadTTL.MarshalText()
	return strings.NewReplacer(
		"{tool}", tool,
		"{ttl}", string(ttl),
		"{times}", strings.Join(times, ", "),
	).Replace(defaultMessages.ReadMatches)
}

func (window *readWindow) check(policy ReadLoopPolicy, call functionCall) string {
	return window.screen(policy, call, &window.callerReads, time.Now().Unix()).message
}

func (window *readWindow) screen(policy ReadLoopPolicy, call functionCall, caller *callerReads, second int64) toolDenial {
	if len(policy.activeTools()) == 0 {
		return toolDenial{}
	}

	if matchesTool(policy.EditTools, call.Function.Name) {
		return toolDenial{message: window.checkEdit(policy, call)}
	}

	span, shell := policy.shellRead(call)
	if shell {
		call.Function.Name, call.Function.Arguments = "read_file", string(planJSON(span))
	} else if matchesTool(policy.ShellTools, call.Function.Name) {
		return toolDenial{message: window.checkCommand(policy, call)}
	} else if !matchesTool(policy.ReadTools, call.Function.Name) {
		return toolDenial{}
	} else {
		span, _ = nativeSpan(call)
	}

	window.expire(policy, second, caller)
	if window.Total >= policy.MaxReads {
		return toolDenial{message: policy.notice(true), rule: "max_reads", limit: policy.MaxReads}
	}

	key := readFingerprint(call)
	if key == caller.LastReadKey && caller.Streak >= policy.MaxIdentical {
		return toolDenial{
			message: policy.notice(false),
			rule:    "max_identical",
			limit:   policy.MaxIdentical,
			matches: caller.matchDetails(policy, call.Function.Name, span),
		}
	}

	if reason := caller.Paging.advance(policy, span, second); reason != "" {
		return toolDenial{message: reason, rule: "max_sequential", limit: *policy.MaxSequential}
	}

	if key != caller.LastReadKey {
		caller.LastReadKey = key
		caller.Streak = 0
		caller.StreakBuckets = nil
	}

	caller.Streak++
	caller.StreakBuckets.record(second)
	window.Total++
	window.Buckets.record(second)
	return toolDenial{}
}

func (policy ReadLoopPolicy) notice(total bool) string {
	message, limit := policy.RepeatMessage, policy.MaxIdentical
	if total {
		message, limit = policy.TotalMessage, policy.MaxReads
	}

	return strings.ReplaceAll(message, "{limit}", strconv.Itoa(limit)) + " " + policy.Guidance
}

func (window readWindow) exhausted(policy ReadLoopPolicy) bool {
	return window.Total >= policy.MaxReads || window.Streak >= policy.MaxIdentical
}

func (policy ReadLoopPolicy) history(replay readReplay) readWindow {
	var window readWindow
	if len(policy.activeTools()) == 0 {
		return window
	}

	edits := make(map[string]bool)
	for index, turn := range replay.turns {
		switch turn.Role {
		case "assistant":
			second := replay.now
			if index < len(replay.seconds) {
				second = replay.seconds[index]
			}

			for _, call := range turn.ToolCalls {
				// Workflow boundaries do not replenish edit or command allowances.
				if index < replay.first {
					if !matchesTool(policy.EditTools, call.Function.Name) && !matchesTool(policy.ShellTools, call.Function.Name) {
						continue
					}

					if _, read := policy.shellRead(call); read {
						continue
					}
				}

				window.screen(policy, call, &window.callerReads, second)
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

	window.expire(policy, replay.now, &window.callerReads)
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

func (plan *planState) resetWorkerReads() {
	for index := range plan.Components {
		plan.Components[index].callerReads = callerReads{}
	}
}

func (plan *planState) screenReads(policy ReadLoopPolicy, activity *requestLog) {
	now := time.Now()
	plan.Reads.expire(policy, now.Unix(), &plan.Reads.callerReads)
	cacheable := plan.cacheBatch(policy, now)
	plan.Pending, _ = plan.reader.batch(policy, plan.Pending, activity)
	allowed := plan.Pending[:0]
	for _, pending := range plan.Pending {
		if cacheable && pending.Call.Function.Name == plan.reader.name {
			span, ok := plan.reader.span(policy, pending.Call)
			if ok && absoluteFile.MatchString(span.Path) && !strings.ContainsAny(span.Path, "\x00\r\n") {
				if output := plan.cachedFile(span, policy, now); output != nil {
					activity.readsCached++
					plan.toolResult(pending, output)
					continue
				}

				pending.ReadAt = now
			}
		}

		caller := &plan.Reads.callerReads
		if pending.Component != plannerCaller {
			caller = &plan.Components[pending.Component].callerReads
		}

		if denial := plan.Reads.screen(policy, pending.Call, caller, now.Unix()); denial.message != "" {
			activity.denyTool(policy, pending.Call, denial)
			plan.toolResult(pending, planJSON(denial.message))
			continue
		}

		if !pending.ReadAt.IsZero() {
			activity.readsMissed++
		}

		allowed = append(allowed, pending)
	}

	plan.Pending = allowed
}
