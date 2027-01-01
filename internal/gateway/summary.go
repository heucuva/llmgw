package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/compaction"
	"github.com/heucuva/llmgw/internal/documents"
)

const contextRef = "context"

var (
	summaryLabel  = defaultMessages.Planner.Compaction.SpecialistEscalation.SummaryLabel
	summaryMarker = defaultMessages.Planner.Compaction.SpecialistEscalation.SummaryMarker
)

type summaryExcerpt struct {
	ID     int    `json:"id"`
	Role   string `json:"role"`
	Runes  int    `json:"runes"`
	Offset int    `json:"offset,omitempty"`
	Text   string `json:"text"`
}

type contextRead struct {
	ID     int `json:"id"`
	Offset int `json:"offset"`
}

type contextEdit struct {
	First int    `json:"first"`
	Last  int    `json:"last,omitempty"`
	Text  string `json:"text"`
}

type contextBatch struct {
	Document string        `json:"document"`
	Edits    []contextEdit `json:"edits"`
	Read     *contextRead  `json:"read,omitempty"`
	Done     bool          `json:"done"`
}

type summarySource struct {
	data     json.RawMessage
	count    int
	first    int
	excerpts []summaryExcerpt
}

func (policy CompactionPolicy) summarySource(api string, body map[string]json.RawMessage, read *contextRead) summarySource {
	var excerpts []summaryExcerpt
	var available int64
	compaction.Policy(policy).RewriteInput(api, maps.Clone(body), func(role, text string) (string, bool) {
		if strings.TrimSpace(text) != "" {
			available += int64(len(text))
			excerpts = append(excerpts, summaryExcerpt{ID: len(excerpts) + 1, Role: role, Text: text, Runes: utf8.RuneCountInString(text)})
		}

		return text, true
	})
	if len(excerpts) == 0 || read == nil && available < int64(policy.MinSavingsBytes)+int64(len(policy.SpecialistEscalation.SummaryLabel)) {
		return summarySource{}
	}

	limit := int64(policy.SummaryInputBytes)
	source := summarySource{data: []byte{'['}, first: 1, excerpts: excerpts}
	if read != nil {
		if read.ID < 1 || read.ID > len(excerpts) || read.Offset < 0 || read.Offset >= excerpts[read.ID-1].Runes {
			return summarySource{}
		}

		source.first = read.ID
	}

	for index, excerpt := range excerpts[source.first-1:] {
		remaining := limit - int64(len(source.data)) - 1
		if index > 0 {
			remaining--
		}

		if remaining <= 0 {
			break
		}

		share := remaining / int64(len(excerpts)-excerpt.ID+1)
		if index == 0 && read != nil {
			share = remaining
			excerpt.Offset = read.Offset
			for range read.Offset {
				_, size := utf8.DecodeRuneInString(excerpt.Text)
				excerpt.Text = excerpt.Text[size:]
			}
		}

		sample := policy
		sample.ExcerptRunes = int(min(int64(policy.ExcerptRunes), max(int64(policy.InputMinExcerptRunes), share)))
		text := excerpt.Text
		var encoded []byte
		for {
			excerpt.Text = compaction.Policy(sample).Excerpt(text)
			if read != nil && index == 0 && excerpt.Runes-excerpt.Offset > sample.ExcerptRunes {
				excerpt.Text = string([]rune(text)[:sample.ExcerptRunes])
			}

			encoded = planJSON(excerpt)
			if int64(len(encoded)) <= share || sample.ExcerptRunes == policy.InputMinExcerptRunes {
				break
			}

			sample.ExcerptRunes = max(policy.InputMinExcerptRunes, sample.ExcerptRunes/2)
		}

		if int64(len(encoded)) > remaining {
			break
		}

		if index > 0 {
			source.data = append(source.data, ',')
		}

		source.data = append(source.data, encoded...)
		source.count++
	}

	source.data = append(source.data, ']')
	return source
}

func (source summarySource) parse(reply string, remaining int) (contextBatch, bool) {
	var batch contextBatch
	if codec.Decode([]byte(reply), &batch) != nil || batch.Document != contextRef || len(batch.Edits) > remaining || batch.Done == (batch.Read != nil) {
		return contextBatch{}, false
	}

	if batch.Read != nil && (batch.Read.ID < 1 || batch.Read.ID > len(source.excerpts) || batch.Read.Offset < 0 || batch.Read.Offset >= source.excerpts[batch.Read.ID-1].Runes) {
		return contextBatch{}, false
	}

	return batch, true
}

