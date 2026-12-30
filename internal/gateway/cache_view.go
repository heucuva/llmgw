package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/documents"
)

var errCacheViewDisabled = errors.New("cache access restricted by read_loop.cache_view")

const documentPrefix = "doc-"

type CacheNamespace struct {
	Namespace   string          `json:"namespace"`
	Username    string          `json:"username"`
	Key         string          `json:"key"`
	Documents   int             `json:"documents"`
	Checkpoints int             `json:"checkpoints"`
	Bytes       int64           `json:"bytes"`
	Items       []CacheDocument `json:"items"`
	Ranges      []CacheRange    `json:"ranges"`
}

type CacheDocument struct {
	Label      string    `json:"label"`
	Details    bool      `json:"details"`
	Live       bool      `json:"live,omitempty"`
	State      string    `json:"state"`
	Checkpoint bool      `json:"checkpoint"`
	Bytes      int64     `json:"bytes"`
	Accessed   time.Time `json:"accessed"`
	Expires    time.Time `json:"expires,omitzero"`
	Ranges     int       `json:"ranges"`
}

func cacheLabel(kind, id string) string {
	const labelBytes = 12
	digest := sha256.Sum256([]byte("llmgw/cache-" + kind + "/" + id))
	return hex.EncodeToString(digest[:labelBytes])
}

func describeDocument(item documents.DocumentInfo, preview bool) CacheDocument {
	state := "stored"
	switch {
	case item.Consumed:
		state = "consumed"
	case item.Claimed:
		state = "in use"
	case item.Checkpoint:
		state = "resumable"
	}

	return CacheDocument{
		Label:      documentPrefix + cacheLabel("document", item.ID),
		Details:    preview,
		State:      state,
		Checkpoint: item.Checkpoint,
		Bytes:      item.Bytes,
		Accessed:   item.Accessed,
		Expires:    item.Expires,
	}
}

type DocumentSummary struct {
	Kind              string `json:"kind"`
	API               string `json:"api"`
	Rounds            int    `json:"rounds"`
	Messages          int    `json:"messages"`
	ComponentMessages int    `json:"component_messages"`
	Components        int    `json:"components"`
	Completed         int    `json:"completed"`
	Pending           int    `json:"pending"`
	Lookups           int    `json:"lookups"`
}

type transcriptPart[Message any] struct {
	Title    string
	Source   *assignmentRef
	Retry    *assignmentRef
	Messages []Message
}

type transcript[Message any] struct {
	API        string
	Rounds     int
	Lookups    int
	Goal       string
	Messages   []Message
	Completed  []transcriptPart[Message]
	Components []transcriptPart[Message]
	Pending    []pendingCall
}

type workingDocument struct {
	info    documents.DocumentInfo
	plan    transcript[planTurn]
	scratch *documents.Scratch
}

func (gateway *router) previewPlan(owner string, plan *planState) {
	if plan.previewID == "" {
		return
	}

	view := &workingDocument{info: documents.DocumentInfo{ID: plan.previewID, Owner: owner, Claimed: true, Accessed: time.Now()}}
	if gateway.readLoop.CacheView == cacheViewPreview {
		parts := func(group []component) []transcriptPart[planTurn] {
			result := make([]transcriptPart[planTurn], len(group))
			for index, part := range group {
				result[index] = transcriptPart[planTurn]{Title: part.Title, Source: part.Source, Retry: part.Retry, Messages: slices.Clone(part.Messages)}
			}

			return result
		}

		view.plan = transcript[planTurn]{
			API: plan.API, Rounds: plan.Rounds, Lookups: plan.Lookups, Goal: plan.Goal,
			Messages: slices.Clone(plan.Messages), Pending: slices.Clone(plan.Pending),
			Completed: parts(plan.Completed), Components: parts(plan.Components),
		}
	}

	gateway.working.Store(plan.previewID, view)
}

func documentSummary(cache *documents.Cache, item documents.DocumentInfo) (DocumentSummary, error) {
	var plan transcript[struct{}]
	if err := cache.Describe(item, &plan); err != nil {
		return DocumentSummary{}, err
	}

	kind := "Snapshot"
	if item.Checkpoint {
		kind = "Checkpoint"
	} else if len(plan.Pending) > 0 {
		kind = "Tool handoff"
	}

	return plan.summary(kind), nil
}

func (plan transcript[Message]) summary(kind string) DocumentSummary {
	summary := DocumentSummary{
		Kind:       kind,
		API:        plan.API,
		Rounds:     plan.Rounds,
		Lookups:    plan.Lookups,
		Messages:   len(plan.Messages),
		Components: len(plan.Components) + len(plan.Completed),
		Completed:  len(plan.Completed),
		Pending:    len(plan.Pending),
	}

	for _, parts := range [][]transcriptPart[Message]{plan.Completed, plan.Components} {
		for _, part := range parts {
			summary.ComponentMessages += len(part.Messages)
		}
	}

	return summary
}

type DocumentContents struct {
	Text string `json:"text"`
}

