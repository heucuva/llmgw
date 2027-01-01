package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
)

type fileSpan struct {
	Path  string `json:"filePath"`
	Start int    `json:"startLine"`
	End   int    `json:"endLine"`
}

type readSequence struct {
	File    string      `json:"file"`
	Start   int         `json:"start"`
	End     int         `json:"end"`
	Pages   int         `json:"pages"`
	Buckets readBuckets `json:"buckets,omitempty"`
}

func (policy ReadLoopPolicy) pageNotice() string {
	return strings.ReplaceAll(policy.PageMessage, "{limit}", strconv.Itoa(*policy.MaxSequential))
}

func (sequence *readSequence) advance(policy ReadLoopPolicy, span fileSpan, second int64) string {
	if *policy.MaxSequential == 0 || span.Path == "" || span.End-span.Start >= policy.PageLines {
		*sequence = readSequence{}
		return ""
	}

	digest := sha256.Sum256([]byte(span.Path))
	file := hex.EncodeToString(digest[:])
	if file == sequence.File && span.Start > sequence.Start && span.Start-1 <= sequence.End && span.End > sequence.End {
		if sequence.Pages >= *policy.MaxSequential {
			return policy.pageNotice()
		}
	} else {
		*sequence = readSequence{File: file}
	}

	sequence.Start, sequence.End = span.Start, span.End
	sequence.Pages++
	sequence.Buckets.record(second, "")
	return ""
}

func nativeSpan(call functionCall) (fileSpan, bool) {
	var span fileSpan
	if codec.Decode([]byte(call.Function.Arguments), &span) != nil || span.Path == "" || span.Start < 1 || span.End < span.Start {
		return fileSpan{}, false
	}

	return span, true
}

var contentSlice = regexp.MustCompile(`(?i)^[ \t]*Get-Content[ \t]+(?:(?:-LiteralPath|-Path)[ \t]+)?(?:"([^"\r\n]+)"|'([^'\r\n]+)')[ \t]*\|[ \t]*Select(?:-Object)?[ \t]+(?:-Skip[ \t]+([0-9]+)[ \t]+)?-First[ \t]+([0-9]+)[ \t]*$`)
var absoluteFile = regexp.MustCompile(`^(?:[a-zA-Z]:[\\/]|\\\\[^\\/]+[\\/][^\\/]+[\\/]|/)[^:]+$`)

func (policy ReadLoopPolicy) shellRead(call functionCall) (fileSpan, bool) {
	if !matchesTool(policy.ShellTools, call.Function.Name) {
		return fileSpan{}, false
	}

	var args struct {
		Command, Cmd, Mode             string
		Goal, Explanation, Description string
		Timeout                        json.RawMessage
		IsBackground                   bool
	}
	if codec.Decode([]byte(call.Function.Arguments), &args) != nil || args.IsBackground || args.Mode != "" && args.Mode != "sync" {
		return fileSpan{}, false
	}

	if (args.Command == "") == (args.Cmd == "") {
		return fileSpan{}, false
	}

	command := args.Command
	if command == "" {
		command = args.Cmd
	}

	match := contentSlice.FindStringSubmatch(command)
	if match == nil {
		return fileSpan{}, false
	}

	path := match[1] + match[2]
	if !absoluteFile.MatchString(path) || strings.ContainsAny(path, "$`*?[]\x00\u2018\u2019\u201c\u201d") {
		return fileSpan{}, false
	}

	skip, err := strconv.Atoi("0" + match[3])
	count, countErr := strconv.Atoi(match[4])
	if err != nil || countErr != nil || count <= 0 || skip > math.MaxInt-count {
		return fileSpan{}, false
	}

	return fileSpan{Path: path, Start: skip + 1, End: skip + count}, true
}

type fileReader struct {
	name     string
	shells   []string
	hint     string
	maxStart int
	maxEnd   int
}

