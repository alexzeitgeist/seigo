package sync_test

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/providers"
	syncdomain "github.com/nuxencs/seigo/internal/sync"
)

// These tests cover what must hold when something goes wrong around a write
// or when an event arrives before the inventory knows its item. Two of them
// reproduce defects found in a review of the deployed fork:
// TestHouseholdRepairsAWriteTheServerDidNotApply and
// TestHouseholdPropagatesTheFirstEventForNewMedia.

// settledHousehold is a household after its initial sync and a first full check.
func settledHousehold(t *testing.T) *household {
	t.Helper()
	model := newHousehold(t, smallHousehold)
	if _, err := model.inventory.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mutations := model.initialSync(t, 0); len(mutations) != 0 {
		t.Fatalf("initial sync planned %d mutations for servers that agree", len(mutations))
	}
	if report, err := model.sync.Reconcile(t.Context()); err != nil || report.Writes != 0 || report.Failed != 0 {
		t.Fatalf("first reconcile = %+v, %v", report, err)
	}
	return model
}

func userHint(model *household, kind providers.Kind, account int, key string) []syncdomain.PlaybackRefreshHint {
	switch kind {
	case providers.Plex:
		return []syncdomain.PlaybackRefreshHint{{ConnectionID: model.plexConnection.ID, AccountName: householdName(account), RemoteItemID: plexRatingKey(key), LibraryRemoteID: model.plex.libraryOf(key)}}
	case providers.Jellyfin:
		return []syncdomain.PlaybackRefreshHint{{ConnectionID: model.jellyfinConnection.ID, AccountRemoteID: "u" + string(rune('0'+account)), RemoteItemID: key}}
	default:
		return []syncdomain.PlaybackRefreshHint{{ConnectionID: model.embyConnection.ID, AccountRemoteID: "u" + string(rune('0'+account)), RemoteItemID: key}}
	}
}

func unfinishedGroups(t *testing.T, model *household) int {
	t.Helper()
	groups, err := model.store.PendingPropagationGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(groups)
}

func minutesAgo(minutes int) int64 {
	return time.Now().Add(-time.Duration(minutes) * time.Minute).Unix()
}

func TestHouseholdRepairsAWriteTheServerDidNotApply(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// member1 finished a film on Jellyfin. Emby answers the write with success
	// and does not apply it.
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
	model.emby.dropNextWatched.Store(true)
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Writes != 1 || report.Failed != 1 || !model.plex.get(1, "m5").watched || model.emby.get(1, "m5").watched {
		t.Fatalf("webhook run = %+v, plex %+v, emby %+v; want Plex written and Emby reported as failed", report, model.plex.get(1, "m5"), model.emby.get(1, "m5"))
	}
	if len(report.Issues) != 1 || !strings.Contains(report.Issues[0].Message, "still reports unwatched") {
		t.Fatalf("issues = %+v, want one that names the state Emby still has", report.Issues)
	}
	if unfinishedGroups(t, model) != 1 {
		t.Fatal("the write that was not applied is not kept as unfinished")
	}

	for scan := 1; scan <= 2; scan++ {
		repaired, err := model.sync.Reconcile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wantWrites := 0
		if scan == 1 {
			wantWrites = 1
		}
		if repaired.Writes != wantWrites || repaired.Failed != 0 || repaired.Conflicts != 0 {
			t.Fatalf("full check %d = %+v, want %d writes and no failure", scan, repaired, wantWrites)
		}
	}
	if !model.emby.get(1, "m5").watched {
		t.Error("a dropped write was not repaired by either full scan")
	}
	if unfinishedGroups(t, model) != 0 {
		t.Error("the repaired write is still recorded as unfinished")
	}
}

func TestHouseholdSettlesAWriteItCouldNotConfirm(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// Emby applies the write, but the read that should confirm it fails.
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
	model.emby.failReadAfterWrite.Store(true)
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Writes != 1 || report.Failed != 1 || !model.emby.get(1, "m5").watched {
		t.Fatalf("webhook run = %+v, emby %+v; want the unconfirmed write reported as failed", report, model.emby.get(1, "m5"))
	}
	if !strings.Contains(report.Issues[0].Message, "could not be confirmed") {
		t.Fatalf("issue = %q, want it to say that the change could not be confirmed", report.Issues[0].Message)
	}

	// The next full check finds Emby in the wanted state: nothing is written
	// again, the state counts as the echo of the write, and the record is settled.
	cost := model.measure(func() {
		settled, err := model.sync.Reconcile(ctx)
		if err != nil || settled.Writes != 0 || settled.Failed != 0 || settled.Conflicts != 0 {
			t.Fatalf("full check = %+v, %v; want nothing to do", settled, err)
		}
	})
	if cost.providerWrites != 0 {
		t.Fatalf("the full check wrote %d times although Emby already held the state", cost.providerWrites)
	}
	if unfinishedGroups(t, model) != 0 {
		t.Fatal("the write is still recorded as unfinished")
	}
	if again, err := model.sync.Reconcile(ctx); err != nil || again.Observed != 0 || again.Writes != 0 {
		t.Fatalf("second full check = %+v, %v; want no further observation", again, err)
	}
}

