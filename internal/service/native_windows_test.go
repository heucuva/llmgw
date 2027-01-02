package service

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestServiceSCMDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requests := make(chan svc.ChangeRequest, 1)
	changes := make(chan svc.Status, 4)
	done := make(chan uint32, 1)
	h := supervisor{ctx, func(ctx context.Context, ready func()) error {
		ready()
		<-ctx.Done()
		return nil
	}}
	go func() {
		_, code := h.Execute(nil, requests, changes)
		done <- code
	}()

	for _, want := range []svc.State{svc.StartPending, svc.Running, svc.StopPending} {
		select {
		case status := <-changes:
			if status.State != want {
				t.Fatalf("got %v; want %v", status.State, want)
			}
			if want == svc.Running {
				requests <- svc.ChangeRequest{Cmd: svc.Stop}
			}
		case <-ctx.Done():
			t.Fatal("service drain timed out")
		}
	}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatal("unclean stop", code)
		}
	case <-ctx.Done():
		t.Fatal("service did not exit")
	}
}
