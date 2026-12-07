package main

// T170 (docs/design/branch-protection.md §7): the console keeps trying the
// protected-list conversion until nothing is left, and stops when told to.
import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestConvertUntilDone(t *testing.T) {
	calls := 0
	convertUntilDone(context.Background(), time.Millisecond, func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("gateway down")
		}
		return nil
	})
	if calls != 3 {
		t.Fatalf("kept on until the conversion answered nil: calls = %d, want 3", calls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	calls = 0
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	convertUntilDone(ctx, time.Hour, func(context.Context) error {
		calls++
		return errors.New("gateway down")
	})
	if calls != 1 {
		t.Fatalf("an ended context stops the retrying: calls = %d, want 1", calls)
	}
}