func TestHouseholdDoesNotOverwriteAChangeItHasNotSeen(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// A write to Emby for member1 stays unfinished.
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
	model.emby.dropNextWatched.Store(true)
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Failed != 1 {
		t.Fatalf("webhook run = %+v, %v", report, err)
	}
	// Before seigo tries again, member1 starts the film once more on Emby.
	// No event about it reaches seigo.
	resumed := householdState{positionMS: 1_200_000, lastPlayed: time.Now().Unix()}
	model.emby.set(1, "m5", resumed)

	// An event of another person starts the next run, which retries the
	// unfinished write as well.
	model.plex.set(2, "e4", householdState{positionMS: 420_000, lastPlayed: minutesAgo(5)})
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Plex, 2, "e4"))
	if err != nil || report.Failed != 0 || report.Conflicts != 0 || report.Active != 0 {
		t.Fatalf("next run = %+v, %v", report, err)
	}
	if got := model.emby.get(1, "m5"); got.watched || got.positionMS != resumed.positionMS {
		t.Fatalf("Emby m5 = %+v; the retry replaced a newer action that seigo had not seen", got)
	}
	// The newer action was then weighed like any other: it is the latest, so
	// the other servers follow it.
	for name, server := range map[string]*householdServer{"plex": model.plex, "jellyfin": model.jellyfin} {
		if got := server.get(1, "m5"); got.watched || got.positionMS != resumed.positionMS {
			t.Errorf("%s m5 = %+v, want the position member1 resumed at on Emby", name, got)
		}
	}
	if model.jellyfin.get(2, "e4").positionMS != 420_000 || model.emby.get(2, "e4").positionMS != 420_000 {
		t.Error("the other person's event was not synchronized in the same run")
	}
	if unfinishedGroups(t, model) != 0 {
		t.Error("the superseded write is still recorded as unfinished")
	}
}

func TestHouseholdPausesWritesAServerKeepsIgnoring(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	var ahead atomic.Int64
	model.sync.SetClock(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
	// check runs a full check and returns it with the requests it sent to Emby.
	check := func() (syncdomain.ReconcileReport, int64, int64) {
		t.Helper()
		requests, writes := model.emby.counters()
		report, err := model.sync.Reconcile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		afterRequests, afterWrites := model.emby.counters()
		return report, afterRequests - requests, afterWrites - writes
	}
	_, scanRequests, _ := check()

	// Emby accepts every "mark watched" and applies none of them.
	model.emby.dropWatched.Store(true)
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Writes != 1 || report.Failed != 1 {
		t.Fatalf("event run = %+v, %v; want Plex written and Emby failed", report, err)
	}
	// The next run repeats the write once: that repairs a single lost request.
	if report, _, writes := check(); writes != 1 || report.Failed != 1 {
		t.Fatalf("second attempt = %+v with %d Emby writes; want one more failed write", report, writes)
	}
	// After two changes in a row that Emby did not apply, it is left alone for
	// a while. Such a run is not degraded, so no retry follows it, and it
	// sends Emby nothing beyond the scan.
	report, requests, writes := check()
	if writes != 0 || report.Failed != 0 || report.Active != 1 {
		t.Fatalf("run during the pause = %+v with %d Emby writes; want the write deferred", report, writes)
	}
	if requests != scanRequests {
		t.Fatalf("a run with a paused write sent Emby %d requests, a scan alone sends %d", requests, scanRequests)
	}
	if unfinishedGroups(t, model) != 1 {
		t.Fatal("the paused write is not kept as unfinished")
	}
	// Ten minutes later it is tried again, and then not for an hour.
	ahead.Store(int64(11 * time.Minute))
	if report, _, writes := check(); writes != 1 || report.Failed != 1 {
		t.Fatalf("attempt after the pause = %+v with %d Emby writes; want one failed write", report, writes)
	}
	ahead.Store(int64(50 * time.Minute))
	if report, _, writes := check(); writes != 0 || report.Failed != 0 || report.Active != 1 {
		t.Fatalf("run during the longer pause = %+v with %d Emby writes; want the write deferred", report, writes)
	}
	// Emby works again. After the hour the write goes through, and nothing is
	// left over.
	model.emby.dropWatched.Store(false)
	ahead.Store(int64(72 * time.Minute))
	if report, _, writes := check(); writes != 1 || report.Writes != 1 || report.Failed != 0 || report.Active != 0 {
		t.Fatalf("attempt after Emby recovered = %+v with %d Emby writes; want the write confirmed", report, writes)
	}
	if !model.emby.get(1, "m5").watched || unfinishedGroups(t, model) != 0 {
		t.Fatal("the write was not finished after Emby recovered")
	}
	// The confirmed write ended the streak: when Emby later loses one request
	// for the same film, it is repeated at once again.
	model.jellyfin.set(1, "m5", householdState{})
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Writes != 2 || report.Failed != 0 {
		t.Fatalf("unwatched event = %+v, %v", report, err)
	}
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: time.Now().Unix()})
	model.emby.dropNextWatched.Store(true)
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Failed != 1 {
		t.Fatalf("event run = %+v, %v", report, err)
	}
	if report, _, writes := check(); writes != 1 || report.Writes != 1 || report.Failed != 0 || !model.emby.get(1, "m5").watched {
		t.Fatalf("repair = %+v with %d Emby writes; want the lost write repeated at once", report, writes)
	}
}

