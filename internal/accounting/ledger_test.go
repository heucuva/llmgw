package accounting

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func TestEncryptedLimits(t *testing.T) {
	dir := t.TempDir()
	p := Policy{Vault: apikey.Config{Vault: filepath.Join(dir, "ledger"), UnlockFile: filepath.Join(dir, "unlock")}, Days: 32, Reserve: 1, Limits: []Limit{
		{Window: "day", User: "private-user", Attempts: 2, AlertPercent: 50},
		{Window: "month", Provider: "provider", Spend: 2},
	}}
	if err := p.Init("USD"); err != nil {
		t.Fatal(err)
	}
	l, err := p.Open("USD")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 23, 59, 0, 0, time.UTC)
	first, err := l.Reserve(now, "run", "private-user", "provider", "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(now, first, Totals{Estimated: 0.5, Tokens: 4}); err != nil {
		t.Fatal(err)
	}
	second, err := l.Reserve(now, "run", "private-user", "provider", "two")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(now, second, Totals{MissingUsage: 1}); err != nil {
		t.Fatal(err)
	}
	if err := l.Decision(now, "approval", "reviewer", "deny"); err != nil {
		t.Fatal(err)
	}
	l, err = p.Open("USD")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(now, "run", "private-user", "other", "model"); !errors.Is(err, ErrBudget) {
		t.Fatal("daily limit not enforced")
	}
	next := now.Add(time.Hour)
	if _, err := l.Reserve(next, "run", "other", "provider", "model"); !errors.Is(err, ErrBudget) {
		t.Fatal("monthly unknown reservation lost")
	}
	report, err := l.Report(next, true)
	if err != nil || report.Month.Held != 1 || report.Month.Estimated != .5 || report.Day.Calls != 0 || len(report.Receipts) != 3 {
		t.Fatal(report, err)
	}
	var admitted atomic.Int32
	var group sync.WaitGroup
	for range 6 {
		group.Go(func() {
			if _, err := l.Reserve(next, "new", "private-user", "other", "model"); err == nil {
				admitted.Add(1)
			} else if !errors.Is(err, ErrBudget) {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if admitted.Load() != 2 {
		t.Fatal("concurrent oversubscription")
	}
	data, err := os.ReadFile(p.Vault.AssistantStatePath())
	if err != nil || bytes.Contains(data, []byte("private-user")) {
		t.Fatal("unprotected ledger")
	}
	report, err = l.Report(next.AddDate(0, 2, 0), true)
	if err != nil || len(report.Receipts) != 0 {
		t.Fatal("retention not enforced")
	}
}
