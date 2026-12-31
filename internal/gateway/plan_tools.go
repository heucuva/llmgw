package gateway

import (
	"context"

	"github.com/heucuva/llmgw/internal/workflow/inference"
)

type coordinatorProposal struct {
	prompt      string
	messages    []planTurn
	worker      Endpoint
	turn        planTurn
	attempts    int
	toolRetries int
	compacted   bool
}

type planTools struct {
	ctx      context.Context
	gateway  *router
	plan     *planState
	program  inference.Program[Workload]
	policy   planningPolicy
	needs    requirements
	activity *requestLog
	stream   bool
	lookup   bool
	proposal coordinatorProposal
	reply    planTurn
	status   int
}

func (tools *planTools) State() inference.State {
	plan := tools.plan
	return inference.State{
		Rounds:            plan.Rounds,
		SoftRounds:        *tools.policy.SoftRounds,
		DelegationRetries: *tools.policy.DelegationRetries,
		UntilDone:         plan.UntilDone,
		RequireAction:     *tools.policy.RequireFirstAction,
		Adaptive:          plan.Workflow != "",
		Recovering:        plan.recoveryID != "",
		Delegated:         plan.Delegated,
		Reviewed:          plan.Reviewed,
		Blocked:           len(plan.Blocked) > 0,
		Prepared:          plan.Run != nil && plan.Run.Prepared,
		Workers:           len(plan.Components) > 0,
		Queued:            len(plan.Queued) > 0,
		Pending:           len(plan.Pending) > 0,
		MoreCalls:         plan.NextCalls != nil,
	}
}

func (tools *planTools) Round(number int) {
	tools.activity.planRound = number
}

func (tools *planTools) Progress(name, phase string) error {
	if tools.plan.Run != nil {
		tools.plan.Run.Stage = name
		tools.plan.publishTasks(tools.ctx)
	}

	if phase == "" {
		return nil
	}

	taskProgress(tools.ctx).report(progressStage{Stage: "planning", Phase: phase, Round: tools.activity.planRound})
	if !tools.stream {
		return nil
	}

	return tools.activity.planProgress(phase)
}

func (tools *planTools) Notify() bool {
	tools.plan.publishTasks(tools.ctx)
	return tools.plan.notifyTasks()
}

func (tools *planTools) Drain() {
	tools.plan.Pending, tools.plan.Queued = tools.plan.Queued, nil
}

func (tools *planTools) Execute() error {
	var err error
	tools.status, err = tools.gateway.runComponents(tools.ctx, tools.needs.identity, tools.plan, *tools.activity)
	return err
}

func (tools *planTools) Dispatch(continuation bool) error {
	plan := tools.plan
	start := assignmentRef{Turn: len(plan.Messages) - 1}
	if continuation {
		start = *plan.NextCalls
	} else {
		delete(plan.Options, "tool_choice")
	}

	lookups := plan.Lookups
	if err := plan.dispatchTools(tools.gateway.documents, tools.needs.identity, start, tools.policy, tools.activity); err != nil {
		return planFailure(err.Error())
	}

	tools.lookup = plan.Lookups > lookups
	return nil
}

func (tools *planTools) Deliver(draining bool) bool {
	plan, policy := tools.plan, tools.policy
	if limit := policy.callLimit(plan.Options); (draining || policy.MaxQueuedCalls > 0 || plan.Run != nil) && len(plan.Pending) > limit {
		plan.Pending, plan.Queued = plan.Pending[:limit:limit], plan.Pending[limit:]
		tools.activity.queuedCalls(limit, len(plan.Queued))
	}

	lookup := tools.lookup
	tools.lookup = false
	denied, cached := tools.activity.deniedCalls(), tools.activity.readsCached
	plan.screenReads(tools.gateway.readLoop, tools.activity)
	if len(plan.Pending) > 0 {
		return true
	}

	if lookup || tools.activity.readsCached > cached || tools.activity.deniedCalls() == denied {
		return false
	}

	if len(plan.Queued) > 0 || plan.NextCalls != nil {
		return false
	}

	if plan.Reads.Corrections >= *tools.gateway.readLoop.MaxCorrections {
		plan.Messages = append(plan.Messages, textTurn("assistant", tools.activity.stopReply(tools.gateway.readLoop)))
		return true
	}

	plan.Reads.Corrections++
	return false
}

func (tools *planTools) Generate(prompt string, required bool) (bool, error) {
	proposal := &tools.proposal
	if proposal.attempts == 0 {
		tools.plan.Rounds++
		tools.gateway.previewPlan(tools.needs.identity, tools.plan)
		proposal.prompt = prompt
	}

	var err error
	proposal.turn, tools.status, err = tools.plannerTurn(required)
	return len(proposal.turn.ToolCalls) != 0, err
}

func (tools *planTools) Build() error {
	return tools.plan.queueDelegations(tools.proposal.turn.ToolCalls, tools.policy)
}

func (tools *planTools) Reject(reason error) error {
	return tools.proposal.worker.failure(reason, reason.Error())
}

func (tools *planTools) Correct(reason error, retry int) {
	if tools.activity.logger != nil {
		tools.activity.printf("#%d delegation_retry endpoint=%q round=%d retry=%d reason=%q",
			tools.activity.id,
			tools.proposal.worker.Name,
			tools.plan.Rounds,
			retry,
			reason.Error())
	}

	feedback := tools.policy.DelegationRetryPrompt + "\n" + reason.Error()
	if id, conflict := inference.CompletedID(reason); conflict {
		feedback += "\n" + tools.policy.ConflictingIDLabel + ": " + string(planJSON(id))
		feedback += "\n" + tools.policy.AvailableIDLabel + ": " + tools.plan.taskGraph().NextID()
	}

	messages := tools.proposal.messages
	messages[0] = textTurn("system", turnText(messages[0])+"\n"+feedback)
}

func (tools *planTools) Accept() {
	proposal := &tools.proposal
	tools.plan.Replay.remember(proposal.worker.Name, len(proposal.messages), proposal.turn)
	tools.plan.Messages = append(tools.plan.Messages, proposal.turn)
	tools.proposal = coordinatorProposal{}
}

func (tools *planTools) Review() error {
	messages := tools.plan.Messages
	var err error
	tools.status, err = tools.gateway.reviewDraft(tools.ctx, tools.needs.identity, tools.plan, messages[len(messages)-1], *tools.activity)
	return err
}

func (tools *planTools) Checkpoint(conflict bool) error {
	var reason string
	if conflict {
		reason = tools.policy.ConflictMessage
	}

	var err error
	tools.reply, tools.status, err = tools.gateway.checkpoint(tools.needs.identity, tools.plan, tools.activity, reason)
	return err
}

func (tools *planTools) Finish() error {
	var err error
	tools.reply, tools.status, err = tools.gateway.recordPlan(tools.needs.identity, tools.plan)
	return err
}