func TestHouseholdComesBackToAPausedWriteWithoutAScan(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	var ahead atomic.Int64
	model.sync.SetClock(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
	// Two changes in a row that Emby does not apply start a pause for the film.
	model.emby.dropWatched.Store(true)
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Failed != 1 {
		t.Fatalf("event run = %+v, %v", report, err)
	}
	if report, err := model.sync.Reconcile(ctx); err != nil || report.Failed != 1 {
		t.Fatalf("second attempt = %+v, %v", report, err)
	}
	model.emby.dropWatched.Store(false)
	// During the pause member1 starts the film again on Jellyfin. Plex follows;
	// the change for Emby waits, although nothing was sent for it yet.
	resumed := householdState{positionMS: 900_000, lastPlayed: time.Now().Unix()}
	model.jellyfin.set(1, "m5", resumed)
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5"))
	if err != nil || report.Writes != 1 || report.Active != 1 || report.Failed != 0 {
		t.Fatalf("event during the pause = %+v, %v; want Plex written and Emby deferred", report, err)
	}
	if model.plex.get(1, "m5").positionMS != resumed.positionMS || model.emby.get(1, "m5") != (householdState{}) {
		t.Fatalf("plex %+v, emby %+v", model.plex.get(1, "m5"), model.emby.get(1, "m5"))
	}
	// After the pause, an event about something else is enough to finish it.
	ahead.Store(int64(11 * time.Minute))
	model.plex.set(2, "e4", householdState{positionMS: 420_000, lastPlayed: minutesAgo(5)})
	report, err = model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Plex, 2, "e4"))
	if err != nil || report.Failed != 0 || report.Active != 0 {
		t.Fatalf("event after the pause = %+v, %v", report, err)
	}
	if got := model.emby.get(1, "m5"); got.watched || got.positionMS != resumed.positionMS {
		t.Fatalf("Emby m5 = %+v; the deferred change was not sent after the pause", got)
	}
	if unfinishedGroups(t, model) != 0 {
		t.Fatal("the deferred change is still recorded as unfinished")
	}
}

