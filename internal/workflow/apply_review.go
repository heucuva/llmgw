package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

const (
	awaitingApproval = "awaiting_approval"
	applying         = "applying"
	denied           = "denied"
)

var errAwaitingApproval = errors.New("apply awaits operator approval")

type ApplyReview struct {
	Step     string         `json:"step"`
	Source   string         `json:"source"`
	Patch    string         `json:"patch"`
	Verify   string         `json:"verify"`
	Rollback bool           `json:"rollback_on_failure"`
	Targets  []reviewTarget `json:"targets"`
	Expires  time.Time      `json:"expires_at"`
	Digest   string         `json:"digest"`
}

type reviewTarget struct {
	Path   string      `json:"path"`
	Mode   fs.FileMode `json:"mode"`
	Before string      `json:"before_sha256"`
	After  string      `json:"after_sha256"`
}

type applyGate struct {
	run     *Run
	history *History
	digest  string
}

func (gate *applyGate) beforeWrite(ctx context.Context, step Step, patch string, targets []*change, result *Result) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	run := gate.run
	if gate.digest == "" {
		expires := time.Now().UTC().Add(time.Duration(step.ApprovalTTL))
		run.Approval = run.review(step, patch, targets, expires)
		run.State = awaitingApproval
		return errAwaitingApproval
	}

	expires := run.Approval.Expires
	if run.review(step, patch, targets, expires).Digest != gate.digest {
		return errors.New("apply targets or proposal changed since review")
	}

	if err := run.checkApproval(gate.digest); err != nil {
		return err
	}

	run.State = applying
	if err := gate.history.save(run); err != nil {
		return err
	}

	result.Approved, gate.digest = gate.digest, ""
	run.State, run.Approval = "running", nil
	if !time.Now().Before(expires) {
		return errors.New("apply review expired before writing")
	}

	return ctx.Err()
}

func (run *Run) review(step Step, patch string, targets []*change, expires time.Time) *ApplyReview {
	review := &ApplyReview{
		Step: step.Name, Source: step.Source, Patch: patch, Verify: step.Verify, Expires: expires,
		Rollback: step.RollbackOnFailure == nil || *step.RollbackOnFailure,
	}
	for _, target := range targets {
		review.Targets = append(review.Targets, reviewTarget{
			Path: target.path, Mode: target.mode,
			Before: fmt.Sprintf("%x", sha256.Sum256(target.before)),
			After:  fmt.Sprintf("%x", sha256.Sum256(target.after)),
		})
	}

	data, _ := json.Marshal([]any{run.ID, run.Directory, run.Definition, review})
	review.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
	return review
}

func (run *Run) checkApproval(digest string) error {
	if run.State != awaitingApproval || run.Approval == nil || digest == "" || run.Approval.Digest != digest {
		return errors.New("expected the current pending apply review digest")
	}

	if !time.Now().Before(run.Approval.Expires) {
		return errors.New("apply review expired; start a new run")
	}

	return nil
}
