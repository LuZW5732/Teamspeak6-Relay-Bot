package main

import (
	"context"
	"errors"
	"testing"
	"time"

	teamspeak "github.com/honeybbq/teamspeak-go"
)

func TestMuteBotVoice(t *testing.T) {
	calls := 0
	earliestDeadline := time.Now().Add(5 * time.Second)
	muteBotVoice(context.Background(), func(ctx context.Context, opts teamspeak.ClientUpdateOptions) error {
		calls++
		if opts.IsInputMuted == nil || !*opts.IsInputMuted {
			t.Error("expected voice input to be muted")
		}
		if opts.IsOutputMuted == nil || !*opts.IsOutputMuted {
			t.Error("expected voice output to be muted")
		}
		deadline, ok := ctx.Deadline()
		latestDeadline := time.Now().Add(5 * time.Second)
		if !ok || deadline.Before(earliestDeadline) || deadline.After(latestDeadline) {
			t.Errorf("update deadline = %v, set = %t, want between %v and %v", deadline, ok, earliestDeadline, latestDeadline)
		}
		return nil
	})
	if calls != 1 {
		t.Errorf("called update %d times, want 1", calls)
	}
}

func TestMuteBotVoiceUpdateError(t *testing.T) {
	called := false
	muteBotVoice(context.Background(), func(context.Context, teamspeak.ClientUpdateOptions) error {
		called = true
		return errors.New("client update failed")
	})
	if !called {
		t.Error("expected the failing update to be called")
	}
}
