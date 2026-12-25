package storage

import (
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/providers"
	syncdomain "github.com/nuxencs/seigo/internal/sync"
)

func TestOutboundEchoMatchIgnoresThePositionOfAFinishedItem(t *testing.T) {
	testDatabases(t, func(t *testing.T, databaseURL string) {
		ctx := t.Context()
		store, err := Open(ctx, databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		now := time.Unix(1_800_000_000, 0).UTC()
		seedOneItem(t, store, now)
		outbound := func(id string, playback providers.Playback, at time.Time) {
			t.Helper()
			inserted, err := store.RecordObservation(ctx, syncdomain.Observation{
				ID: id, PersonID: "person", CanonicalID: "canonical", AccountItemID: "item", RemoteAccountID: "account",
				ProviderKind: providers.Jellyfin, EventKind: "outbound", Playback: playback, ObservedAt: at, ActionAt: at,
				TimeQuality: "outbound", Provenance: "test", Fingerprint: id,
			})
			if err != nil || !inserted {
				t.Fatalf("record %s: inserted %t, %v", id, inserted, err)
			}
		}
		// Plex reports a finished movie together with the offset where playback stopped.
		outbound("watched", providers.Playback{Status: providers.PlaybackWatched, PositionMS: 5_500_000, DurationMS: 6_900_000}, now.Add(time.Minute))
		outbound("resume", providers.Playback{Status: providers.PlaybackInProgress, PositionMS: 600_000, DurationMS: 6_900_000}, now.Add(2*time.Minute))

		for _, test := range []struct {
			name     string
			playback providers.Playback
			want     bool
		}{
			{"finished item reads back without the offset", providers.Playback{Status: providers.PlaybackWatched}, true},
			{"resume position reads back as written", providers.Playback{Status: providers.PlaybackInProgress, PositionMS: 600_400}, true},
			{"resume position moved", providers.Playback{Status: providers.PlaybackInProgress, PositionMS: 900_000}, false},
			{"state that was never written", providers.Playback{Status: providers.PlaybackUnwatched}, false},
		} {
			echo, err := store.RecentOutboundMatch(ctx, "item", test.playback, now)
			if err != nil || echo != test.want {
				t.Errorf("%s: echo = %t, %v; want %t", test.name, echo, err, test.want)
			}
		}
		if echo, _ := store.RecentOutboundMatch(ctx, "item", providers.Playback{Status: providers.PlaybackWatched}, now.Add(time.Hour)); echo {
			t.Error("an outbound write older than the last observation was taken for an echo")
		}
	})
}