func TestHouseholdEndsAPauseWhenTheDestinationHoldsTheState(t *testing.T) {
	for name, byScan := range map[string]bool{"found by a scan": true, "found by the read before the write": false} {
		t.Run(name, func(t *testing.T) {
			model := settledHousehold(t)
			ctx := t.Context()
			var ahead atomic.Int64
			model.sync.SetClock(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
			// Two changes in a row that Emby does not apply start a pause.
			model.emby.dropWatched.Store(true)
			model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
			if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Failed != 1 {
				t.Fatalf("event run = %+v, %v", report, err)
			}
			if report, err := model.sync.Reconcile(ctx); err != nil || report.Failed != 1 {
				t.Fatalf("second attempt = %+v, %v", report, err)
			}
			model.emby.dropWatched.Store(false)
			// member1 marks the film on Emby by hand. No event about it arrives.
			model.emby.set(1, "m5", householdState{watched: true, lastPlayed: time.Now().Unix()})
			cost := model.measure(func() {
				var report syncdomain.ReconcileReport
				var err error
				if byScan {
					report, err = model.sync.Reconcile(ctx)
				} else {
					// After the pause, the run of another person's event comes back
					// to the write and finds nothing left to do.
					ahead.Store(int64(11 * time.Minute))
					model.plex.set(2, "e4", householdState{positionMS: 420_000, lastPlayed: minutesAgo(5)})
					report, err = model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Plex, 2, "e4"))
				}
				if err != nil || report.Failed != 0 || report.Active != 0 || report.Conflicts != 0 {
					t.Fatalf("run = %+v, %v; want the write settled", report, err)
				}
			})
			if wantWrites := map[bool]int64{true: 0, false: 2}[byScan]; cost.providerWrites != wantWrites {
				t.Fatalf("%d provider writes, want %d: Emby already held the state", cost.providerWrites, wantWrites)
			}
			if unfinishedGroups(t, model) != 0 {
				t.Fatal("the write is still recorded as unfinished")
			}
			// The streak is over: the next request that Emby loses for the same
			// film is repeated at once.
			model.jellyfin.set(1, "m5", householdState{})
			model.emby.dropNextUnwatched.Store(true)
			if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Writes != 1 || report.Failed != 1 {
				t.Fatalf("unwatched event = %+v, %v; want Plex written and Emby failed", report, err)
			}
			if report, err := model.sync.Reconcile(ctx); err != nil || report.Writes != 1 || report.Failed != 0 || model.emby.get(1, "m5").watched {
				t.Fatalf("repair = %+v, %v, emby %+v; want the lost write repeated at once", report, err, model.emby.get(1, "m5"))
			}
		})
	}
}

func TestHouseholdDoesNotPauseForAServerItCannotRead(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// Twice in a row Emby loses the request and cannot be read afterwards, as
	// in an outage. That says something about the server, not about the film:
	// once Emby answers again, the change must not wait.
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: minutesAgo(10)})
	for attempt := 1; attempt <= 2; attempt++ {
		model.emby.dropNextWatched.Store(true)
		model.emby.failReadAfterWrite.Store(true)
		var report syncdomain.ReconcileReport
		var err error
		if attempt == 1 {
			report, err = model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5"))
		} else {
			report, err = model.sync.Reconcile(ctx)
		}
		if err != nil || report.Failed != 1 || !strings.Contains(report.Issues[0].Message, "could not be confirmed") {
			t.Fatalf("attempt %d = %+v, %v; want a change that could not be confirmed", attempt, report, err)
		}
	}
	report, err := model.sync.Reconcile(ctx)
	if err != nil || report.Writes != 1 || report.Failed != 0 || report.Active != 0 || !model.emby.get(1, "m5").watched {
		t.Fatalf("next run = %+v, %v; want the change sent at once", report, err)
	}
}

func TestHouseholdFollowsAServerThatTurnsALatePositionIntoWatched(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	model.plex.finishLate.Store(true)
	// member1 stopped a film on Jellyfin at 95 percent. Emby takes the
	// position; Plex makes "watched" of it.
	model.jellyfin.set(1, "m5", householdState{positionMS: 5_700_000, lastPlayed: minutesAgo(10)})
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5"))
	if err != nil || report.Writes != 1 || report.Failed != 1 {
		t.Fatalf("event run = %+v, %v; want Emby written and Plex reported", report, err)
	}
	if !strings.Contains(report.Issues[0].Message, "reports watched instead") {
		t.Fatalf("issue = %q, want it to name the state Plex made of the change", report.Issues[0].Message)
	}
	// The write is not repeated. What Plex holds now is its latest state for
	// this film, so the other servers follow it.
	cost := model.measure(func() {
		report, err = model.sync.Reconcile(ctx)
	})
	if err != nil || report.Writes != 2 || report.Failed != 0 || report.Conflicts != 0 {
		t.Fatalf("next run = %+v, %v; want Jellyfin and Emby to follow Plex", report, err)
	}
	if cost.providerWrites != 2 {
		t.Fatalf("%d provider writes, want 2: the change Plex cannot hold must not be sent again", cost.providerWrites)
	}
	for name, server := range map[string]*householdServer{"plex": model.plex, "jellyfin": model.jellyfin, "emby": model.emby} {
		if !server.get(1, "m5").watched {
			t.Errorf("%s m5 = %+v, want watched", name, server.get(1, "m5"))
		}
	}
	if unfinishedGroups(t, model) != 0 {
		t.Error("the change Plex could not hold is still recorded as unfinished")
	}
	if again, err := model.sync.Reconcile(ctx); err != nil || again.Writes != 0 || again.Observed != 0 || again.Failed != 0 {
		t.Fatalf("following run = %+v, %v; want nothing left to do", again, err)
	}
}