func (source summarySource) apply(policy CompactionPolicy, api string, body map[string]json.RawMessage, edits []contextEdit) int {
	specialist := policy.SpecialistEscalation
	replacements := make(map[int]string)
	for _, edit := range edits {
		if edit.Last == 0 {
			edit.Last = edit.First
		}

		text := strings.TrimSpace(edit.Text)
		if text == "" || edit.First < source.first || edit.Last < edit.First || edit.Last >= source.first+source.count {
			return 0
		}

		anchor := edit.First
		available := len(specialist.SummaryMarker) - len(specialist.SummaryLabel)
		for id := edit.First; id <= edit.Last; id++ {
			if _, overlap := replacements[id]; overlap {
				return 0
			}

			excerpt := source.excerpts[id-1]
			if excerpt.Role == "tool" {
				anchor = id
			}

			available += len(excerpt.Text) - len(specialist.SummaryMarker)
			replacements[id] = specialist.SummaryMarker
		}

		if available <= len(text) {
			return 0
		}

		replacements[anchor] = specialist.SummaryLabel + text
	}

	policy.MinSavingsBytes = 1
	var index int
	saved, _ := compaction.Policy(policy).RewriteInput(api, body, func(role, text string) (string, bool) {
		if strings.TrimSpace(text) == "" {
			return text, true
		}

		index++
		if replacement, ok := replacements[index]; ok {
			return replacement, true
		}

		return text, true
	})
	return saved
}

func (workers *pool) summaryRequirements(selected reservation, needs requirements, api string, body map[string]json.RawMessage) (requirements, error) {
	input := requirements{
		identity: needs.identity, username: needs.username, localOnly: needs.localOnly || needs.retry, contextRetry: needs.contextRetry,
		taskID: needs.taskID, loopKey: needs.loopKey, specialty: needs.specialty,
	}
	if input.taskID != [sha256.Size]byte{} {
		return input, nil
	}

	limits, err := workers.policy.classify.Decide(classifierFacts{requestFacts: selected.facts, Pass: "judge"})
	if err != nil {
		return input, err
	}

	task, _, err := workers.rules.inspectTask(api, body)
	if err != nil {
		return input, err
	}

	raw := body["messages"]
	if api == ResponsesAPI {
		raw = body["input"]
	}

	facts, _ := input.inspectEscalation(raw, task.user, limits)
	if !slices.ContainsFunc(task.turns, func(turn taskTurn) bool { return turn.role == "user" }) {
		input.taskID = input.scopedDigest(raw)
	}

	if workers.exceptional != nil && workers.exceptional.Strategy == specializationStrategy {
		facts.requestFacts, facts.Label = selected.facts, string(selected.work)
		input.specialty, err = workers.policy.specialty.Decide(facts)
	}

	return input, err
}

func readContext(file *documents.Scratch) (map[string]json.RawMessage, error) {
	data, err := file.Read()
	if err != nil {
		return nil, err
	}
	defer clear(data)

	var body map[string]json.RawMessage
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}

	return body, nil
}

