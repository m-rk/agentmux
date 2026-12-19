package daemonserver

import (
	"context"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/provision"
)

func TestGetCreateOptionsReturnsTargetHostDefault(t *testing.T) {
	resp, err := New().GetCreateOptions(context.Background(), &pb.GetCreateOptionsRequest{})
	if err != nil {
		t.Fatalf("GetCreateOptions: %v", err)
	}
	if want := provision.DefaultHostName(); resp.DefaultHostName != want {
		t.Fatalf("default host name = %q, want %q", resp.DefaultHostName, want)
	}
}

// TestLockTypingOneAtATime: one SendText at a time per instance, and a caller
// whose time runs out stops waiting.
func TestLockTypingOneAtATime(t *testing.T) {
	s := New()
	unlock, err := s.lockTyping(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if other, err := s.lockTyping(context.Background(), "b"); err != nil {
		t.Fatalf("another instance was held up: %v", err)
	} else {
		other()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.lockTyping(ctx, "a"); err == nil {
		t.Fatal("two held the same instance")
	}
	unlock()
	again, err := s.lockTyping(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	again()
}
