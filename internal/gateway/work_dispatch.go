package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type boardWorker struct {
	*assistantWorker
	mu      sync.Mutex
	running map[string]context.CancelFunc
}

func (worker *boardWorker) cancelIDs(ids []string) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	for _, id := range ids {
		if cancel := worker.running[id]; cancel != nil {
			cancel()
		}
	}
}

func (handler *Handler) startBoard() {
	worker, ctx := newAssistantWorker()
	handler.board = &boardWorker{assistantWorker: worker, running: make(map[string]context.CancelFunc)}
	go func() {
		defer close(worker.done)
		var flights sync.WaitGroup
		defer flights.Wait()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-worker.wake:
			case <-ticker.C:
			}

			if err := handler.dispatchBoard(ctx, &flights); err != nil {
				handler.workLog("work board unavailable; retrying")
			}
		}
	}()
}

func (handler *Handler) workLog(message string) {
	if logger := handler.router.options.Logger; logger != nil {
		logger.Print(message)
	}
}

type workFlight struct {
	item   workItem
	input  string
	output int64
	agents []string
}

func (board workBoard) ready(item *workItem) bool {
	if item.After != "" && board[item.After].State != workDone {
		return false
	}

	if item.WaitChildren {
		for _, child := range board {
			if child.Parent == item.ID && !child.Side && child.State != workDone {
				return false
			}
		}
	}

	for _, parent := range board.chain(item)[1:] {
		if parent.State == workInterrupted || parent.State == workFailed || parent.State == workCanceled || parent.Job != nil && parent.State != workActive {
			return false
		}
	}

	return true
}

func (board workBoard) prompt(item *workItem, template string) string {
	var contextData []string
	if item.After != "" {
		contextData = append(contextData, board[item.After].Result)
	}

	if item.WaitChildren {
		var ids []string
		for _, child := range board {
			if child.Parent == item.ID && !child.Side {
				ids = append(ids, child.ID)
			}
		}

		slices.Sort(ids)
		for _, id := range ids {
			contextData = append(contextData, board[id].Result)
		}
	}

	if item.Event == nil && len(contextData) == 0 {
		return item.Goal
	}

	data := planJSON(map[string]any{"event": item.Event, "results": contextData})
	return strings.NewReplacer("{data}", string(data), "{goal}", item.Goal).Replace(template)
}

func (board workBoard) claim(item *workItem, config Config, now time.Time) (*workFlight, bool) {
	lane := config.Sessions.Work.Lanes[item.Lane]
	flight := &workFlight{output: lane.OutputTokens}
	path := board.chain(item)
	for _, ancestor := range path {
		flight.agents = append(flight.agents, ancestor.Agent)
		if limit := config.Agents[ancestor.Agent].MaxOutputTokens; limit > 0 {
			flight.output = min(flight.output, int64(limit))
		}
	}

	if item.Delivery == "pending" {
		item.Delivery = "sending"
		item.touch(item.State, now)
	} else {
		tokens := lane.InputTokens + lane.OutputTokens
		cost := tokens * lane.MicrosPerToken
		for _, ancestor := range path {
			if tokens > ancestor.Tokens-ancestor.UsedTokens || cost > ancestor.Micros-ancestor.UsedMicros {
				if ancestor.UsedTokens > 0 {
					inFlight := false
					for _, other := range board {
						if other.State == workRunning && slices.Contains(board.chain(other), ancestor) {
							inFlight = true
							break
						}
					}

					if inFlight {
						return nil, false
					}
				}

				board.finish(item, workFailed, "token or spending limit reached", now)
				if ancestor.Job != nil {
					ancestor.Alert = "job budget exhausted"
					ancestor.touch(workHeld, now)
				}

				return nil, true
			}
		}

		flight.input = board.prompt(item, cmp.Or(config.Prompts.WorkContext, defaultMessages.WorkContext))
		for _, ancestor := range path {
			ancestor.UsedTokens += tokens
			ancestor.UsedMicros += cost
			ancestor.touch(ancestor.State, now)
		}

		item.Attempts++
		item.Alert = ""
		item.touch(workRunning, now)
	}

	item.Lease = rand.Text()
	item.LeaseUntil = now.Add(time.Duration(config.Runtime.WithDefaults().RequestTimeout))
	for _, ancestor := range path {
		for _, expiry := range []time.Time{ancestor.Deadline, ancestor.Entry.Expires} {
			if !expiry.IsZero() && expiry.Before(item.LeaseUntil) {
				item.LeaseUntil = expiry
			}
		}
	}

	flight.item = *item
	return flight, true
}

