package storage

import (
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/automation"
)

func TestRunHistoryPruningKeepsRecentAndRunningRuns(t *testing.T) {
	testDatabases(t, func(t *testing.T, databaseURL string) {
		ctx := t.Context()
		store, err := Open(ctx, databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		now := time.Unix(1_800_000_000, 0).UTC()
		for _, run := range []automation.Run{
			{ID: "old-done", Trigger: automation.TriggerWebhook, State: "completed", StartedAt: now.Add(-100 * 24 * time.Hour)},
			{ID: "old-failed", Trigger: automation.TriggerRetry, State: "failed", StartedAt: now.Add(-95 * 24 * time.Hour)},
			{ID: "old-running", Trigger: automation.TriggerReconcile, State: "running", StartedAt: now.Add(-91 * 24 * time.Hour)},
			{ID: "recent", Trigger: automation.TriggerReconcile, State: "completed", StartedAt: now.Add(-24 * time.Hour)},
		} {
			state := run.State
			run.State = "running"
			if err := store.CreateAutomationRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			if state != "running" {
				run.State = state
				completed := run.StartedAt.Add(time.Second)
				run.CompletedAt = &completed
				if err := store.CompleteAutomationRun(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
		}
		removed, err := store.PruneAutomationRuns(ctx, now.Add(-90*24*time.Hour))
		if err != nil || removed != 2 {
			t.Fatalf("PruneAutomationRuns() = %d, %v; want 2", removed, err)
		}
		runs, err := store.ListAutomationRuns(ctx, 10)
		if err != nil || len(runs) != 2 || runs[0].ID != "recent" || runs[1].ID != "old-running" {
			t.Fatalf("remaining runs = %+v, %v", runs, err)
		}
	})
}