func TestHouseholdLeavesAFreshActionThatAServerReplacedToAConflict(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	model.plex.finishLate.Store(true)
	// member1 is at 95 percent of a film on Jellyfin right now, and Plex makes
	// "watched" of that position. Within two minutes seigo cannot tell this
	// from the person finishing the film on Plex, so it does not choose.
	playing := householdState{positionMS: 5_700_000, lastPlayed: time.Now().Unix()}
	model.jellyfin.set(1, "m5", playing)
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5")); err != nil || report.Writes != 1 || report.Failed != 1 {
		t.Fatalf("event run = %+v, %v; want Emby written and Plex reported", report, err)
	}
	cost := model.measure(func() {
		report, err := model.sync.Reconcile(ctx)
		if err != nil || report.NewConflicts != 1 || report.Writes != 0 || report.Failed != 0 {
			t.Fatalf("next run = %+v, %v; want one new conflict", report, err)
		}
	})
	if cost.providerWrites != 0 {
		t.Fatalf("%d provider writes into a conflict", cost.providerWrites)
	}
	// While the conflict is open, runs are not degraded and change nothing.
	if report, err := model.sync.Reconcile(ctx); err != nil || report.ExistingConflicts != 1 || report.Failed != 0 || report.Writes != 0 {
		t.Fatalf("run with the open conflict = %+v, %v", report, err)
	}
	if got := model.jellyfin.get(1, "m5"); got != playing {
		t.Fatalf("Jellyfin m5 = %+v, want it untouched", got)
	}
	// member1 watches to the end on Jellyfin. That settles it.
	model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: time.Now().Unix()})
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m5"))
	if err != nil || report.ResolvedConflicts != 1 || report.Conflicts != 0 || report.Failed != 0 {
		t.Fatalf("event at the end = %+v, %v; want the conflict resolved", report, err)
	}
	for name, server := range map[string]*householdServer{"plex": model.plex, "jellyfin": model.jellyfin, "emby": model.emby} {
		if !server.get(1, "m5").watched {
			t.Errorf("%s m5 = %+v, want watched", name, server.get(1, "m5"))
		}
	}
	if unfinishedGroups(t, model) != 0 {
		t.Error("the change Plex could not hold is still recorded as unfinished")
	}
}

func TestHouseholdOpensAConflictInsteadOfRetryingOverACompetingAction(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	model.jellyfin.set(1, "m6", householdState{watched: true, lastPlayed: time.Now().Add(-30 * time.Second).Unix()})
	model.emby.dropNextWatched.Store(true)
	if report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m6")); err != nil || report.Failed != 1 {
		t.Fatalf("webhook run = %+v, %v", report, err)
	}
	// Within two minutes of finishing it on Jellyfin, member1 is ten minutes
	// into the same film on Emby. Which one counts is for a person to decide.
	model.emby.set(1, "m6", householdState{positionMS: 600_000, lastPlayed: time.Now().Unix()})
	cost := model.measure(func() {
		report, err := model.sync.Reconcile(ctx)
		if err != nil || report.NewConflicts != 1 || report.Writes != 0 {
			t.Fatalf("retry = %+v, %v; want one new conflict and no write", report, err)
		}
	})
	if cost.providerWrites != 0 {
		t.Fatalf("the retry wrote %d times into a conflict", cost.providerWrites)
	}
	if got := model.emby.get(1, "m6"); got.watched || got.positionMS != 600_000 {
		t.Fatalf("Emby m6 = %+v, want it untouched", got)
	}
	if !model.jellyfin.get(1, "m6").watched {
		t.Fatal("Jellyfin m6 lost its watched state")
	}
}