func documentContents(cache *documents.Cache, item documents.DocumentInfo) (DocumentContents, error) {
	var plan transcript[planTurn]
	if err := cache.Describe(item, &plan); err != nil {
		return DocumentContents{}, err
	}

	return renderTranscript(plan), nil
}

func renderTranscript(plan transcript[planTurn]) DocumentContents {
	var text strings.Builder
	writeCall := func(kind string, call functionCall) {
		fmt.Fprintf(&text, "\n[%s: %s]\n", kind, call.Function.Name)
		if call.Function.Name != "llmgw_read" {
			fmt.Fprintln(&text, call.Function.Arguments)
		}
	}
	writeTurns := func(turns []planTurn, planner bool) {
		lookups := make(map[string]bool)
		for turnIndex, turn := range turns {
			if turn.Role == "tool" && lookups[turn.ToolCallID] {
				text.WriteString("\n[Internal document lookup result omitted]\n")
				continue
			}

			fmt.Fprintf(&text, "\n[%s]\n", turn.Role)
			if len(turn.Content) > 0 {
				fmt.Fprintln(&text, turnText(turn))
			}

			for index, call := range turn.ToolCalls {
				if call.Function.Name == "llmgw_read" || call.Function.Name == "llmgw_search" {
					lookups[call.ID] = true
				}

				if planner && call.Function.Name == "llmgw_delegate" {
					fmt.Fprintf(&text, "\n[Assignment: %s]\n", assignmentRef{Turn: turnIndex, Call: index})
				}

				writeCall("Tool call", call)
			}
		}
	}

	if plan.Goal != "" {
		fmt.Fprintf(&text, "Goal\n%s\n\n", plan.Goal)
	}

	text.WriteString("Planner\n")
	writeTurns(plan.Messages, true)
	for _, group := range [][]transcriptPart[planTurn]{plan.Completed, plan.Components} {
		for _, part := range group {
			fmt.Fprintf(&text, "\nComponent: %s\n", part.Title)
			if part.Source != nil {
				fmt.Fprintf(&text, "Assignment: %s\n", part.Source)
			}

			if part.Retry != nil {
				fmt.Fprintf(&text, "Retry: %s\n", part.Retry)
			}

			writeTurns(part.Messages, false)
		}
	}

	for _, pending := range plan.Pending {
		writeCall("Pending", pending.Call)
	}

	return DocumentContents{Text: text.String()}
}

type CacheRange struct {
	documents.FileRange
	Document string    `json:"document"`
	Ref      string    `json:"ref,omitempty"`
	Expires  time.Time `json:"expires"`
}

type CachePreview struct {
	CacheRange
	Text string `json:"text"`
}

func indexRanges(data []byte) ([]documents.FileRange, error) {
	var plan planState
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, err
	}

	ranges := make([]documents.FileRange, len(plan.Files.Entries))
	for index, entry := range plan.Files.Entries {
		text, ok := fileText(plan.fileResult(entry))
		if !ok || entry.Span.Start < 1 || entry.Span.End < entry.Span.Start || strings.Count(strings.TrimSuffix(text, "\n"), "\n") != entry.Span.End-entry.Span.Start {
			continue
		}

		ranges[index] = documents.FileRange{
			Path: entry.Span.Path, Start: entry.Span.Start, End: entry.Span.End, Fetched: entry.Fetched,
			Bytes: len(text), Saved: plan.Checkpoint || len(plan.Pending) == 0,
		}
	}

	return ranges, nil
}

func fileRef(id string, index int) string {
	digest := sha256.Sum256([]byte("llmgw/cache-range/" + id + "/" + strconv.Itoa(index)))
	return hex.EncodeToString(digest[:])
}

func previewRange(cache *documents.Cache, item documents.DocumentInfo, index int, file CacheRange, policy ReadLoopPolicy) (CachePreview, error) {
	data, err := cache.Inspect(item)
	if err != nil {
		return CachePreview{}, err
	}
	defer clear(data)

	var plan planState
	if json.Unmarshal(data, &plan) != nil || index >= len(plan.Files.Entries) {
		return CachePreview{}, documents.ErrMissing
	}

	text, ok := fileText(plan.fileResult(plan.Files.Entries[index]))
	if !ok || !time.Now().Before(file.Expires) || policy.cacheReject.MatchString(strings.TrimSpace(text)) {
		return CachePreview{}, documents.ErrMissing
	}

	return CachePreview{CacheRange: file, Text: text}, nil
}

