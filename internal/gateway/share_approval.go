package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/units"
)

const approvalHeader = "X-LLMGW-Approval"

var (
	errApprovalPending = errors.New("sharing approval required")
	errApprovalDenied  = errors.New("sharing approval unavailable or does not match")
	errApprovalFull    = errors.New("sharing approval queue full")
)

type ShareApprovalPolicy struct {
	TTL        units.Duration `json:"ttl"`
	MaxPending int            `json:"max_pending"`
}

type shareChange struct {
	SharedWith []string       `json:"shared_with"`
	Disabled   *bool          `json:"disabled,omitempty"`
	Revision   string         `json:"revision,omitempty"`
	Turns      int            `json:"turns,omitempty"`
	Lifetime   units.Duration `json:"lifetime,omitempty"`
}

type shareApproval struct {
	ID         string      `json:"id"`
	Action     string      `json:"action"`
	Requester  string      `json:"requester"`
	Approver   string      `json:"approver,omitempty"`
	Target     string      `json:"target"`
	Change     shareChange `json:"change"`
	State      string      `json:"state"`
	Expires    time.Time   `json:"expires_at"`
	actorID    string
	reviewerID string
	binding    [sha256.Size]byte
}

type shareApprovals struct {
	mu     sync.Mutex
	policy ShareApprovalPolicy
	items  map[string]shareApproval
	grants map[string]snapshotGrant
}

func (queue *shareApprovals) invalidate(target string) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if target == "" {
		clear(queue.grants)
	}

	for id, approval := range queue.items {
		if target == "" || approval.Target == target {
			delete(queue.items, id)
		}
	}
}

func (queue *shareApprovals) authorize(actor apikey.Entry, target string, flow personalWorkflow, change shareChange, headers []string, entries []apikey.Entry) (shareApproval, error) {
	adding := slices.ContainsFunc(change.SharedWith, func(user string) bool { return !slices.Contains(flow.SharedWith, user) })
	if !adding && len(headers) == 0 {
		return shareApproval{}, nil
	}

	if !adding || len(headers) > 1 {
		return shareApproval{}, errApprovalDenied
	}

	return queue.request(actor, "workflows.share", target, change, flow, headers, entries)
}

func (queue *shareApprovals) request(actor apikey.Entry, action, target string, change shareChange, state any, headers []string, entries []apikey.Entry) (shareApproval, error) {
	if len(headers) > 1 {
		return shareApproval{}, errApprovalDenied
	}

	binding := sha256.Sum256(planJSON([]any{action, target, state, change}))
	queue.mu.Lock()
	defer queue.mu.Unlock()
	now := time.Now()
	if !activeWorkflowKey(entries, actor, now) {
		return shareApproval{}, errApprovalDenied
	}

	if len(headers) == 1 {
		approval, ok := queue.items[headers[0]]
		reviewer := apikey.Entry{Username: approval.Approver, ID: approval.reviewerID}
		if !ok || approval.State != "approved" || actor.ID != approval.actorID || actor.Username != approval.Requester ||
			approval.binding != binding || !approval.Expires.After(now) || !activeWorkflowKey(entries, reviewer, now) {
			return shareApproval{}, errApprovalDenied
		}

		delete(queue.items, approval.ID)
		return approval, nil
	}

	for id, approval := range queue.items {
		requester := apikey.Entry{Username: approval.Requester, ID: approval.actorID}
		reviewer := apikey.Entry{Username: approval.Approver, ID: approval.reviewerID}
		if !approval.Expires.After(now) || !activeWorkflowKey(entries, requester, now) ||
			approval.State == "approved" && !activeWorkflowKey(entries, reviewer, now) {
			delete(queue.items, id)
		} else if actor.ID == approval.actorID && approval.binding == binding {
			return approval, errApprovalPending
		}
	}

	if len(queue.items) >= queue.policy.MaxPending {
		return shareApproval{}, errApprovalFull
	}

	approval := shareApproval{
		ID: rand.Text(), Action: action, Requester: actor.Username, Target: target, Change: change,
		State: "pending", Expires: now.Add(time.Duration(queue.policy.TTL)), actorID: actor.ID, binding: binding,
	}
	queue.items[approval.ID] = approval
	return approval, errApprovalPending
}

func (queue *shareApprovals) review(id string, reviewer apikey.Entry, decision string, audit *operations) (shareApproval, int) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	approval, ok := queue.items[id]
	if !ok || !approval.Expires.After(time.Now()) {
		delete(queue.items, id)
		return shareApproval{}, http.StatusNotFound
	}

	if reviewer.Username == approval.Requester {
		return shareApproval{}, http.StatusForbidden
	}

	if decision != "" {
		if approval.State != "pending" {
			return shareApproval{}, http.StatusConflict
		}

		if audit != nil && audit.ledger != nil {
			if err := audit.ledger.Decision(time.Now(), id, reviewer.Username, decision); err != nil {
				audit.failed.Store(true)
				return shareApproval{}, http.StatusServiceUnavailable
			}
		}
		approval.Approver, approval.reviewerID = reviewer.Username, reviewer.ID
		if decision == "approve" {
			approval.State = "approved"
			queue.items[id] = approval
		} else {
			approval.State = "denied"
			delete(queue.items, id)
		}
	}

	return approval, http.StatusOK
}

func (handler *Handler) reviewShare(out http.ResponseWriter, req *http.Request) {
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var input struct {
		Decision string `json:"decision"`
	}
	if req.Method == http.MethodPost {
		handler.mu.Lock()
		limit := handler.router.workers.runtime.RequestBytes
		handler.mu.Unlock()
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(limit)))
		if err != nil || codec.Decode(data, &input) != nil || input.Decision != "approve" && input.Decision != "deny" {
			writeError(out, http.StatusBadRequest, "expected an approve or deny decision")
			return
		}
	}

	approval, status := handler.shares.review(req.PathValue("id"), entry, input.Decision, handler.operations)
	if status != http.StatusOK {
		writeError(out, status, "approval unavailable")
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(approval)
}