func TestHouseholdPropagatesTheFirstEventForNewMedia(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// The same film is added to every server. member1 marks it watched on Emby
	// before any scan has seen it. member2 has watched it on Plex, but no
	// event of member2 arrives.
	for _, server := range model.servers() {
		server.size.movies++
	}
	model.emby.set(1, "m140", householdState{watched: true, lastPlayed: time.Now().Unix()})
	model.plex.set(2, "m140", householdState{watched: true, lastPlayed: minutesAgo(30)})
	hint := userHint(model, providers.Emby, 1, "m140")
	for step := 1; step <= 4; step++ {
		var report syncdomain.ReconcileReport
		var err error
		if step <= 2 {
			report, err = model.sync.ReconcileWebhooks(ctx, hint)
		} else {
			report, err = model.sync.Reconcile(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		wantWrites := 0
		if step == 1 {
			// The event's own run scans the new film and carries the action on.
			wantWrites = 2
			if report.ScanMode != "full" || report.FallbackReason != "item_not_in_inventory" {
				t.Fatalf("step 1 = %+v, want a full scan for the unknown item", report)
			}
		}
		if report.Writes != wantWrites || report.Failed != 0 || report.Conflicts != 0 {
			t.Fatalf("step %d = %+v, want %d writes", step, report, wantWrites)
		}
	}
	if !model.jellyfin.get(1, "m140").watched || !model.plex.get(1, "m140").watched {
		t.Error("a watched webhook before inventory was not propagated")
	}
	// Only the person the event was about is affected.
	if model.jellyfin.get(2, "m140").watched || model.emby.get(2, "m140").watched {
		t.Error("another person's first-seen state was propagated without an event of that person")
	}
}

func TestHouseholdKeepsAnEventUntilTheOtherServersHaveTheMedia(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// Only Emby has the new film so far, and member1 watches it there.
	model.emby.size.movies++
	model.emby.set(1, "m140", householdState{watched: true, lastPlayed: time.Now().Unix()})
	first, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Emby, 1, "m140"))
	if err != nil || first.ScanMode != "full" || first.Writes != 0 || first.Failed != 0 {
		t.Fatalf("event run = %+v, %v; want a scan and nothing to write yet", first, err)
	}
	// A second event for the same film finds it in the inventory, still alone.
	if again, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Emby, 1, "m140")); err != nil || again.Writes != 0 {
		t.Fatalf("second event = %+v, %v", again, err)
	}
	// Later Plex and Jellyfin add the film; their library events end in a full check.
	model.plex.size.movies++
	model.jellyfin.size.movies++
	second, err := model.sync.Reconcile(ctx)
	if err != nil || second.Writes != 2 || second.Failed != 0 {
		t.Fatalf("full check after the copies appeared = %+v, %v; want the remembered action written twice", second, err)
	}
	if !model.plex.get(1, "m140").watched || !model.jellyfin.get(1, "m140").watched {
		t.Fatal("the action taken before the copies existed was lost")
	}
	if third, err := model.sync.Reconcile(ctx); err != nil || third.Writes != 0 || third.Observed != 0 {
		t.Fatalf("next full check = %+v, %v; want nothing left to do", third, err)
	}
}

func TestHouseholdKeepsAnEventForMediaWithoutACopyElsewhere(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// Emby has the new film and a scan has already seen it there, unwatched and
	// without a copy on another server.
	model.emby.size.movies++
	if report, err := model.sync.Reconcile(ctx); err != nil || report.Writes != 0 {
		t.Fatalf("scan of the lone copy = %+v, %v", report, err)
	}
	// Now member1 watches it. The item is known, so the event is targeted, but
	// there is no other copy to write to yet.
	model.emby.set(1, "m140", householdState{watched: true, lastPlayed: time.Now().Unix()})
	event, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Emby, 1, "m140"))
	if err != nil || event.ScanMode != "targeted" || event.Writes != 0 || event.Failed != 0 {
		t.Fatalf("event run = %+v, %v; want a targeted run with nothing to write", event, err)
	}
	model.plex.size.movies++
	model.jellyfin.size.movies++
	report, err := model.sync.Reconcile(ctx)
	if err != nil || report.Writes != 2 || report.Failed != 0 {
		t.Fatalf("full check after the copies appeared = %+v, %v; want the remembered action written twice", report, err)
	}
	if !model.plex.get(1, "m140").watched || !model.jellyfin.get(1, "m140").watched {
		t.Fatal("the action on the lone copy was lost when the other copies appeared")
	}
}

func TestHouseholdNeverSpreadsUnwatchedFromAFirstSight(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	for _, server := range model.servers() {
		server.size.movies++
	}
	// member1 has finished the new film on Plex. Then an event names the Emby
	// copy, which is unwatched.
	model.plex.set(1, "m140", householdState{watched: true, lastPlayed: minutesAgo(30)})
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Emby, 1, "m140"))
	if err != nil || report.Failed != 0 || report.Conflicts != 0 {
		t.Fatalf("event run = %+v, %v", report, err)
	}
	if !model.plex.get(1, "m140").watched {
		t.Fatal("an unwatched copy seen for the first time removed the watched state on Plex")
	}
	// The event vouches for the film, so the progress on its Plex copy counts.
	if !model.emby.get(1, "m140").watched || !model.jellyfin.get(1, "m140").watched {
		t.Fatalf("emby %+v, jellyfin %+v; want the progress carried to the unwatched copies", model.emby.get(1, "m140"), model.jellyfin.get(1, "m140"))
	}
}

