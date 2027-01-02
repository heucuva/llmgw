package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/heucuva/llmgw/internal/research"
)

type researchFinding struct {
	Source int    `json:"source"`
	Quote  string `json:"quote"`
	Claim  string `json:"claim,omitempty"`
}

type researchReport struct {
	Sources   []researchPage    `json:"sources"`
	Findings  []researchFinding `json:"findings"`
	Reviewed  []researchFinding `json:"reviewed,omitempty"`
	Conflicts [][2]int          `json:"possible_conflicts,omitempty"`
	Gaps      []string          `json:"gaps,omitempty"`
	Usage     []researchUsage   `json:"usage,omitempty"`
	Followed  int               `json:"followed"`
}

func (h *Handler) reportReady(run *reportFlight, stage string) bool {
	if run.ctx.Err() != nil || h.router.options.Keys.WithOwner(run.entry, func(string) error { return nil }) != nil {
		run.cancel()
		return false
	}

	h.mu.Lock()
	run.stage = stage
	h.mu.Unlock()
	return run.ctx.Err() == nil
}

func (h *Handler) collectEvidence(run *reportFlight, in researchInput, grant ResearchGrant) researchReport {
	f := h.research
	p := f.policy.Web.Reports
	var report researchReport
	remaining := int(p.MaxBytes)
	seen := make(map[string]bool)
	room := func() bool { return remaining > 0 && len(report.Sources) < p.MaxSources }
	add := func(page researchPage) {
		if page.URL != "" && seen[page.URL] {
			return
		}
		if !room() {
			report.Gaps = append(report.Gaps, "Source or evidence byte budget exhausted.")
			return
		}
		if len(page.Text) > remaining {
			page.Text = research.Clip(page.Text, remaining)
			page.Truncated = true
		}
		remaining -= len(page.Text)
		if page.Truncated {
			report.Gaps = append(report.Gaps, fmt.Sprintf("Source %d truncated.", len(report.Sources)+1))
		}
		page.Links = nil
		report.Sources = append(report.Sources, page)
		seen[page.URL] = true
	}

	for _, doc := range in.Documents {
		hash := sha256.Sum256([]byte(doc.Text))
		add(researchPage{Title: doc.Title, Text: doc.Text, Published: doc.Date, RetrievedAt: time.Now().UTC(), ContentType: "supplied-text", SHA256: hex.EncodeToString(hash[:])})
	}

	var links []string
	fetch := func(address, name string, follow bool) {
		if !room() {
			report.Gaps = append(report.Gaps, "Retrieval omitted at source or byte limit.")
			return
		}
		if !h.reportReady(run, "fetching") {
			return
		}

		ctx, cancel := context.WithTimeout(run.ctx, time.Duration(f.policy.Timeout))
		defer cancel()
		var page *researchPage
		var err error
		if name != "" {
			page, err = f.readPage(ctx, address)
		} else {
			page, err = f.retrieve(ctx, address, &grant, f.policy.Web.MaxRedirects)
		}
		if err != nil {
			report.Gaps = append(report.Gaps, "Retrieval failed or blocked: "+address)
			return
		}

		page.Name = name
		if !follow && in.Follow > 0 && len(links) < 64 {
			page.Links = page.Links[:min(len(page.Links), 64-len(links))]
			links = append(links, page.Links...)
		}
		add(*page)
		seen[address] = true
	}

	for _, name := range in.Sources {
		fetch(f.policy.Sources[name].URL, name, false)
	}
	for _, raw := range in.URLs {
		if !seen[raw] {
			fetch(raw, "", false)
		}
	}

	if in.Query != "" && !room() {
		report.Gaps = append(report.Gaps, "Search omitted at evidence limit.")
	}

	query := in.Query
	queries := make(map[string]bool)
	attempted := make(map[string]bool)
	for round := 0; round <= in.PlanningRounds && room() && run.ctx.Err() == nil; round++ {
		count := len(report.Sources)
		var hits []researchPage
		if query != "" && h.reportReady(run, "searching") {
			queries[normalizedQuery(query)] = true
			ctx, cancel := context.WithTimeout(run.ctx, time.Duration(f.policy.Timeout))
			result, err := f.search(ctx, in.Provider, query)
			cancel()
			report.Usage = append(report.Usage, result.Usage)
			if err != nil || len(result.Results) == 0 {
				report.Gaps = append(report.Gaps, "No usable search results.")
			}
			if result.Limited {
				report.Gaps = append(report.Gaps, "Some search results were excluded by policy or budget.")
			}
			hits = research.RankHits(result.Results, report.Sources, in.Question, query)
		}

		var queue []string
		if in.Follow > 0 {
			for _, hit := range hits {
				queue = append(queue, hit.URL)
			}
			if round == 0 {
				queue = append(queue, links...)
			}
		}

		for _, raw := range queue {
			if seen[raw] || attempted[raw] || run.ctx.Err() != nil {
				continue
			}
			if report.Followed == in.Follow || !room() {
				report.Gaps = append(report.Gaps, "Follow-up budget reached.")
				break
			}

			attempted[raw] = true
			if !grant.Allows(raw) {
				if !slices.Contains(report.Gaps, "Links outside the fetch grant were skipped.") {
					report.Gaps = append(report.Gaps, "Links outside the fetch grant were skipped.")
				}
				continue
			}
			report.Followed++
			fetch(raw, "", true)
		}

		for _, hit := range hits {
			if !seen[hit.URL] {
				add(hit)
			}
		}

		if round >= in.PlanningRounds || !room() || run.ctx.Err() != nil {
			break
		}

		if round > 0 && len(report.Sources) == count {
			report.Gaps = append(report.Gaps, "Follow-up search added no new sources.")
			break
		}

		query = h.nextResearchQuery(run, in, &report)
		if query == "" {
			break
		}
		if queries[normalizedQuery(query)] {
			report.Gaps = append(report.Gaps, "Planning repeated a search; stopped without another charge.")
			break
		}
	}
	if run.ctx.Err() == nil {
		report.compare(in.Question)
	}
	return report
}

