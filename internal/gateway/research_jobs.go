package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	reportRunning     = "running"
	reportInterrupted = "interrupted"
)

type researchDocument struct {
	Title string `json:"title"`
	Text  string `json:"text"`
	Date  string `json:"date,omitempty"`
}

type researchInput struct {
	ID             string             `json:"id,omitempty"`
	Request        string             `json:"request_id,omitempty"`
	Question       string             `json:"question,omitempty"`
	Query          string             `json:"query,omitempty"`
	Provider       string             `json:"provider,omitempty"`
	AllowNative    bool               `json:"allow_native,omitempty"`
	URL            string             `json:"url,omitempty"`
	URLs           []string           `json:"urls,omitempty"`
	Sources        []string           `json:"sources,omitempty"`
	Documents      []researchDocument `json:"documents,omitempty"`
	Follow         int                `json:"follow,omitempty"`
	PlanningRounds int                `json:"planning_rounds,omitempty"`
	Synthesize     bool               `json:"synthesize,omitempty"`
	AllowRouting   bool               `json:"allow_routing,omitempty"`
}

type reportView struct {
	ID       string          `json:"id"`
	State    string          `json:"state"`
	Stage    string          `json:"stage,omitempty"`
	Question string          `json:"question"`
	Created  time.Time       `json:"created"`
	Expires  time.Time       `json:"expires"`
	Result   *researchReport `json:"result,omitempty"`
}

type storedReport struct {
	reportView
	Owner   string `json:"owner"`
	Request string `json:"request"`
	Digest  string `json:"digest"`
	Reserve string `json:"reserve,omitempty"`
}

type reportFlight struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	entry    apikey.Entry
	id       string
	stage    string
	canceled bool
}

func (h *Handler) stopReports() {
	h.mu.Lock()
	reports := h.reports
	h.reports = nil
	for _, flight := range reports {
		flight.cancel()
	}
	h.mu.Unlock()

	for _, flight := range reports {
		<-flight.done
	}
}

func (h *Handler) checkResearch(entry apikey.Entry, action string, in researchInput, grant ResearchGrant) error {
	p := h.research.policy
	can := func(scope string) bool { return h.router.permissions.allows(entry.Username, scope) }
	if action == "fetch" {
		if !grant.Allows(in.URL) {
			return errWorkDenied
		}
		return nil
	}
	if action != "search" && (p.Web.Reports == nil || !can(scopeResearchReport)) {
		return errWorkDenied
	}
	if action != "search" && action != "start" {
		return nil
	}

	if in.Query != "" || in.Provider != "" || action == "search" {
		if !slices.Contains(grant.Providers, in.Provider) || p.Web.Providers[in.Provider].Native() && (!in.AllowNative || !can(scopeResearchNative)) {
			return errWorkDenied
		}
		if len(in.Query) > 1024 || strings.TrimSpace(in.Query) == "" {
			return errWorkInput
		}
	}
	if action == "search" {
		return nil
	}

	r := p.Web.Reports
	n := len(in.Documents) + len(in.Sources) + len(in.URLs)
	if !apikey.ValidName(in.Request) || strings.TrimSpace(in.Question) == "" || len(in.Question) > 4096 || in.URL != "" ||
		n == 0 && in.Query == "" || n > r.MaxSources || in.Follow < 0 || in.Follow > r.MaxFollow || len(planJSON(in)) > int(r.MaxBytes) {
		return errWorkInput
	}

	if in.PlanningRounds < 0 || in.PlanningRounds > r.MaxPlanningRounds || in.PlanningRounds > 0 && in.Query == "" {
		return errWorkInput
	}

	if (in.Synthesize || in.PlanningRounds > 0) && (!in.AllowRouting || !can(scopeChat) || r.ModelTokens == 0) {
		return errWorkDenied
	}
	for _, doc := range in.Documents {
		if strings.TrimSpace(doc.Title) == "" || len(doc.Title) > 256 || len(doc.Date) > 64 || strings.TrimSpace(doc.Text) == "" || len(doc.Text) > int(p.TextBytes) {
			return errWorkInput
		}
	}

	for _, raw := range in.URLs {
		if !grant.Allows(raw) {
			return errWorkDenied
		}
	}
	for _, name := range in.Sources {
		if !can(scopeResearchRead) || !slices.Contains(p.Sources[name].Users, entry.Username) {
			return errWorkDenied
		}
	}
	return nil
}

func (h *Handler) serveWebResearch(out http.ResponseWriter, req *http.Request) {
	if !h.beginRequest(out, req) {
		return
	}
	defer h.finishRequest()
	out.Header().Set("Cache-Control", "no-store")
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	f := h.research
	grant, ok := f.policy.Web.Users[entry.Username]
	if !ok || !h.nativeSession(req) {
		writeError(out, 403, "direct authorized research client required")
		return
	}

	var in researchInput
	if !readNativeSession(out, req, &in, int64(h.Runtime().RequestBytes)) {
		return
	}

	action := req.PathValue("action")
	var value any
	var err error
	if action == "capabilities" {
		providers := make(map[string]any)
		for _, name := range grant.Providers {
			p := f.policy.Web.Providers[name]
			providers[name] = map[string]any{"kind": p.Kind, "native": p.Native(), "usd_per_call": p.USDPerCall}
		}
		value = map[string]any{"providers": providers, "hosts": grant.Hosts, "public": grant.Public, "max_results": f.policy.Web.MaxResults, "reports": f.policy.Web.Reports}
	} else if err = h.checkResearch(entry, action, in, grant); err == nil {
		switch action {
		case "fetch", "search":
			select {
			case f.slots <- struct{}{}:
				defer func() { <-f.slots }()
			default:
				err = errResearchBusy
			}
			if err != nil {
				break
			}

			ctx, cancel := context.WithTimeout(req.Context(), time.Duration(f.policy.Timeout))
			defer cancel()
			if h.router.permissions[entry.Username].admit(time.Now()) > 0 {
				err = errResearchBusy
			} else if action == "fetch" {
				value, err = f.retrieve(ctx, in.URL, &grant, f.policy.Web.MaxRedirects)
			} else {
				value, err = f.search(ctx, in.Provider, in.Query)
			}
			if ctx.Err() != nil {
				err = ctx.Err()
			}
		case "start", "get", "list", "cancel", "forget":
			value, err = h.reportAction(req.Context(), entry, action, in, grant)
		default:
			err = errWorkInput
		}
	}

	switch {
	case err == nil:
		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(value)
	case errors.Is(err, errResearchBusy):
		writeError(out, 429, "research capacity reached")
	case errors.Is(err, errResearchPage):
		writeError(out, 502, "research source or provider unavailable")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(out, 504, "research request timed out")
	case errors.Is(err, errWorkInput):
		writeError(out, 400, "invalid research request")
	case errors.Is(err, errWorkDenied):
		writeError(out, 403, "research operation not permitted")
	default:
		sessionError(out, err)
	}
}