func (board workBoard) refund(item *workItem, lane WorkLane, used int64, now time.Time) {
	unused := lane.InputTokens + lane.OutputTokens - used
	for _, ancestor := range board.chain(item) {
		ancestor.UsedTokens -= unused
		ancestor.UsedMicros -= unused * lane.MicrosPerToken
		ancestor.touch(ancestor.State, now)
	}
}

func (handler *Handler) dispatchBoard(ctx context.Context, flights *sync.WaitGroup) error {
	handler.mu.Lock()
	if handler.closing || handler.drained != nil {
		handler.mu.Unlock()
		return nil
	}

	config := handler.config
	handler.active++
	handler.mu.Unlock()
	defer handler.finishRequest()
	entries, err := handler.router.options.Keys.List()
	if err != nil {
		return err
	}

	keys := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !entry.Expired(time.Now()) {
			keys[entry.ID] = entry.Username
		}
	}

	var launch []*workFlight
	var cancel []string
	err = config.Sessions.access(handler.router.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		handler.mu.Lock()
		stopping := handler.closing || handler.drained != nil
		handler.mu.Unlock()
		if stopping || ctx.Err() != nil {
			return false, nil
		}

		changed := false
		running := make(map[string]int)
		var candidates []*workItem
		for _, item := range index.Work {
			if item.terminal() && item.Delivery != "pending" && item.Delivery != "sending" || item.State == workHeld && now.Before(item.Deadline) {
				continue
			}

			authorized := index.workSession(item) && index.Work.authorized(item, config)
			for _, ancestor := range index.Work.chain(item) {
				if keys[ancestor.Entry.ID] != ancestor.Entry.Username {
					authorized = false
				}
			}

			if !authorized || !now.Before(item.Deadline) || item.Lease != "" && !now.Before(item.LeaseUntil) {
				switch {
				case item.Delivery == "sending":
					cancel = append(cancel, item.ID)
					item.Delivery, item.Lease, item.LeaseUntil = "uncertain", "", time.Time{}
					item.Alert = "delivery authority or lease expired"
					item.touch(item.State, now)
				case item.Delivery == "pending":
					item.Delivery, item.Alert = "held", "delivery requires review"
					item.touch(item.State, now)
				case item.State == workRunning:
					cancel = append(cancel, item.ID)
					index.Work.finish(item, workInterrupted, "lease or authority expired; not replayed", now)
				case !now.Before(item.Deadline):
					index.Work.finish(item, workFailed, "deadline expired", now)
				default:
					item.Alert = "authority changed; review required"
					item.touch(workHeld, now)
				}

				changed = true
				continue
			}

			switch {
			case item.Delivery == "pending" && item.Approval == "" && handler.identity.reviewer(actionWebhook, item.Webhook) != "":
				item.Delivery, item.Alert = "held", "independent review required"
				item.touch(item.State, now)
				changed = true
			case item.Lease != "":
				running[item.Lane]++
			case item.Job != nil:
				changed = handler.scheduleWork(index, item, now, config) || changed
			case item.Delivery == "pending" || !now.Before(item.Ready) && index.Work.ready(item):
				candidates = append(candidates, item)
			}
		}

		slices.SortFunc(candidates, func(a, b *workItem) int {
			if order := a.Created.Compare(b.Created); order != 0 {
				return order
			}
			return strings.Compare(a.ID, b.ID)
		})
		for _, item := range candidates {
			if running[item.Lane] >= config.Sessions.Work.Lanes[item.Lane].Parallel {
				continue
			}

			flight, claimed := index.Work.claim(item, config, now)
			changed = changed || claimed
			if flight != nil {
				running[item.Lane]++
				launch = append(launch, flight)
			}
		}

		return changed, nil
	})
	if err != nil {
		return err
	}

	handler.board.cancelIDs(cancel)
	for _, flight := range launch {
		handler.mu.Lock()
		handler.active++
		handler.mu.Unlock()
		run, stop := context.WithDeadline(ctx, flight.item.LeaseUntil)
		handler.board.mu.Lock()
		handler.board.running[flight.item.ID] = stop
		handler.board.mu.Unlock()
		flights.Go(func() {
			defer handler.finishRequest()
			defer handler.board.reschedule()
			defer func() {
				stop()
				handler.board.mu.Lock()
				delete(handler.board.running, flight.item.ID)
				handler.board.mu.Unlock()
			}()
			handler.runWork(run, flight, config)
		})
	}

	return nil
}