var claimNumber = regexp.MustCompile(`\b[0-9]+(?:[.,][0-9]+)*\b`)
var passageBoundary = regexp.MustCompile(`(?:[.!?](?:\s+|$)|\n+)`)

func evidenceWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Compare like-worded statements, not arbitrary numbers drawn from different topics.
func (r *researchReport) compare(question string) {
	terms := make(map[string]bool)
	for _, word := range evidenceWords(question) {
		if !slices.Contains([]string{"the", "of", "for", "a", "an", "to", "is", "are", "what", "which", "how", "does", "and", "in", "on", "compare"}, word) {
			terms[word] = true
		}
	}
	type claim struct {
		text   string
		source int
	}
	claims := make(map[string]claim)
	distinct := make(map[string]bool)
	digests := make(map[string]bool)
	for i, page := range r.Sources {
		best, score := "", 0
		for _, sentence := range passageBoundary.Split(page.Text, -1) {
			sentence = research.Clip(strings.TrimSpace(sentence), 768)
			n := 0
			for _, word := range evidenceWords(sentence) {
				if terms[word] {
					n++
				}
			}
			if n > score {
				best, score = sentence, n
			}
		}
		if best == "" {
			r.Gaps = append(r.Gaps, fmt.Sprintf("Source %d has no matching passage.", i+1))
			continue
		}

		r.Findings = append(r.Findings, researchFinding{Source: i + 1, Quote: best})
		text := strings.Join(evidenceWords(best), " ")
		if page.SHA256 == "" || !digests[page.SHA256] {
			distinct[text] = true
			digests[page.SHA256] = true
		}
		key := " " + claimNumber.ReplaceAllString(text, "#") + " "
		key = strings.ReplaceAll(key, " not ", " ")
		if previous, ok := claims[key]; ok && previous.text != text {
			r.Conflicts = append(r.Conflicts, [2]int{previous.source, i + 1})
		} else {
			claims[key] = claim{text, i + 1}
		}
	}
	if len(distinct) < 2 {
		r.Gaps = append(r.Gaps, "Fewer than two relevant passages; corroboration missing.")
	}
	if len(r.Conflicts) > 0 {
		r.Gaps = append(r.Gaps, "Similar statements disagree; check the cited sources.")
	}
}

func normalizedQuery(query string) string {
	return strings.Join(strings.Fields(strings.ToLower(query)), " ")
}