func (h *Handler) reportAction(ctx context.Context, entry apikey.Entry, action string, in researchInput, grant ResearchGrant) (any, error) {
	p := h.research.policy.Web.Reports
	var value any
	var flight *reportFlight
	err := h.withSessions(entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		if action == "list" || action == "start" {
			views := []reportView{}
			for _, job := range index.Reports {
				if job.Owner != owner {
					continue
				}
				if action == "start" && job.Request == in.Request {
					if job.Digest != workDigest(in) {
						return false, errTurnConflict
					}
					value = job.reportView
					return false, nil
				}
				v := job.reportView
				v.Result = nil
				views = append(views, v)
			}
			if action == "list" {
				slices.SortFunc(views, func(a, b reportView) int { return b.Created.Compare(a.Created) })
				value = views
				return false, nil
			}
			if len(views) >= p.MaxJobs || h.router.permissions[entry.Username].admit(now) > 0 {
				return false, errResearchBusy
			}

			h.mu.Lock()
			defer h.mu.Unlock()
			if h.drained != nil || h.reports == nil {
				return false, errTurnConflict
			}
			select {
			case h.research.slots <- struct{}{}:
			default:
				return false, errResearchBusy
			}

			until := now.Add(time.Duration(p.Timeout))
			if !entry.Expires.IsZero() && entry.Expires.Before(until) {
				until = entry.Expires
			}
			run, cancel := context.WithDeadline(context.WithValue(context.Background(), identityKey{}, entry), until)
			v := reportView{ID: rand.Text(), State: reportRunning, Question: in.Question, Created: now, Expires: until.Add(time.Duration(p.Retention))}
			flight = &reportFlight{ctx: run, cancel: cancel, done: make(chan struct{}), entry: entry, id: v.ID, stage: "collecting"}
			h.reports[v.ID] = flight
			h.active++
			index.Reports[v.ID] = &storedReport{reportView: v, Owner: owner, Request: in.Request, Digest: workDigest(in), Reserve: strings.Repeat(" ", 64)}
			value = v
			return true, nil
		}

		job := index.Reports[in.ID]
		if job == nil || job.Owner != owner {
			return false, errSessionMissing
		}
		if action == "forget" {
			if job.State == reportRunning {
				return false, errTurnConflict
			}
			delete(index.Reports, in.ID)
			value = struct{}{}
			return true, nil
		}

		h.mu.Lock()
		defer h.mu.Unlock()
		v := job.reportView
		if active := h.reports[in.ID]; active != nil && v.State == reportRunning {
			v.Stage = active.stage
			if action == "cancel" {
				flight = active
				active.canceled = true
				active.cancel()
			}
		} else if action == "cancel" {
			return false, errTurnConflict
		}
		value = v
		return false, nil
	})
	if flight == nil {
		return value, err
	}
	if action == "cancel" {
		select {
		case <-flight.done:
			return h.reportAction(ctx, entry, "get", in, grant)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		h.releaseReport(flight)
		return nil, err
	}
	go h.runReport(flight, in, grant)
	return value, nil
}

func (h *Handler) releaseReport(flight *reportFlight) {
	flight.cancel()
	<-h.research.slots
	h.mu.Lock()
	delete(h.reports, flight.id)
	h.mu.Unlock()
	h.finishRequest()
	close(flight.done)
}

func (h *Handler) runReport(flight *reportFlight, in researchInput, grant ResearchGrant) {
	defer h.releaseReport(flight)
	report := h.collectEvidence(flight, in, grant)
	p := h.research.policy.Web.Reports
	if in.Synthesize && len(report.Sources) > 0 && flight.ctx.Err() == nil {
		h.synthesizeReport(flight, in.Question, &report)
	}

	save := func(result *researchReport) error {
		return h.config.Sessions.access(h.router.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
			job := index.Reports[flight.id]
			if job == nil || job.State != reportRunning {
				return false, errTurnConflict
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			job.Reserve = ""
			job.Expires = now.Add(time.Duration(p.Retention))
			switch {
			case flight.canceled:
				job.State = "canceled"
			case flight.ctx.Err() != nil || result == nil:
				job.State = reportInterrupted
			case len(result.Sources) == 0:
				job.State = "failed"
			case len(result.Gaps) > 0:
				job.State = "partial"
			default:
				job.State = "completed"
			}
			job.Result = result
			return true, nil
		})
	}

	if err := save(&report); err != nil {
		if err := save(nil); err != nil {
			h.workLog("research completion unavailable; inspect the encrypted store before retrying")
		}
	}
}