func (handler *Handler) liveWork(flight *workFlight, config Config) bool {
	item := flight.item
	entries, err := handler.router.options.Keys.List()
	if err != nil {
		return false
	}

	return handler.withSessions(item.Entry, func(index sessionIndex, owner string, now time.Time, _ SessionPolicy) (bool, error) {
		current := index.Work[item.ID]
		if !current.owned(owner, item.Entry.Username) || current.Lease != item.Lease || !now.Before(current.LeaseUntil) ||
			!index.workSession(current) || !index.Work.authorized(current, config) {
			return false, errWorkDenied
		}

		for _, ancestor := range index.Work.chain(current)[1:] {
			if !slices.ContainsFunc(entries, func(key apikey.Entry) bool {
				return key.ID == ancestor.Entry.ID && key.Username == ancestor.Entry.Username && !key.Expired(now)
			}) {
				return false, errWorkDenied
			}
		}

		return false, nil
	}) == nil
}

func (workers *pool) acquireLocalChat(ctx context.Context, model, user string) (Endpoint, func(), error) {
	needs := requirements{username: user, localOnly: true, direct: true}
	eligible := map[string]bool{model: true}
	for _, group := range workers.ordinary {
		if group.Disabled || !slices.ContainsFunc(group.slots, func(s slot) bool { return s.worker.Name == model }) {
			continue
		}

		return workers.waitForSlot(ctx, requestFacts{API: ChatAPI}, reservationMode{}, func(now time.Time) (*workerGroup, int, error) {
			index, err := group.selectWorker(ChatAPI, needs, now, "", eligible)
			return group, index, err
		})
	}

	return Endpoint{}, nil, ErrUnsupported
}

type workOutcome struct {
	state string
	alert string
	text  string
	usage int64
	retry bool
}