func (gateway *router) summarize(ctx context.Context, selected reservation, needs requirements, api string, body map[string]json.RawMessage, policy CompactionPolicy, activity *requestLog) map[string]json.RawMessage {
	if len(gateway.workers.compactors) == 0 || gateway.documents == nil {
		return nil
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil
	}

	original := len(data)
	file, err := gateway.documents.NewScratch(needs.identity, data)
	clear(data)
	if err != nil {
		if activity.logger != nil {
			activity.printf("#%d context_compaction trigger=summary state=storage_failed", activity.id)
		}

		return nil
	}
	defer func() {
		if err := file.Close(); err != nil && activity.logger != nil {
			activity.printf("#%d context_compaction trigger=summary state=cleanup_failed", activity.id)
		}
	}()

	candidate, err := readContext(file)
	if err != nil {
		return nil
	}

	source := policy.summarySource(api, candidate, nil)
	if source.count == 0 || ctx.Err() != nil {
		return nil
	}

	specialist := policy.SpecialistEscalation
	needs.localOnly = needs.localOnly || *specialist.LocalOnly
	input, err := gateway.workers.summaryRequirements(selected, needs, api, body)
	if err != nil || ctx.Err() != nil {
		return nil
	}

	worker, release, err := gateway.workers.acquireCompactor(input)
	if err != nil {
		if activity.logger != nil {
			activity.printf("#%d context_compaction endpoint=%q trigger=summary state=unavailable",
				activity.id,
				selected.worker.Name)
		}

		return nil
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	viewID := rand.Text()
	defer gateway.working.Delete(viewID)
	var saved, edits int
	logState := func(state string, round int) {
		if activity.logger != nil {
			activity.printf("#%d context_compaction endpoint=%q specialist=%q pool=%q trigger=summary state=%s round=%d edits=%d source_bytes=%d saved_bytes=%d",
				activity.id,
				selected.worker.Name,
				worker.Name,
				worker.Pool,
				state,
				round,
				edits,
				len(source.data),
				saved)
		}
	}

	fresh := true
	for round := 1; round <= specialist.MaxEditRounds; {
		if ctx.Err() != nil || source.count == 0 {
			logState("failed", round)
			return nil
		}

		rounds := gateway.workers.compactorRounds(&worker, fresh, specialist.MaxEditRounds-round+1)
		if rounds == 0 {
			logState("unavailable", round)
			return nil
		}

		if gateway.readLoop.CacheView != cacheViewDisabled {
			gateway.working.Store(viewID, &workingDocument{
				info: documents.DocumentInfo{ID: viewID, Owner: needs.identity, Claimed: true, Accessed: time.Now(), Bytes: int64(original - saved)},
				plan: transcript[planTurn]{API: api, Rounds: round}, scratch: file,
			})
		}

		taskProgress(ctx).report(progressStage{Stage: "compacting", Pool: worker.Pool, Reason: "summary", Pass: round})
		logState("compacting", round)
		remaining := specialist.MaxEdits - edits
		batch, failure := gateway.editContext(ctx, worker, input, source, policy, remaining, rounds, activity)
		if failure == quotaCode {
			logState(failure, round)
			gateway.workers.coolQuota(worker.Name)
			release()
			if input.quotaRetry == nil {
				input.quotaRetry = &quotaRetry{rejected: make(map[string]bool)}
			}

			input.quotaRetry.rejected[worker.Name] = true
			worker, release, err = gateway.workers.acquireCompactor(input)
			if err != nil {
				return nil
			}

			fresh = true
			continue
		}

		if failure != "" {
			logState(failure, round)
			return nil
		}

		if len(batch.Edits) > 0 {
			if source.apply(policy, api, candidate, batch.Edits) == 0 {
				logState("invalid_edit", round)
				return nil
			}

			updated, err := json.Marshal(candidate)
			if err != nil || len(updated) >= original-saved || file.Replace(updated) != nil {
				clear(updated)
				logState("storage_failed", round)
				return nil
			}

			saved = original - len(updated)
			clear(updated)
			edits += len(batch.Edits)
		}

		candidate, err = readContext(file)
		if err != nil || ctx.Err() != nil {
			logState("failed", round)
			return nil
		}

		if batch.Done {
			if int64(saved) < int64(policy.MinSavingsBytes) {
				logState("insufficient_savings", round)
				return nil
			}

			logState("summarized", round)
			return candidate
		}

		if rounds == 1 || edits >= specialist.MaxEdits {
			logState("limit", round)
			return nil
		}

		source = policy.summarySource(api, candidate, batch.Read)
		fresh = false
		round++
	}

	return nil
}

func (gateway *router) editContext(ctx context.Context, worker Endpoint, input requirements, source summarySource, policy CompactionPolicy, remaining, rounds int, activity *requestLog) (contextBatch, string) {
	roundLimit := min(remaining, policy.SpecialistEscalation.MaxEditsPerRound)
	page := planJSON(map[string]any{
		"document": contextRef, "entries": source.data, "total_entries": len(source.excerpts),
		"edits_left": roundLimit, "total_edits_left": remaining, "rounds_left": rounds,
	})
	prompt := policy.SummaryPrompt + "\n" + policy.SpecialistEscalation.EditProtocol
	request := generationRequest{api: ChatAPI, body: map[string]json.RawMessage{
		"messages":              planJSON([]planTurn{textTurn("system", prompt), textTurn("user", string(page))}),
		"max_completion_tokens": planJSON(int(policy.SummaryMaxTokens)),
		"stream":                planJSON(false),
		"store":                 planJSON(false),
	}}
	if _, err := request.prepare(ctx, worker, worker.mappedEffort(""), nil); err != nil {
		if errors.Is(err, errInsufficientQuota) {
			return contextBatch{}, quotaCode
		}

		return contextBatch{}, "budget_failed"
	}

	specialist := reservation{worker: worker, compacting: true}
	turn, _, err := gateway.generateTurn(ctx, specialist, request, input, activity)
	if errors.Is(err, errInsufficientQuota) {
		return contextBatch{}, quotaCode
	}

	if err != nil || ctx.Err() != nil {
		return contextBatch{}, "failed"
	}

	batch, ok := source.parse(turnText(turn), roundLimit)
	if !ok {
		return contextBatch{}, "invalid_edit"
	}

	return batch, ""
}

func (activity *requestLog) summaryResult(worker Endpoint, input, status int) {
	if activity.logger == nil {
		return
	}

	state := "fit"
	if status == http.StatusRequestEntityTooLarge {
		state = "over_limit"
	} else if status != 0 {
		state = "failed"
	}

	activity.printf("#%d context_compaction endpoint=%q trigger=summary state=%s input=%d",
		activity.id,
		worker.Name,
		state,
		input)
}