func TestHouseholdOpensAConflictForCompetingFirstSights(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	for _, server := range model.servers() {
		server.size.movies++
	}
	// Finished on Plex a minute ago, five minutes into it on Emby now: seigo
	// has no history to order these by, so it does not choose.
	model.plex.set(1, "m140", householdState{watched: true, lastPlayed: time.Now().Add(-time.Minute).Unix()})
	model.emby.set(1, "m140", householdState{positionMS: 300_000, lastPlayed: time.Now().Unix()})
	cost := model.measure(func() {
		report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Emby, 1, "m140"))
		if err != nil || report.NewConflicts != 1 || report.Writes != 0 {
			t.Fatalf("event run = %+v, %v; want one conflict and no write", report, err)
		}
	})
	if cost.providerWrites != 0 {
		t.Fatalf("%d writes although the two states compete", cost.providerWrites)
	}
	if !model.plex.get(1, "m140").watched || model.emby.get(1, "m140").positionMS != 300_000 || model.jellyfin.get(1, "m140") != (householdState{}) {
		t.Fatal("a server was changed although the conflict is open")
	}
}

func TestHouseholdDoesNotLetAnUndatedFirstSightOutrankTheEvent(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	for _, server := range model.servers() {
		server.size.movies++
	}
	// Emby holds the new film as watched without a play date, as after an
	// import: nothing says when that was. member1 has been twenty minutes into
	// it on Jellyfin for an hour when the event about that is handled.
	model.emby.set(1, "m140", householdState{watched: true})
	resumed := householdState{positionMS: 1_200_000, lastPlayed: minutesAgo(60)}
	model.jellyfin.set(1, "m140", resumed)
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m140"))
	if err != nil || report.Writes != 2 || report.Failed != 0 || report.Conflicts != 0 {
		t.Fatalf("event run = %+v, %v; want the event's state written to the two other servers", report, err)
	}
	// Dated by the scan, the undated state would have looked like the latest action.
	for name, server := range map[string]*householdServer{"plex": model.plex, "jellyfin": model.jellyfin, "emby": model.emby} {
		if got := server.get(1, "m140"); got.watched || got.positionMS != resumed.positionMS {
			t.Errorf("%s m140 = %+v, want the position of the event", name, got)
		}
	}
}

func TestHouseholdPropagatesAnEventForAnItemWithoutAPlayDate(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	for _, server := range model.servers() {
		server.size.movies++
	}
	// Jellyfin reports the new film as watched without saying when. The event
	// is the evidence that member1 did that now.
	model.jellyfin.set(1, "m140", householdState{watched: true})
	report, err := model.sync.ReconcileWebhooks(ctx, userHint(model, providers.Jellyfin, 1, "m140"))
	if err != nil || report.Writes != 2 || report.Failed != 0 || report.Conflicts != 0 {
		t.Fatalf("event run = %+v, %v; want the event's state written to the two other servers", report, err)
	}
	if !model.plex.get(1, "m140").watched || !model.emby.get(1, "m140").watched {
		t.Error("an event for an item without a play date was not propagated")
	}
}

func TestHouseholdOrdersAnEmbyActionFoundByAScanByItsPlayDate(t *testing.T) {
	model := settledHousehold(t)
	ctx := t.Context()
	// No event reaches seigo. member1 finished a film on Emby three hours ago
	// and started it again on Jellyfin an hour ago. A full check finds both.
	model.emby.set(1, "m7", householdState{watched: true, lastPlayed: minutesAgo(180)})
	resumed := householdState{positionMS: 1_200_000, lastPlayed: minutesAgo(60)}
	model.jellyfin.set(1, "m7", resumed)
	report, err := model.sync.Reconcile(ctx)
	if err != nil || report.Writes != 2 || report.Failed != 0 || report.Conflicts != 0 {
		t.Fatalf("full check = %+v, %v; want the later action written to the two other servers", report, err)
	}
	// Emby gives the play date in a list only when asked. Dated by the scan
	// instead, the older action on Emby would have looked like the latest.
	for name, server := range map[string]*householdServer{"plex": model.plex, "jellyfin": model.jellyfin, "emby": model.emby} {
		if got := server.get(1, "m7"); got.watched || got.positionMS != resumed.positionMS {
			t.Errorf("%s m7 = %+v, want the position member1 resumed at on Jellyfin", name, got)
		}
	}
}