func (handler *Handler) generateWork(ctx context.Context, flight *workFlight, config Config) workOutcome {
	item := flight.item
	lane := config.Sessions.Work.Lanes[item.Lane]
	payload := map[string]json.RawMessage{"messages": sessionMessages(conversation{}, flight.input), "stream": planJSON(false),
		"store": planJSON(false), "max_completion_tokens": planJSON(flight.output)}
	if err := handler.router.agents[item.Agent].apply(ctx, ChatAPI, payload); err != nil {
		return workOutcome{state: workFailed, alert: "agent request rejected"}
	}

	workers := handler.router.workers
	worker, release, err := workers.acquireLocalChat(ctx, lane.Model, item.Entry.Username)
	if err != nil {
		return workOutcome{state: workFailed, alert: "model reservation unavailable", retry: true}
	}

	defer release()
	if !localEmbeddingURL(worker.BaseURL) || worker.Remote || worker.Protocol != "" || worker.managed != nil || worker.Account != "" {
		return workOutcome{state: workFailed, alert: "lane no longer local"}
	}

	payload["model"] = planJSON(worker.Model)
	// Reserve the complete serialized request as a conservative byte-token
	// bound, including agent text, message framing and any child results.
	size := int64(len(planJSON(payload)))
	if size > lane.InputTokens || size > int64(workers.runtime.RequestBytes) || worker.MaxInputTokens > 0 && size > int64(worker.MaxInputTokens) ||
		worker.ContextTokens > 0 && size+flight.output > int64(worker.ContextTokens) {
		return workOutcome{state: workFailed, alert: "input exceeds lane or model budget"}
	}

	if worker.MaxOutputTokens > 0 {
		payload["max_completion_tokens"] = planJSON(min(flight.output, int64(worker.MaxOutputTokens)))
	}

	grant := handler.router.permissions[item.Entry.Username]
	if grant.admitPrincipal(time.Now()) > 0 || grant.admit(time.Now()) > 0 {
		return workOutcome{state: workFailed, alert: "listener limited", retry: true}
	}

	for _, agent := range slices.Compact(flight.agents) {
		if handler.router.admitAgent(agent, item.Entry.Username) != nil {
			return workOutcome{state: workFailed, alert: "agent limited", retry: true}
		}
	}

	if ctx.Err() != nil || !handler.liveWork(flight, config) {
		return workOutcome{state: workInterrupted, alert: "authority changed before dispatch"}
	}

	start := time.Now()
	var usage *tokenUsage
	ctx = context.WithValue(ctx, operationRun{}, item.ID)
	attempt, err := workers.stats.reserveAttempt(ctx, worker, item.Entry.Username)
	if err != nil {
		return workOutcome{state: workHeld, alert: "budget exhausted or unavailable"}
	}
	defer func() { workers.stats.finishAttempt(attempt, worker, start, usage) }()
	unknown := workOutcome{state: workInterrupted, alert: "uncertain provider outcome; not replayed", usage: -1}
	response, err := worker.post(ctx, ChatAPI, payload)
	if err != nil {
		return unknown
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return unknown
	}

	limit := int64(workers.runtime.ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	defer clear(data)
	if err != nil || int64(len(data)) > limit {
		return unknown
	}

	answer, status := sessionChatAnswer(data, http.StatusOK)
	if status != http.StatusOK {
		return unknown
	}

	outcome := workOutcome{state: workDone, text: answer, usage: -1}
	var reply struct {
		Usage struct {
			Prompt int64 `json:"prompt_tokens"`
			Output int64 `json:"completion_tokens"`
			Total  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if jsonv2.Unmarshal(data, &reply) == nil {
		u := reply.Usage
		if u.Prompt > lane.InputTokens || u.Output > flight.output || u.Total > lane.InputTokens+flight.output {
			return workOutcome{state: workFailed, alert: "worker reported excess usage", usage: -1}
		}

		if u.Prompt > 0 && u.Output > 0 && u.Total == u.Prompt+u.Output {
			usage = &tokenUsage{PromptTokens: int(u.Prompt), CompletionTokens: int(u.Output)}
			outcome.usage = u.Total
		}
	}

	return outcome
}

func (handler *Handler) runWork(ctx context.Context, flight *workFlight, config Config) {
	item := flight.item
	delivery := item.Delivery == "sending"
	outcome := workOutcome{state: workInterrupted, alert: "work authority changed"}
	if ctx.Err() == nil && handler.liveWork(flight, config) {
		if delivery {
			outcome.state, outcome.alert = handler.deliverWork(ctx, &item, config)
		} else {
			outcome = handler.generateWork(ctx, flight, config)
		}
	} else if delivery {
		outcome.state = "held"
	}

	if !delivery && (ctx.Err() != nil || !handler.liveWork(flight, config)) {
		if outcome.usage == 0 {
			// No request crossed the provider boundary. A shutdown can race
			// a newly available slot after the initial drain check.
			outcome = workOutcome{state: workHeld, alert: "not dispatched; resume required"}
		} else {
			outcome = workOutcome{state: workInterrupted, alert: "interrupted; not replayed", usage: -1}
		}
	}

	p := config.Sessions.Work
	commit := func(index sessionIndex, now time.Time) (bool, error) {
		current := index.Work[item.ID]
		if current == nil || current.Lease != item.Lease {
			return false, nil
		}

		if delivery {
			current.Approval = ""
			current.Lease, current.LeaseUntil = "", time.Time{}
			current.Delivery, current.Alert = outcome.state, outcome.alert
			current.touch(current.State, now)
			return true, nil
		}

		if outcome.usage >= 0 {
			index.Work.refund(current, p.Lanes[item.Lane], outcome.usage, now)
		}

		if outcome.state == workHeld {
			current.Lease, current.LeaseUntil = "", time.Time{}
			current.Alert = outcome.alert
			current.touch(workHeld, now)
			return true, nil
		}

		if outcome.retry && current.Attempts <= p.MaxRetries {
			current.Lease, current.LeaseUntil = "", time.Time{}
			current.Alert = outcome.alert
			current.Ready = now.Add(time.Duration(p.Backoff) << (current.Attempts - 1))
			state := workQueued
			if current.WaitChildren {
				state = workWaiting
			}

			current.touch(state, now)
			return true, nil
		}

		current.Result = outcome.text
		index.Work.finish(current, outcome.state, outcome.alert, now)
		if current.State == workDone && current.JobID == "" {
			var drafts struct {
				Propose []workProposal `json:"propose"`
			}
			if jsonv2.Unmarshal([]byte(current.Result), &drafts, jsonv2.RejectUnknownMembers(true)) == nil {
				for _, proposal := range drafts.Propose {
					if len(current.Proposals) >= p.MaxChildren {
						break
					}

					if slices.Contains(config.Agents[current.Agent].Delegates, proposal.Agent) &&
						slices.Contains(p.Lanes[proposal.Lane].Agents, proposal.Agent) &&
						strings.TrimSpace(proposal.Goal) != "" && !memorySecret(proposal.Goal) {
						current.Proposals = append(current.Proposals, proposal)
					}
				}
			}
		}

		handler.lifecycleWork(index, current, now, config)
		return true, nil
	}
	err := config.Sessions.access(handler.router.options.Assistant, commit)
	if errors.Is(err, apikey.ErrAssistantQuota) && !delivery {
		outcome = workOutcome{state: workFailed, alert: "result exceeded encrypted storage quota", usage: outcome.usage}
		err = config.Sessions.access(handler.router.options.Assistant, commit)
	}

	if err != nil {
		handler.workLog("work commit unavailable; leased attempts will not be replayed")
	}
}