func (h *Handler) nextResearchQuery(run *reportFlight, in researchInput, report *researchReport) string {
	// Do not feed supplied documents or private URLs into generated queries.
	snapshot := researchReport{Sources: report.Sources}
	snapshot.compare(in.Question)
	var results []string
	for _, page := range report.Sources {
		if page.ContentType == "search-result" {
			results = append(results, page.Title)
		}
	}

	payload := map[string]any{"question": in.Question, "query": in.Query, "search_titles": results, "gaps": snapshot.Gaps}
	var plan struct {
		Query *string `json:"query"`
	}
	task := h.router.prompts.ResearchPlanning
	if !h.reportGeneration(run, report, "planning", task, payload, &plan) || plan.Query == nil || len(*plan.Query) > 1024 || memorySecret(*plan.Query) {
		report.Gaps = append(report.Gaps, "Planning unavailable or invalid; further searches withheld.")
		return ""
	}
	return strings.TrimSpace(*plan.Query)
}

func (h *Handler) reportGeneration(run *reportFlight, r *researchReport, stage, task string, input, out any) bool {
	p := h.research.policy.Web.Reports
	if !h.reportReady(run, stage) || h.router.permissions[run.entry.Username].admit(time.Now()) > 0 {
		return false
	}
	system := h.router.prompts.ResearchSystem + " " + task
	payload := string(planJSON(input))
	data, status := h.router.sessionGeneration(run.ctx, ChatAPI, ModelID, map[string]json.RawMessage{
		"messages":              planJSON([]planTurn{textTurn("system", system), textTurn("user", payload)}),
		"max_completion_tokens": planJSON(p.ModelTokens),
	})
	defer clear(data)
	var body struct {
		Usage struct {
			Input  *int64 `json:"prompt_tokens"`
			Output *int64 `json:"completion_tokens"`
		}
	}
	usage := researchUsage{Provider: "gateway:" + stage, Calls: 1}
	if json.Unmarshal(data, &body) == nil {
		usage.Input, usage.Output = body.Usage.Input, body.Usage.Output
	}
	r.Usage = append(r.Usage, usage)
	answer, status := sessionChatAnswer(data, status)
	return status == 200 && len(answer) <= int(p.MaxBytes) && jsonv2.Unmarshal([]byte(answer), out, jsonv2.RejectUnknownMembers(true)) == nil
}

func (h *Handler) synthesizeReport(run *reportFlight, question string, r *researchReport) {
	p := h.research.policy.Web.Reports
	generate := func(stage, task string, candidates []researchFinding, out any) bool {
		payload := map[string]any{"question": question, "sources": r.Sources, "candidates": candidates}
		return h.reportGeneration(run, r, stage, task, payload, out)
	}

	var draft struct {
		Findings []researchFinding `json:"findings"`
	}
	if !generate("synthesizing", h.router.prompts.ResearchSynthesis, nil, &draft) || len(draft.Findings) > p.MaxSources {
		r.Gaps = append(r.Gaps, "Synthesis unavailable or malformed.")
		return
	}

	var candidates []researchFinding
	for _, item := range draft.Findings {
		if item.Source <= 0 || item.Source > len(r.Sources) || strings.TrimSpace(item.Claim) == "" || strings.TrimSpace(item.Quote) == "" ||
			!strings.Contains(r.Sources[item.Source-1].Text, item.Quote) {
			r.Gaps = append(r.Gaps, "A generated claim lacked an exact citation.")
			continue
		}
		candidates = append(candidates, item)
	}
	if len(candidates) == 0 {
		r.Gaps = append(r.Gaps, "No supported model findings.")
		return
	}

	var review struct {
		Supported []bool   `json:"supported"`
		Gaps      []string `json:"gaps"`
	}
	if !generate("reviewing", h.router.prompts.ResearchReview, candidates, &review) || len(review.Supported) != len(candidates) {
		r.Gaps = append(r.Gaps, "Review unavailable; generated claims withheld.")
		return
	}
	for i, ok := range review.Supported {
		if ok {
			r.Reviewed = append(r.Reviewed, candidates[i])
		} else {
			r.Gaps = append(r.Gaps, "Reviewer rejected a generated claim.")
		}
	}
	r.Gaps = append(r.Gaps, review.Gaps...)
}