func TestHouseholdInitialSyncOnlyCountsConfirmedChanges(t *testing.T) {
	model := newHousehold(t, smallHousehold)
	ctx := t.Context()
	const member = 1
	model.plex.set(member, "m10", householdState{watched: true, lastPlayed: minutesAgo(600)})
	model.plex.set(member, "m11", householdState{watched: true, lastPlayed: minutesAgo(500)})
	if _, err := model.inventory.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	options := syncdomain.PreviewOptions{Strategy: syncdomain.StrategyMerge}
	plan, err := model.sync.PreviewWith(ctx, model.personIDs[member], model.accountIDs[providers.Plex][member], options)
	if err != nil || len(plan.Mutations) != 4 {
		t.Fatalf("preview = %d mutations, %v; want two films for two servers", len(plan.Mutations), err)
	}
	// Between preview and apply, member1 starts m11 on Jellyfin; and Emby will
	// accept one "mark watched" request without applying it.
	model.jellyfin.set(member, "m11", householdState{positionMS: 900_000, lastPlayed: time.Now().Unix()})
	model.emby.dropNextWatched.Store(true)
	applied, err := model.sync.Apply(ctx, plan.ID)
	if err != nil || applied.Status != syncdomain.PlanFailed {
		t.Fatalf("apply = %s, %v; want the plan to stay unfinished", applied.Status, err)
	}
	failures := make(map[string]string)
	for _, mutation := range applied.Mutations {
		if mutation.State == syncdomain.MutationFailed {
			failures[string(mutation.Destination.ProviderKind)] = mutation.ErrorMessage
		}
	}
	if len(failures) != 2 || !strings.Contains(failures["jellyfin"], "create a new preview") || !strings.Contains(failures["emby"], "still reports unwatched") {
		t.Fatalf("failed changes = %v; want the changed Jellyfin item and the unapplied Emby change", failures)
	}
	if got := model.jellyfin.get(member, "m11"); got.watched || got.positionMS != 900_000 {
		t.Fatalf("Jellyfin m11 = %+v; the plan replaced what the person did after the preview", got)
	}
	// Applying the same plan again finishes the Emby change, and still does
	// not touch the item that no longer matches the preview.
	applied, err = model.sync.Apply(ctx, plan.ID)
	if err != nil || applied.Status != syncdomain.PlanFailed {
		t.Fatalf("second apply = %s, %v", applied.Status, err)
	}
	if !model.emby.get(member, "m10").watched || !model.emby.get(member, "m11").watched || !model.jellyfin.get(member, "m10").watched {
		t.Fatal("the confirmed part of the plan is incomplete")
	}
	if got := model.jellyfin.get(member, "m11"); got.watched || got.positionMS != 900_000 {
		t.Fatalf("Jellyfin m11 = %+v after the second apply", got)
	}
}

func TestHouseholdInitialSyncFinishesAChangeItCouldNotConfirm(t *testing.T) {
	model := newHousehold(t, smallHousehold)
	ctx := t.Context()
	const member = 1
	model.plex.set(member, "m10", householdState{watched: true, lastPlayed: minutesAgo(600)})
	if _, err := model.inventory.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	options := syncdomain.PreviewOptions{Strategy: syncdomain.StrategyMerge}
	plan, err := model.sync.PreviewWith(ctx, model.personIDs[member], model.accountIDs[providers.Plex][member], options)
	if err != nil || len(plan.Mutations) != 2 {
		t.Fatalf("preview = %d mutations, %v; want the film for two servers", len(plan.Mutations), err)
	}
	// Emby applies its change, but cannot be read right after it.
	model.emby.failReadAfterWrite.Store(true)
	applied, err := model.sync.Apply(ctx, plan.ID)
	if err != nil || applied.Status != syncdomain.PlanFailed || !model.emby.get(member, "m10").watched {
		t.Fatalf("apply = %s, %v; want the plan unfinished with Emby changed", applied.Status, err)
	}
	// Applying the plan again finds the state in place. Nothing is sent, and
	// the plan completes.
	cost := model.measure(func() {
		applied, err = model.sync.Apply(ctx, plan.ID)
	})
	if err != nil || applied.Status != syncdomain.PlanApplied {
		t.Fatalf("second apply = %s, %v; want the plan applied", applied.Status, err)
	}
	if cost.providerWrites != 0 {
		t.Fatalf("the second apply wrote %d times although both servers held the state", cost.providerWrites)
	}
}
