package storage

import (
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/connections"
	"github.com/nuxencs/seigo/internal/inventory"
	"github.com/nuxencs/seigo/internal/people"
	"github.com/nuxencs/seigo/internal/providers"
)

// seedOneItem stores one person with one account that has one movie in one
// library, plus a second library that was never scanned.
func seedOneItem(t *testing.T, store *Store, now time.Time) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreatePerson(ctx, people.Person{ID: "person", Name: "Alex", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	err := store.SaveConnectionSnapshot(ctx, connections.Connection{
		ID: "connection", Kind: providers.Jellyfin, Name: "Jellyfin", BaseURL: "http://jellyfin.test", ServerID: "server", ServerName: "Jellyfin",
		Status: "available", SyncDirection: connections.SendAndReceive, EncryptedToken: []byte("token"), CreatedAt: now, UpdatedAt: now, LastCheckedAt: now,
		Accounts: []connections.RemoteAccount{{ID: "account", ConnectionID: "connection", RemoteID: "alex", Name: "Alex", CredentialState: providers.CredentialConnection, SyncDirection: connections.SendAndReceive, LastSeenAt: now}},
		Libraries: []connections.Library{
			{ID: "movies", ConnectionID: "connection", RemoteID: "1", Name: "Movies", CollectionType: "movies", Supported: true, Enabled: true},
			{ID: "empty", ConnectionID: "connection", RemoteID: "2", Name: "Empty", CollectionType: "movies", Supported: true, Enabled: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateMapping(ctx, people.Mapping{ID: "mapping", PersonID: "person", Account: connections.RemoteAccount{ID: "account", ConnectionID: "connection"}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	err = store.ReplaceInventorySnapshots(ctx, []inventory.AccountSnapshot{{AccountID: "account", LibraryID: "movies", ScannedAt: now, Items: []inventory.AccountItem{{
		ID: "item", ServerItemID: "server-item", PersonID: "person", RemoteAccountID: "account", LibraryID: "movies", ConnectionID: "connection",
		ProviderKind: providers.Jellyfin, RemoteID: "m1", MediaType: providers.MediaMovie, Title: "Arrival", NormalizedTitle: "arrival", Year: 2016,
		DurationMS: 6_900_000, Playback: providers.Playback{Status: providers.PlaybackUnwatched, DurationMS: 6_900_000}, ScannedAt: now,
	}}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestQuietPollLeavesTheDatabaseUntouched(t *testing.T) {
	testDatabases(t, func(t *testing.T, databaseURL string) {
		ctx := t.Context()
		store, err := Open(ctx, databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		scanned := time.Unix(1_800_000_000, 0).UTC()
		seedOneItem(t, store, scanned)
		lastScanned := func(library string) time.Time {
			t.Helper()
			state, err := store.ConnectionPollState(ctx, "connection", []string{"account"})
			if err != nil {
				t.Fatal(err)
			}
			return state.LibraryLastScanned[library]
		}
		if !lastScanned("movies").Equal(scanned) || !lastScanned("empty").IsZero() {
			t.Fatalf("after the first scan: movies %s, empty %s", lastScanned("movies"), lastScanned("empty"))
		}

		// A poll that found nothing must not rewrite the scan marker.
		if err := store.ApplyPlaybackPollUpdates(ctx, "movies", scanned.Add(time.Hour), nil); err != nil {
			t.Fatal(err)
		}
		if !lastScanned("movies").Equal(scanned) {
			t.Fatalf("a quiet poll moved the scan marker to %s", lastScanned("movies"))
		}
		watched := providers.Playback{Status: providers.PlaybackWatched, DurationMS: 6_900_000, LastPlayedAt: scanned.Add(90 * time.Minute)}
		if err := store.ApplyPlaybackPollUpdates(ctx, "movies", scanned.Add(2*time.Hour), []inventory.PlaybackUpdate{{AccountItemID: "item", Playback: watched}}); err != nil {
			t.Fatal(err)
		}
		state, err := store.ConnectionPollState(ctx, "connection", []string{"account"})
		if err != nil {
			t.Fatal(err)
		}
		if stored := state.ActiveByLibAccount["movies"]["account"]["m1"]; stored.Playback.Status != providers.PlaybackWatched || !state.LibraryLastScanned["movies"].Equal(scanned.Add(2*time.Hour)) {
			t.Fatalf("after a poll with a change: playback %+v, scanned %s", stored.Playback, state.LibraryLastScanned["movies"])
		}

		// An account without access to a library clears its items there but does
		// not count as a scan; a successful read of an empty library does.
		if err := store.ReplaceInventorySnapshots(ctx, []inventory.AccountSnapshot{{AccountID: "account", LibraryID: "empty"}}); err != nil {
			t.Fatal(err)
		}
		if !lastScanned("empty").IsZero() {
			t.Fatal("a snapshot without a scan time marked the library as scanned")
		}
		if err := store.ReplaceInventorySnapshots(ctx, []inventory.AccountSnapshot{{AccountID: "account", LibraryID: "empty", ScannedAt: scanned}}); err != nil {
			t.Fatal(err)
		}
		if !lastScanned("empty").Equal(scanned) {
			t.Fatalf("an empty library that was read is not marked as scanned: %s", lastScanned("empty"))
		}
		if err := store.ReplaceInventorySnapshots(ctx, []inventory.AccountSnapshot{{AccountID: "account", LibraryID: "movies"}}); err != nil {
			t.Fatal(err)
		}
		if items, err := store.ListAccountItems(ctx); err != nil || len(items) != 0 {
			t.Fatalf("items after the account lost access = %d, %v; want none", len(items), err)
		}
	})
}
