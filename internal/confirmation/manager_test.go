package confirmation

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTokenIsOneTimeAndScoped(t *testing.T) {
	manager := New(Config{})
	token := manager.Issue("terminate_workflow", "argo-ci", "build-123")

	if manager.Consume(token, "another_action", "argo-ci", "build-123") {
		t.Fatal("token must not authorize another action")
	}
	if manager.Consume(token, "terminate_workflow", "other", "build-123") {
		t.Fatal("token must not authorize another namespace")
	}
	if !manager.Consume(token, "terminate_workflow", "argo-ci", "build-123") {
		t.Fatal("expected correctly scoped token to be accepted")
	}
	if manager.Consume(token, "terminate_workflow", "argo-ci", "build-123") {
		t.Fatal("token must only be accepted once")
	}
}

func TestExpiredTokenIsRejected(t *testing.T) {
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	manager := New(Config{TTL: time.Minute, Now: func() time.Time { return now }})
	token := manager.Issue("terminate_workflow", "argo-ci", "build-123")
	now = now.Add(time.Minute)

	if manager.Consume(token, "terminate_workflow", "argo-ci", "build-123") {
		t.Fatal("expired token must be rejected")
	}
}

func TestConcurrentConsumptionAuthorizesExactlyOnce(t *testing.T) {
	manager := New(Config{})
	token := manager.Issue("terminate_workflow", "argo-ci", "build-123")
	var successes atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if manager.Consume(token, "terminate_workflow", "argo-ci", "build-123") {
				successes.Add(1)
			}
		})
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("consumed token %d times", successes.Load())
	}
}