func (handler *Handler) cacheView(ctx context.Context, owner apikey.Entry, ref string, contents bool) (any, error) {
	handler.mu.Lock()
	gateway := handler.router
	cache, policy, keys := handler.documents, gateway.readLoop, gateway.options.Keys
	handler.mu.Unlock()

	if policy.CacheView == cacheViewDisabled || ref != "" && policy.CacheView != cacheViewPreview {
		return nil, errCacheViewDisabled
	}

	owners := map[string]apikey.Entry{owner.ID: owner}
	if owner.ID == "" && keys != nil && ref == "" {
		entries, err := keys.List()
		if err != nil {
			return nil, err
		}

		for _, entry := range entries {
			owners[entry.ID] = entry
		}
	}

	type preview struct {
		position int
		view     *workingDocument
	}
	working := make(map[string]preview)
	var items []documents.DocumentInfo
	gateway.working.Range(func(_, value any) bool {
		view := value.(*workingDocument)
		if owner.ID == "" || owner.ID == view.info.Owner {
			working[view.info.ID] = preview{position: len(items), view: view}
			items = append(items, view.info)
		}

		return true
	})

	stored := cache.Inventory(owner.ID)
	if len(working) == 0 {
		items = stored
	} else {
		for _, item := range stored {
			if live, ok := working[item.ID]; ok {
				items[live.position].Bytes = item.Bytes
				continue
			}

			items = append(items, item)
		}
	}

	rows := make([]*CacheNamespace, 0)
	byOwner := make(map[string]*CacheNamespace)
	now := time.Now()
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		live := working[item.ID].view
		if strings.HasPrefix(ref, documentPrefix) {
			if ref == documentPrefix+cacheLabel("document", item.ID) {
				if live != nil {
					plan := live.plan
					kind := "In progress"
					if live.scratch != nil {
						body, err := readContext(live.scratch)
						if err != nil {
							return nil, err
						}

						plan.Messages, err = plannerTurns(plan.API, body)
						if err != nil {
							return nil, err
						}

						kind = "Compacting"
					}

					if contents {
						return renderTranscript(plan), nil
					}

					return plan.summary(kind), nil
				}

				if contents {
					return documentContents(cache, item)
				}

				return documentSummary(cache, item)
			}

			continue
		}

		row := byOwner[item.Owner]
		if row == nil {
			entry := owners[item.Owner]
			row = &CacheNamespace{Namespace: cacheLabel("namespace", item.Owner), Username: entry.Username, Key: entry.Name, Ranges: []CacheRange{}}
			rows = append(rows, row)
			byOwner[item.Owner] = row
		}

		if ref == "" {
			doc := describeDocument(item, policy.CacheView == cacheViewPreview)
			if live != nil {
				doc.Live, doc.State = true, "in progress"
				if live.scratch != nil {
					doc.State = "compacting"
				}
			}

			row.Items = append(row.Items, doc)
		}

		row.Documents++
		row.Bytes += item.Bytes
		if item.Checkpoint && !item.Claimed {
			row.Checkpoints++
		}

		if item.Claimed || !*policy.Enabled || *policy.CacheRanges == 0 || now.Sub(item.Accessed) >= time.Duration(policy.CacheTTL) {
			continue
		}

		ranges, err := cache.FileRanges(item, indexRanges)
		if errors.Is(err, documents.ErrMissing) {
			continue
		}
		if err != nil {
			return nil, err
		}

		for index := len(ranges) - 1; index >= max(0, len(ranges)-*policy.CacheRanges); index-- {
			span := ranges[index]
			if !freshRead(span.Fetched, now, policy.CacheTTL) {
				continue
			}

			expires := span.Fetched.Add(time.Duration(policy.CacheTTL))
			if item.Expires.Before(expires) {
				expires = item.Expires
			}

			file := CacheRange{
				FileRange: span,
				Document:  documentPrefix + cacheLabel("document", item.ID),
				Expires:   expires,
			}
			if policy.CacheView == cacheViewPreview {
				file.Ref = fileRef(item.ID, index)
				if ref == file.Ref {
					return previewRange(cache, item, index, file, policy)
				}
			}

			if ref == "" {
				row.Ranges = append(row.Ranges, file)
				row.Items[len(row.Items)-1].Ranges++
			}
		}
	}

	if ref != "" {
		return nil, documents.ErrMissing
	}

	return rows, nil
}

func (handler *Handler) serveCache(out http.ResponseWriter, req *http.Request) {
	owner := handler.router.logLookup(req, "cache")
	if owner.ID == "" {
		writeError(out, http.StatusUnauthorized, "valid API key required")
		return
	}

	handler.writeCache(out, req, owner)
}

func (handler *Handler) ServeAdminCache(out http.ResponseWriter, req *http.Request) {
	handler.writeCache(out, req, apikey.Entry{})
}

func (handler *Handler) writeCache(out http.ResponseWriter, req *http.Request, owner apikey.Entry) {
	data, err := handler.cacheView(req.Context(), owner, req.PathValue("ref"), req.URL.Query().Get("view") == "contents")
	if errors.Is(err, errCacheViewDisabled) {
		writeError(out, http.StatusForbidden, err.Error())
		return
	}

	if errors.Is(err, documents.ErrMissing) {
		writeError(out, http.StatusNotFound, "Cache entry unavailable or expired")
		return
	}

	if err != nil {
		writeError(out, http.StatusServiceUnavailable, "Cache inventory unavailable")
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(data)
}
