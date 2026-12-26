package automation

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/inventory"
	"github.com/nuxencs/seigo/internal/secrets"
	syncdomain "github.com/nuxencs/seigo/internal/sync"
	"github.com/rs/zerolog"
)

func TestPollingCanBeTurnedOff(t *testing.T) {
	for _, test := range []struct {
		poll  time.Duration
		valid bool
	}{
		{PollDisabled, true}, {MinimumPollInterval, true}, {MaximumPollInterval, true},
		{time.Minute, false}, {MaximumPollInterval + time.Second, false}, {-time.Minute, false},
	} {
		err := ValidateSettings(Settings{PollInterval: test.poll, ReconcileInterval: DefaultReconcileInterval})
		if (err == nil) != test.valid {
			t.Errorf("poll interval %s: error = %v, want valid = %t", test.poll, err, test.valid)
		}
	}
}

func TestScheduleWithoutPollingOnlyRunsFullChecks(t *testing.T) {
	repository := newTestRepository()
	repository.settings = Settings{PollInterval: PollDisabled, ReconcileInterval: 40 * time.Millisecond}
	reconciler := &scheduleReconciler{}
	service := NewService(repository, reconciler, nil, nil, zerolog.Nop())
	ctx, cancel := context.WithCancel(t.Context())
	go service.schedule(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for reconciler.fullCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if reconciler.fullCalls.Load() < 2 {
		t.Fatalf("full checks = %d, want the schedule to keep running them", reconciler.fullCalls.Load())
	}
	if reconciler.pollCalls.Load() != 0 {
		t.Fatalf("polls = %d, want none while polling is off", reconciler.pollCalls.Load())
	}
}

type scheduleReconciler struct {
	fullCalls, pollCalls atomic.Int32
}

func (reconciler *scheduleReconciler) Reconcile(context.Context) (syncdomain.ReconcileReport, error) {
	reconciler.fullCalls.Add(1)
	return syncdomain.ReconcileReport{ScanMode: "full"}, nil
}

func (reconciler *scheduleReconciler) ReconcilePoll(context.Context) (syncdomain.ReconcileReport, error) {
	reconciler.pollCalls.Add(1)
	return syncdomain.ReconcileReport{ScanMode: "poll"}, nil
}

func TestStatusFollowsFullCheckIntervalWhenPollingIsOff(t *testing.T) {
	service := NewService(newTestRepository(), nil, nil, nil, zerolog.Nop())
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	settings := Settings{PollInterval: PollDisabled, ReconcileInterval: 12 * time.Hour}
	started := now.Add(-20 * time.Hour)
	status := service.status(settings, []Run{{State: "completed", StartedAt: started}})
	if status.State != "healthy" {
		t.Fatalf("state = %q, want healthy 20 hours after a check that repeats every 12 hours", status.State)
	}
	if status.NextCheckAt != nil {
		t.Fatalf("next check = %v, want none while the scheduler is not running", status.NextCheckAt)
	}
	status = service.status(settings, []Run{{State: "completed", StartedAt: now.Add(-37 * time.Hour)}})
	if status.State != "degraded" {
		t.Fatalf("state = %q, want degraded after three missed full checks", status.State)
	}
}

func TestNextCheckIsTheSchedulersDeadline(t *testing.T) {
	repository := newTestRepository()
	repository.settings = Settings{PollInterval: PollDisabled, ReconcileInterval: 12 * time.Hour}
	service := NewService(repository, &scheduleReconciler{}, nil, nil, zerolog.Nop())
	now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	// The clock runs a fraction of a second ahead; the status reports whole seconds.
	service.now = func() time.Time { return time.Unix(0, clock.Load()).UTC().Add(222637283 * time.Nanosecond) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	service.lifecycleCtx = ctx
	go service.schedule(ctx)
	nextCheck := func() *time.Time {
		t.Helper()
		status, err := service.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return status.NextCheckAt
	}
	waitFor := func(want time.Time, what string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if got := nextCheck(); got != nil && got.Equal(want) {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("next check = %v, want %s at %s", got, what, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	fullCheck := now.Add(12 * time.Hour)
	waitFor(fullCheck, "the full check")

	// Three hours later a webhook starts a check. The scheduled one stays where it is.
	clock.Store(now.Add(3 * time.Hour).UnixNano())
	if _, err := service.runAcquired(ctx, reconcileRequest{trigger: TriggerWebhook}); err != nil {
		t.Fatal(err)
	}
	if got := nextCheck(); got == nil || !got.Equal(fullCheck) {
		t.Fatalf("next check after a webhook run = %v, want it unchanged at %s", got, fullCheck)
	}

	// A failed check schedules a retry, which is then the next check.
	service.updateRetry(true, true)
	waitFor(now.Add(3*time.Hour+retryDelays[0]), "the retry")

	// Saving the schedule restarts both timers from now.
	clock.Store(now.Add(4 * time.Hour).UnixNano())
	if _, err := service.UpdateSettings(ctx, Settings{PollInterval: 30 * time.Minute, ReconcileInterval: 6 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	service.setDeadline(&service.retryDeadline, 0)
	waitFor(now.Add(4*time.Hour+30*time.Minute), "the poll")

	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for nextCheck() != nil {
		if time.Now().After(deadline) {
			t.Fatal("a stopped scheduler still reports a next check")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type countingReconciler struct {
	fullCalls atomic.Int32
	report    syncdomain.ReconcileReport
}

func (reconciler *countingReconciler) Reconcile(context.Context) (syncdomain.ReconcileReport, error) {
	reconciler.fullCalls.Add(1)
	return reconciler.report, nil
}

func TestLibraryWebhooksAreCollectedIntoOneFullCheck(t *testing.T) {
	reconciler := &countingReconciler{}
	repository := newTestRepository()
	service := NewService(repository, reconciler, nil, nil, zerolog.Nop())
	service.lifecycleCtx = t.Context()
	service.deferredQuiet, service.deferredMaximum = 30*time.Millisecond, time.Second
	t.Cleanup(service.cancelProgress)
	added := parseWebhook("jellyfin", "application/json", []byte(`{"NotificationType":"ItemAdded","ItemType":"Episode","ItemId":"a"}`))
	for range 6 {
		service.queueWebhook(added)
		time.Sleep(5 * time.Millisecond)
	}
	if reconciler.fullCalls.Load() != 0 {
		t.Fatal("a library event started a full check before the stream went quiet")
	}
	deadline := time.Now().Add(2 * time.Second)
	for reconciler.fullCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if calls := reconciler.fullCalls.Load(); calls != 1 {
		t.Fatalf("full checks = %d, want exactly one for six events", calls)
	}
	runs, _ := repository.ListAutomationRuns(t.Context(), 10)
	if len(runs) != 1 || runs[0].Context.WebhookEvents != 6 || runs[0].Context.FallbackReason != "library_event" {
		t.Fatalf("runs = %+v, want one run that counts six library events", runs)
	}
}

func TestLibraryWebhooksDoNotWaitForeverWhileEventsKeepArriving(t *testing.T) {
	reconciler := &countingReconciler{}
	service := NewService(newTestRepository(), reconciler, nil, nil, zerolog.Nop())
	service.lifecycleCtx = t.Context()
	service.deferredQuiet, service.deferredMaximum = 60*time.Millisecond, 150*time.Millisecond
	t.Cleanup(service.cancelProgress)
	added := parseWebhook("plex", "application/json", []byte(`{"event":"library.new","Metadata":{"type":"movie"}}`))
	started := time.Now()
	for reconciler.fullCalls.Load() == 0 && time.Since(started) < 2*time.Second {
		service.queueWebhook(added)
		time.Sleep(10 * time.Millisecond)
	}
	if elapsed := time.Since(started); reconciler.fullCalls.Load() == 0 || elapsed > 1900*time.Millisecond {
		t.Fatalf("full check after %s (calls %d), want it bounded by the maximum wait", elapsed, reconciler.fullCalls.Load())
	}
}

func TestProgressWebhooksCanBeIgnored(t *testing.T) {
	service := NewService(newTestRepository(), nil, nil, nil, zerolog.Nop())
	service.Configure(Options{ProgressInterval: -1})
	service.runGate <- struct{}{}
	t.Cleanup(service.cancelProgress)
	progress := parseWebhook("emby", "application/json", []byte(`{"Event":"playback.start","User":{"Id":"u"},"Item":{"Id":"1","Type":"Movie"}}`))
	service.queueWebhook(progress)
	if len(service.progress) != 0 || service.pendingRequest != nil {
		t.Fatal("an ignored progress event was queued")
	}
	stop := parseWebhook("emby", "application/json", []byte(`{"Event":"playback.stop","User":{"Id":"u"},"Item":{"Id":"1","Type":"Movie"}}`))
	service.queueWebhook(stop)
	if service.pendingRequest == nil || len(service.pendingRequest.hints) != 1 {
		t.Fatalf("the stop event was not queued: %+v", service.pendingRequest)
	}
}

func TestFixedProgressIntervalKeepsItsDeadline(t *testing.T) {
	reconciler := &blockingReconciler{started: make(chan struct{}, 4), release: make(chan struct{}, 4)}
	service := NewService(newTestRepository(), reconciler, nil, nil, zerolog.Nop())
	service.Configure(Options{ProgressInterval: 60 * time.Millisecond})
	service.lifecycleCtx = t.Context()
	t.Cleanup(service.cancelProgress)
	progress := parseWebhook("jellyfin", "application/json", []byte(`{"NotificationType":"UserDataSaved","SaveReason":"PlaybackProgress","UserId":"alex","ItemId":"episode","ItemType":"Episode"}`))
	started := time.Now()
	// Events keep arriving faster than the interval; the batch must still end.
	for range 5 {
		service.queueWebhook(progress)
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-reconciler.started:
	case <-time.After(time.Second):
		t.Fatal("the progress batch never started a refresh")
	}
	// The lower bound proves the batch waited; the upper bound is loose for slow machines.
	if elapsed := time.Since(started); elapsed < 50*time.Millisecond || elapsed > 900*time.Millisecond {
		t.Fatalf("refresh after %s, want about one fixed interval after the first event", elapsed)
	}
	reconciler.release <- struct{}{}
}

func TestFailureStreakOnlyEndsWithACompleteCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	service := NewService(newTestRepository(), nil, nil, nil, zerolog.Nop())
	service.lifecycleCtx = ctx

	service.updateRetry(true, true)
	if service.failureCount != 1 || !service.retryScheduled {
		t.Fatalf("after a failed check: streak %d, retry scheduled %t", service.failureCount, service.retryScheduled)
	}
	// More failures while the retry waits must not lengthen the streak.
	service.updateRetry(true, false)
	service.updateRetry(true, false)
	if service.failureCount != 1 {
		t.Fatalf("streak = %d after failures during a pending retry, want 1", service.failureCount)
	}
	// A webhook for one item succeeded; the failed server was not checked.
	service.updateRetry(false, false)
	if service.failureCount != 1 {
		t.Fatalf("streak = %d after a targeted success, want it kept", service.failureCount)
	}
	service.updateRetry(false, true)
	if service.failureCount != 0 {
		t.Fatalf("streak = %d after a complete check succeeded, want 0", service.failureCount)
	}
	if last := retryDelays[len(retryDelays)-1]; last != time.Hour {
		t.Fatalf("longest retry delay = %s, want one hour", last)
	}
}

type libraryFilterReconciler struct{ countingReconciler }

func (*libraryFilterReconciler) WebhookEligible(_ context.Context, hint syncdomain.PlaybackRefreshHint) (bool, error) {
	return hint.LibraryRemoteID != "16", nil
}

func TestLibraryWebhookForExcludedLibraryIsDropped(t *testing.T) {
	manager, err := secrets.LoadOrCreate(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := manager.Seal("test-credential", webhookPurpose("server"))
	if err != nil {
		t.Fatal(err)
	}
	repository := webhookRepository{newTestRepository(), WebhookCredential{EncryptedSecret: sealed}}
	service := NewService(repository, &libraryFilterReconciler{}, nil, manager, zerolog.Nop())
	service.runGate <- struct{}{}
	t.Cleanup(service.cancelProgress)
	accept := func(payload string) {
		t.Helper()
		if err := service.AcceptWebhook(t.Context(), "server", "test-credential", "application/json", []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	accept(`{"event":"library.new","Metadata":{"type":"episode","librarySectionID":16}}`)
	accept(`{"event":"media.scrobble","Account":{"title":"Alex"},"Metadata":{"ratingKey":"1","type":"episode","librarySectionID":16}}`)
	if service.deferred != nil || service.pendingRequest != nil {
		t.Fatal("an event for an excluded library was queued")
	}
	accept(`{"event":"library.new","Metadata":{"type":"episode","librarySectionID":4}}`)
	if service.deferred == nil {
		t.Fatal("an event for a synchronized library was dropped")
	}
}

type pruningRepository struct {
	*testRepository
	cutoff atomic.Int64
}

func (repository *pruningRepository) PruneAutomationRuns(_ context.Context, before time.Time) (int64, error) {
	repository.cutoff.Store(before.Unix())
	return 3, nil
}

func TestRunHistoryIsPrunedAfterAScheduledFullCheck(t *testing.T) {
	repository := &pruningRepository{testRepository: newTestRepository()}
	service := NewService(repository, resultReconciler{report: syncdomain.ReconcileReport{ScanMode: "full"}}, nil, nil, zerolog.Nop())
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }

	if _, err := service.runAcquired(t.Context(), reconcileRequest{trigger: TriggerReconcile}); err != nil {
		t.Fatal(err)
	}
	if repository.cutoff.Load() != 0 {
		t.Fatal("history was pruned although no retention is configured")
	}
	service.Configure(Options{RunRetention: 90 * 24 * time.Hour})
	if _, err := service.runAcquired(t.Context(), reconcileRequest{trigger: TriggerWebhook}); err != nil {
		t.Fatal(err)
	}
	if repository.cutoff.Load() != 0 {
		t.Fatal("a webhook run pruned the history")
	}
	if _, err := service.runAcquired(t.Context(), reconcileRequest{trigger: TriggerReconcile}); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-90 * 24 * time.Hour).Unix(); repository.cutoff.Load() != want {
		t.Fatalf("cutoff = %d, want %d", repository.cutoff.Load(), want)
	}
}

func TestDegradedRunSchedulesOneRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	service := NewService(newTestRepository(), resultReconciler{report: syncdomain.ReconcileReport{
		ScanMode: "full", Failed: 1, Issues: []inventory.ScanIssue{{Message: "server is down"}},
	}}, nil, nil, zerolog.Nop())
	service.lifecycleCtx = ctx
	for range 3 {
		if _, err := service.runAcquired(ctx, reconcileRequest{trigger: TriggerWebhook}); err != nil {
			t.Fatal(err)
		}
	}
	if service.failureCount != 1 || !service.retryScheduled {
		t.Fatalf("streak %d, retry scheduled %t; want one pending retry", service.failureCount, service.retryScheduled)
	}
}