func readerSchema(spec functionSpec) (fileReader, bool) {
	var schema struct {
		Schema               string `json:"$schema"`
		Title                string
		Type                 string
		Description          string
		Properties           map[string]json.RawMessage
		Required             []string
		AdditionalProperties bool
	}
	if codec.Decode(spec.Parameters, &schema) != nil || schema.Type != "object" {
		return fileReader{}, false
	}

	for _, key := range schema.Required {
		if key != "filePath" && key != "startLine" && key != "endLine" {
			return fileReader{}, false
		}
	}

	var path struct{ Type, Title, Description string }
	if codec.Decode(schema.Properties["filePath"], &path) != nil || path.Type != "string" {
		return fileReader{}, false
	}

	limit := func(key string) int {
		var lines struct {
			Type, Title, Description string
			Minimum, Maximum         *int
		}
		if codec.Decode(schema.Properties[key], &lines) != nil || lines.Type != "integer" && lines.Type != "number" || lines.Minimum != nil && *lines.Minimum > 1 {
			return 0
		}

		if lines.Maximum != nil {
			return *lines.Maximum
		}

		return math.MaxInt
	}

	reader := fileReader{name: spec.Name, maxStart: limit("startLine"), maxEnd: limit("endLine")}
	return reader, reader.maxStart > 0 && reader.maxEnd > 0
}

func (policy ReadLoopPolicy) reader(tools []planTool, choice json.RawMessage) fileReader {
	if len(policy.activeTools()) == 0 || !*policy.PreferNative {
		return fileReader{}
	}

	switch string(choice) {
	case "", `"auto"`, `"required"`:
	default:
		return fileReader{}
	}

	var reader fileReader
	for _, tool := range tools {
		if !matchesTool(policy.ReadTools, tool.Function.Name) {
			continue
		}

		if candidate, ok := readerSchema(tool.Function); ok {
			reader = candidate
			break
		}
	}

	if reader.name != "" {
		reader.hint = strings.NewReplacer("{reader}", reader.name, "{lines}", strconv.Itoa(policy.MaxMergeLines)).Replace(policy.FileGuidance)
		for _, tool := range tools {
			if matchesTool(policy.ShellTools, tool.Function.Name) {
				reader.shells = append(reader.shells, tool.Function.Name)
			}
		}
	}

	return reader
}

func (reader fileReader) span(policy ReadLoopPolicy, call functionCall) (fileSpan, bool) {
	if reader.name == "" || call.Type != "function" || call.ID == "" {
		return fileSpan{}, false
	}

	var span fileSpan
	var ok bool
	switch {
	case call.Function.Name == reader.name:
		span, ok = nativeSpan(call)

	case slices.Contains(reader.shells, call.Function.Name):
		span, ok = policy.shellRead(call)

	default:
		return fileSpan{}, false
	}

	return span, ok && span.Start <= reader.maxStart && span.End <= reader.maxEnd && span.End-span.Start < policy.MaxMergeLines
}

func (reader fileReader) batch(policy ReadLoopPolicy, calls []pendingCall, activity *requestLog) ([]pendingCall, bool) {
	if reader.name == "" {
		return calls, false
	}

	var previous fileSpan
	var changed bool
	result := calls[:0]
	for _, pending := range calls {
		call := &pending.Call
		span, ok := reader.span(policy, *call)
		if !ok {
			previous = fileSpan{}
			result = append(result, pending)
			continue
		}

		if call.Function.Name != reader.name {
			call.Function.Name, call.Function.Arguments = reader.name, string(planJSON(span))
			activity.readsNative++
			changed = true
		}

		start, end := min(previous.Start, span.Start), max(previous.End, span.End)
		if previous.Path == span.Path && result[len(result)-1].Component == pending.Component && result[len(result)-1].coveredBy == pending.coveredBy &&
			span.Start-1 <= previous.End && previous.Start-1 <= span.End && end-start < policy.MaxMergeLines {
			previous.Start, previous.End = start, end
			last := &result[len(result)-1]
			last.Call.Function.Arguments = string(planJSON(previous))
			last.Joined = append(last.Joined, call.ID)
			activity.readsMerged++
			changed = true
			continue
		}

		previous = span
		result = append(result, pending)
	}

	return result, changed
}
