package storage

import (
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/providers"
	syncdomain "github.com/nuxencs/seigo/internal/sync"
)

func TestUnfinishedWritesAreListedSettledAndForgotten(t *testing.T) {
	testDatabases(t, func(t *testing.T, databaseURL string) {
		ctx := t.Context()
		store, err := Open(ctx, databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		now := time.Unix(1_800_000_000, 0).UTC()
		seedOneItem(t, store, now)
		action := func(id, canonical string, playback providers.Playback, at time.Time) syncdomain.Observation {
			t.Helper()
			observation := syncdomain.Observation{
				ID: id, PersonID: "person", CanonicalID: canonical, AccountItemID: "item", RemoteAccountID: "account",
				ProviderKind: providers.Jellyfin, EventKind: "observed", Playback: playback, ObservedAt: at, ActionAt: at,
				TimeQuality: "provider", ExplicitAction: true, Provenance: "test", Fingerprint: id,
			}
			if inserted, err := store.RecordObservation(ctx, observation); err != nil || !inserted {
				t.Fatalf("record %s: inserted %t, %v", id, inserted, err)
			}
			return observation
		}
		// Two actions on one film, each with a write that did not finish, and
		// one on another film.
		resumed := action("resumed", "film", providers.Playback{Status: providers.PlaybackInProgress, PositionMS: 600_000}, now.Add(time.Minute))
		finished := action("finished", "film", providers.Playback{Status: providers.PlaybackWatched}, now.Add(2*time.Minute))
		other := action("other", "other-film", providers.Playback{Status: providers.PlaybackWatched}, now.Add(3*time.Minute))
		for key, write := range map[string]struct {
			source syncdomain.Observation
			state  string
		}{"old": {resumed, "failed"}, "current": {finished, "active"}, "elsewhere": {other, "failed"}} {
			if err := store.SavePropagation(ctx, key, write.source, "item", write.state, "not finished", now.Add(4*time.Minute), nil); err != nil {
				t.Fatal(err)
			}
		}

		unfinished, err := store.UnfinishedPropagations(ctx, "person", "film")
		if err != nil || len(unfinished) != 2 {
			t.Fatalf("UnfinishedPropagations() = %+v, %v; want the two writes of the film", unfinished, err)
		}
		wanted := make(map[string]providers.Playback, 2)
		for _, record := range unfinished {
			if record.DestinationID != "item" {
				t.Fatalf("destination = %q", record.DestinationID)
			}
			wanted[record.Key] = record.Wanted
		}
		if wanted["old"].Status != providers.PlaybackInProgress || wanted["old"].PositionMS != 600_000 || wanted["current"].Status != providers.PlaybackWatched {
			t.Fatalf("wanted states = %+v", wanted)
		}

		// The newer action is the winner: the older write will never be retried.
		if err := store.SettleSupersededPropagations(ctx, "person", "film", finished.ID); err != nil {
			t.Fatal(err)
		}
		states := func() map[string]string {
			t.Helper()
			result := make(map[string]string, 3)
			for _, key := range []string{"old", "current", "elsewhere"} {
				state, err := store.PropagationState(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				result[key] = state
			}
			return result
		}
		if got := states(); got["old"] != "" || got["current"] != "active" || got["elsewhere"] != "failed" {
			t.Fatalf("after forgetting superseded writes: %v", got)
		}

		// The destination was read and holds the wanted state.
		if err := store.SettlePropagations(ctx, []string{"current", "missing"}, now.Add(5*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if got := states(); got["current"] != "succeeded" || got["elsewhere"] != "failed" {
			t.Fatalf("after settling: %v", got)
		}
		pending, err := store.PendingPropagationGroups(ctx)
		if err != nil || len(pending) != 1 || pending[0].CanonicalID != "other-film" {
			t.Fatalf("pending groups = %+v, %v; want only the other film", pending, err)
		}
		if err := store.SettlePropagations(ctx, nil, now); err != nil {
			t.Fatalf("settling nothing: %v", err)
		}
	})
}
