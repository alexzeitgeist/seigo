package sync_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/nuxencs/seigo/internal/connections"
	"github.com/nuxencs/seigo/internal/inventory"
	"github.com/nuxencs/seigo/internal/people"
	"github.com/nuxencs/seigo/internal/providers"
	"github.com/nuxencs/seigo/internal/secrets"
	"github.com/nuxencs/seigo/internal/storage"
	syncdomain "github.com/nuxencs/seigo/internal/sync"
	"github.com/rs/zerolog"
)

// household wires the real services to the fake servers of the household model.
type household struct {
	plex, jellyfin, emby *householdServer
	// plexConnection, jellyfinConnection and embyConnection are in creation order.
	plexConnection, jellyfinConnection, embyConnection connections.Connection
	personIDs                                          [householdAccounts]string
	// accountIDs[server][account] is the remote account ID in seigo.
	accountIDs   map[providers.Kind][householdAccounts]string
	databasePath string
	store        *storage.Store
	connections  *connections.Service
	inventory    *inventory.Service
	sync         *syncdomain.Service
}

// The Plex libraries shared with each Plex Home member. The owner sees all.
var householdPlexShares = [householdAccounts][]string{
	nil, // owner
	nil, // member1: every library
	{"ml0", "ml1", "sl0"},
	{"ml2", "sl1"},
	{"ml0", "sl0", "sl2"},
	{"ml3", "ml4", "sl1"},
}

// householdExcludedPlexLibrary is turned off in seigo, like a library that
// only duplicates files of another one.
const householdExcludedPlexLibrary = "sl2"

// householdHiddenLibrary is a movie library that member5's policy does not
// enable on Jellyfin and on Emby. Its movie m3 is in Plex library ml3, which
// is shared with member5.
const householdHiddenLibrary = "ml3"

func newHousehold(t *testing.T, size householdSize) *household {
	t.Helper()
	ctx := t.Context()
	model := &household{
		plex:     newHouseholdServer(size, 7, 3),
		jellyfin: newHouseholdServer(size, 6, 2),
		emby:     newHouseholdServer(size, 6, 2),
	}
	model.emby.embyDates = true
	model.jellyfin.hidden[5] = map[string]bool{householdHiddenLibrary: true}
	model.emby.hidden[5] = map[string]bool{householdHiddenLibrary: true}
	for account, libraries := range householdPlexShares {
		if libraries == nil {
			continue
		}
		model.plex.shared[account] = make(map[string]bool, len(libraries))
		for _, library := range libraries {
			model.plex.shared[account][library] = true
		}
	}
	plexHTTP := httptest.NewServer(http.HandlerFunc(model.plex.servePlex))
	jellyfinHTTP := httptest.NewServer(http.HandlerFunc(model.jellyfin.serveMediaBrowser))
	embyHTTP := httptest.NewServer(http.HandlerFunc(model.emby.serveMediaBrowser))
	cloud := householdCloud()
	for _, server := range []*httptest.Server{plexHTTP, jellyfinHTTP, embyHTTP, cloud} {
		t.Cleanup(server.Close)
	}

	directory := t.TempDir()
	model.databasePath = filepath.Join(directory, "seigo.db")
	// Without automatic checkpoints the write-ahead log only grows, so its
	// size measures how much a step wrote.
	store, err := storage.Open(ctx, "sqlite://"+model.databasePath+"?_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	model.store = store
	secretManager, err := secrets.LoadOrCreate(filepath.Join(directory, "seigo.key"))
	if err != nil {
		t.Fatal(err)
	}
	client := providers.NewHTTPClient()
	t.Cleanup(client.CloseIdleConnections)
	registry := providers.NewTestRegistry(map[providers.Kind]providers.Adapter{
		providers.Plex:     providers.NewPlexAdapter(client, cloud.URL),
		providers.Jellyfin: providers.NewMediaBrowserAdapter(providers.Jellyfin, client),
		providers.Emby:     providers.NewMediaBrowserAdapter(providers.Emby, client),
	})
	model.connections = connections.NewService(store, registry, secretManager)
	peopleService := people.NewService(store)
	model.inventory = inventory.NewService(store, model.connections, peopleService, registry, zerolog.Nop())
	model.sync = syncdomain.NewService(store, model.inventory, model.connections, peopleService, registry, zerolog.Nop())

	create := func(kind providers.Kind, name, url, token string) connections.Connection {
		connection, err := model.connections.Create(ctx, connections.CreateInput{Kind: kind, Name: name, BaseURL: url, Token: token, StorageGroup: "nas"})
		if err != nil {
			t.Fatalf("create %s connection: %v", kind, err)
		}
		return connection
	}
	model.plexConnection = create(providers.Plex, "Plex", plexHTTP.URL, "tok-0")
	model.jellyfinConnection = create(providers.Jellyfin, "Jellyfin", jellyfinHTTP.URL, "key")
	model.embyConnection = create(providers.Emby, "Emby", embyHTTP.URL, "key")

	for _, library := range model.plexConnection.Libraries {
		if library.RemoteID == householdExcludedPlexLibrary {
			if model.plexConnection, err = model.connections.SetLibraryEnabled(ctx, model.plexConnection.ID, library.ID, false); err != nil {
				t.Fatal(err)
			}
		}
	}

	model.accountIDs = make(map[providers.Kind][householdAccounts]string, 3)
	for account := range householdAccounts {
		person, err := peopleService.Create(ctx, householdName(account))
		if err != nil {
			t.Fatal(err)
		}
		model.personIDs[account] = person.ID
		for _, connection := range []connections.Connection{model.plexConnection, model.jellyfinConnection, model.embyConnection} {
			linked := false
			for _, remote := range connection.Accounts {
				if remote.Name != householdName(account) {
					continue
				}
				if _, err := peopleService.MapAccount(ctx, person.ID, remote.ID); err != nil {
					t.Fatal(err)
				}
				ids := model.accountIDs[connection.Kind]
				ids[account] = remote.ID
				model.accountIDs[connection.Kind] = ids
				linked = true
			}
			if !linked {
				t.Fatalf("%s has no account named %q: %+v", connection.Kind, householdName(account), connection.Accounts)
			}
		}
	}
	return model
}

func (model *household) servers() []*householdServer {
	return []*householdServer{model.plex, model.jellyfin, model.emby}
}

func (model *household) walSize() int64 {
	info, err := os.Stat(model.databasePath + "-wal")
	if err != nil {
		return 0
	}
	return info.Size()
}

// measured reports what one step cost.
type measured struct {
	requests, providerWrites, walBytes int64
	cpu, wall                          time.Duration
}

func (model *household) measure(step func()) measured {
	var requestsBefore, writesBefore int64
	for _, server := range model.servers() {
		requests, writes := server.counters()
		requestsBefore += requests
		writesBefore += writes
	}
	walBefore, cpuBefore, startedAt := model.walSize(), processCPU(), time.Now()
	step()
	result := measured{walBytes: model.walSize() - walBefore, cpu: processCPU() - cpuBefore, wall: time.Since(startedAt)}
	for _, server := range model.servers() {
		requests, writes := server.counters()
		result.requests += requests
		result.providerWrites += writes
	}
	result.requests -= requestsBefore
	result.providerWrites -= writesBefore
	return result
}

func processCPU() time.Duration {
	var usage syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// initialSync runs a merging initial sync for every person and returns the
// mutations planned for one of them.
func (model *household) initialSync(t *testing.T, inspect int) []syncdomain.Mutation {
	t.Helper()
	var inspected []syncdomain.Mutation
	for account := range householdAccounts {
		// The baseline account only breaks ties in a merge. Using Jellyfin
		// shows that a merge does not copy the baseline over the others.
		options := syncdomain.PreviewOptions{Strategy: syncdomain.StrategyMerge}
		plan, err := model.sync.PreviewWith(t.Context(), model.personIDs[account], model.accountIDs[providers.Jellyfin][account], options)
		if err != nil {
			t.Fatalf("preview for %s: %v", householdName(account), err)
		}
		if account == inspect {
			inspected = plan.Mutations
		} else if len(plan.Mutations) != 0 {
			t.Fatalf("%s: %d mutations planned although the servers agree", householdName(account), len(plan.Mutations))
		}
		applied, err := model.sync.Apply(t.Context(), plan.ID)
		if err != nil || applied.Status != syncdomain.PlanApplied {
			t.Fatalf("apply for %s = %s, %v", householdName(account), applied.Status, err)
		}
	}
	return inspected
}

var smallHousehold = householdSize{movies: 140, shows: 12, episodesPerSeason: 3}

func TestHouseholdInitialSyncMergesWithoutRemovingProgress(t *testing.T) {
	model := newHousehold(t, smallHousehold)
	ctx := t.Context()
	now := time.Now()
	recent, stale := now.Add(-24*time.Hour).Unix(), now.Add(-2*365*24*time.Hour).Unix()
	const member = 1 // sees every Plex library
	// The servers disagree for one person, as left behind by an earlier tool:
	model.plex.set(member, "m10", householdState{watched: true, lastPlayed: stale})                         // watched on Plex only
	model.emby.set(member, "m11", householdState{watched: true, lastPlayed: recent})                        // watched on Emby only
	model.plex.set(member, "m12", householdState{positionMS: 900_000, lastPlayed: stale})                   // old resume position on Plex
	model.jellyfin.set(member, "m13", householdState{positionMS: 1_200_000, lastPlayed: recent})            // recent resume position on Jellyfin
	model.plex.set(member, "m14", householdState{positionMS: 600_000, lastPlayed: recent})                  // newer position on Plex ...
	model.jellyfin.set(member, "m14", householdState{positionMS: 3_000_000, lastPlayed: recent - 9*86_400}) // ... than on Jellyfin
	model.plex.set(member, "m15", householdState{watched: true, positionMS: 5_500_000, lastPlayed: recent}) // Plex keeps an offset on a watched item
	model.jellyfin.set(member, "m15", householdState{watched: true, lastPlayed: recent})                    //
	model.emby.set(member, "m15", householdState{watched: true, lastPlayed: recent})                        //
	model.plex.set(member, "m16", householdState{positionMS: 700_000, lastPlayed: recent})                  // in progress on Plex,
	model.emby.set(member, "m16", householdState{watched: true, lastPlayed: recent - 86_400})               // finished on Emby
	untouched := map[*householdServer][]map[string]householdState{}
	for _, server := range model.servers() {
		for account := range householdAccounts {
			untouched[server] = append(untouched[server], server.snapshot(account))
		}
	}

	view, err := model.inventory.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Issues) != 0 {
		t.Fatalf("scan issues = %+v, want none: members only read the libraries shared with them", view.Issues)
	}
	if model.plex.forbidden.Load() != 0 {
		t.Fatalf("Plex refused %d requests; no request should name a library that is not shared", model.plex.forbidden.Load())
	}
	if view.Summary.Suggested != 0 || view.Summary.Conflicts != 0 {
		t.Fatalf("summary = %+v, want every shared file matched by its path", view.Summary)
	}

	// Copying one account over the others would lose what only Plex knows.
	destructive, err := model.sync.Preview(ctx, model.personIDs[member], model.accountIDs[providers.Jellyfin][member])
	if err != nil {
		t.Fatal(err)
	}
	unwatches := 0
	for _, mutation := range destructive.Mutations {
		if mutation.To.Status == providers.PlaybackUnwatched {
			unwatches++
		}
	}
	if unwatches == 0 {
		t.Fatal("the baseline strategy no longer removes progress; this test should be revisited")
	}

	type target struct {
		kind providers.Kind
		key  string
	}
	type change struct {
		status     providers.PlaybackStatus
		positionMS int64
	}
	planned := make(map[target]change)
	for _, mutation := range model.initialSync(t, member) {
		key := mutation.Destination.RemoteID
		if mutation.Destination.ProviderKind == providers.Plex {
			key = fromPlexRatingKey(key)
		}
		planned[target{mutation.Destination.ProviderKind, key}] = change{mutation.To.Status, mutation.To.PositionMS}
		if mutation.To.Status == providers.PlaybackUnwatched || mutation.From.Status == providers.PlaybackWatched {
			t.Errorf("mutation %s %s: %s -> %s removes progress", mutation.Destination.ProviderKind, key, mutation.From.Status, mutation.To.Status)
		}
	}
	want := map[target]change{
		{providers.Jellyfin, "m10"}: {providers.PlaybackWatched, 0},
		{providers.Emby, "m10"}:     {providers.PlaybackWatched, 0},
		{providers.Plex, "m11"}:     {providers.PlaybackWatched, 0},
		{providers.Jellyfin, "m11"}: {providers.PlaybackWatched, 0},
		// m12: the two-year-old position stays on Plex and goes nowhere.
		{providers.Plex, "m13"}:     {providers.PlaybackInProgress, 1_200_000},
		{providers.Emby, "m13"}:     {providers.PlaybackInProgress, 1_200_000},
		{providers.Jellyfin, "m14"}: {providers.PlaybackInProgress, 600_000},
		{providers.Emby, "m14"}:     {providers.PlaybackInProgress, 600_000},
		// m15: watched everywhere; the offset Plex kept is not a difference.
		{providers.Plex, "m16"}:     {providers.PlaybackWatched, 0},
		{providers.Jellyfin, "m16"}: {providers.PlaybackWatched, 0},
	}
	for destination, expected := range want {
		got, ok := planned[destination]
		if !ok || got.status != expected.status || (expected.status == providers.PlaybackInProgress && got.positionMS != expected.positionMS) {
			t.Errorf("%s %s: planned %+v (present %t), want %+v", destination.kind, destination.key, got, ok, expected)
		}
	}
	if len(planned) != len(want) {
		t.Errorf("planned %d mutations, want %d: %+v", len(planned), len(want), planned)
	}

	// The servers now hold the merged state.
	for key, expected := range map[string]householdState{
		"m10": {watched: true}, "m11": {watched: true}, "m13": {positionMS: 1_200_000},
		"m14": {positionMS: 600_000}, "m15": {watched: true}, "m16": {watched: true},
	} {
		for name, server := range map[string]*householdServer{"plex": model.plex, "jellyfin": model.jellyfin, "emby": model.emby} {
			got := server.get(member, key)
			if got.watched != expected.watched || (!expected.watched && got.positionMS != expected.positionMS) {
				t.Errorf("%s %s = %+v, want %+v", name, key, got, expected)
			}
		}
	}
	if got := model.plex.get(member, "m12"); got.positionMS != 900_000 || got.watched {
		t.Errorf("Plex m12 = %+v, want its old resume position kept", got)
	}
	if model.jellyfin.get(member, "m12") != (householdState{}) || model.emby.get(member, "m12") != (householdState{}) {
		t.Error("the stale resume position of m12 was copied to another server")
	}
	// The watched date travels with the state, in each server's own format.
	if got := model.emby.get(member, "m10").lastPlayed; got != stale {
		t.Errorf("Emby m10 played at %d, want Plex's date %d", got, stale)
	}
	if got := model.jellyfin.get(member, "m10").lastPlayed; got != stale {
		t.Errorf("Jellyfin m10 played at %d, want Plex's date %d", got, stale)
	}
	if model.emby.badRequests.Load() != 0 || model.jellyfin.badRequests.Load() != 0 {
		t.Errorf("a server rejected the watched date: emby %d, jellyfin %d", model.emby.badRequests.Load(), model.jellyfin.badRequests.Load())
	}
	// Nobody else was touched.
	for server, snapshots := range untouched {
		for account := range householdAccounts {
			if account == member {
				continue
			}
			after := server.snapshot(account)
			if len(after) != len(snapshots[account]) {
				t.Fatalf("%s changed on a server during another person's initial sync", householdName(account))
			}
			for key, value := range snapshots[account] {
				if after[key] != value {
					t.Fatalf("%s %s changed during another person's initial sync", householdName(account), key)
				}
			}
		}
	}

	// A full check right after finds every write confirmed and changes nothing.
	settled := model.measure(func() {
		report, err := model.sync.Reconcile(ctx)
		if err != nil || report.Writes != 0 || report.Failed != 0 || report.Conflicts != 0 {
			t.Fatalf("reconcile after initial sync = %+v, %v", report, err)
		}
	})
	if settled.providerWrites != 0 {
		t.Fatalf("the full check wrote to a server %d times", settled.providerWrites)
	}
}

func TestHouseholdStaysInSyncThroughWebhooksAlone(t *testing.T) {
	model := newHousehold(t, smallHousehold)
	ctx := t.Context()
	if _, err := model.inventory.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if mutations := model.initialSync(t, 0); len(mutations) != 0 {
		t.Fatalf("initial sync planned %d mutations for servers that agree", len(mutations))
	}
	if report, err := model.sync.Reconcile(ctx); err != nil || report.Writes != 0 || report.Failed != 0 {
		t.Fatalf("first reconcile = %+v, %v", report, err)
	}
	bystanders := map[*householdServer][]map[string]householdState{}
	for _, server := range model.servers() {
		for account := range householdAccounts {
			bystanders[server] = append(bystanders[server], server.snapshot(account))
		}
	}
	hint := func(connection connections.Connection, account int, key string) syncdomain.PlaybackRefreshHint {
		if connection.Kind == providers.Plex {
			// Plex names the account and the library; the other servers send the account ID.
			return syncdomain.PlaybackRefreshHint{ConnectionID: connection.ID, AccountName: householdName(account), RemoteItemID: plexRatingKey(key), LibraryRemoteID: model.plex.libraryOf(key)}
		}
		return syncdomain.PlaybackRefreshHint{ConnectionID: connection.ID, AccountRemoteID: "u" + fmt.Sprint(account), RemoteItemID: key}
	}

	t.Run("a quiet poll reads little and writes nothing to disk", func(t *testing.T) {
		// Scan times are stored in seconds. A poll in a later second than the
		// scan would have to write if it still recorded when it ran.
		time.Sleep(1100 * time.Millisecond)
		quiet := model.measure(func() {
			report, err := model.sync.ReconcilePoll(ctx)
			if err != nil || report.ScanMode != "poll" || report.Writes != 0 || report.Observed != 0 || report.Failed != 0 {
				t.Fatalf("quiet poll = %+v, %v", report, err)
			}
		})
		if quiet.providerWrites != 0 || quiet.walBytes != 0 {
			t.Fatalf("quiet poll: %d server writes, %d bytes written to the database log; want none", quiet.providerWrites, quiet.walBytes)
		}
	})

	t.Run("a watched item reaches the same person on the other servers", func(t *testing.T) {
		// member1 finished a movie on Jellyfin ten minutes ago.
		playedAt := time.Now().Add(-10 * time.Minute).Unix()
		model.jellyfin.set(1, "m5", householdState{watched: true, lastPlayed: playedAt})
		cost := model.measure(func() {
			report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{hint(model.jellyfinConnection, 1, "m5")})
			if err != nil || report.ScanMode != "targeted" || report.Writes != 2 || report.Failed != 0 || report.Conflicts != 0 {
				t.Fatalf("webhook reconcile = %+v, %v", report, err)
			}
		})
		if !model.plex.get(1, "m5").watched || !model.emby.get(1, "m5").watched {
			t.Fatalf("m5 after the webhook: plex %+v, emby %+v; want watched on both", model.plex.get(1, "m5"), model.emby.get(1, "m5"))
		}
		if got := model.emby.get(1, "m5").lastPlayed; got != playedAt {
			t.Errorf("Emby play date = %d, want Jellyfin's %d", got, playedAt)
		}
		// Read the item; then for each of the two other servers list its
		// sessions, read the destination, write, and read it back.
		if cost.providerWrites != 2 || cost.requests > 9 {
			t.Fatalf("one webhook cost %d requests and %d writes; want 2 writes within 9 requests", cost.requests, cost.providerWrites)
		}
	})

	t.Run("the echo of our own write changes nothing", func(t *testing.T) {
		// Jellyfin and Emby announce the write seigo just made.
		echo := model.measure(func() {
			for _, connection := range []connections.Connection{model.embyConnection, model.plexConnection} {
				report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{hint(connection, 1, "m5")})
				if err != nil || report.Writes != 0 || report.Observed != 0 || report.Conflicts != 0 {
					t.Fatalf("echo from %s = %+v, %v", connection.Kind, report, err)
				}
			}
		})
		if echo.providerWrites != 0 {
			t.Fatalf("an echo caused %d server writes", echo.providerWrites)
		}
	})

	t.Run("marking it unwatched on a third server undoes it everywhere", func(t *testing.T) {
		model.emby.set(1, "m5", householdState{})
		report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{hint(model.embyConnection, 1, "m5")})
		if err != nil || report.Writes != 2 || report.Conflicts != 0 || report.Failed != 0 {
			t.Fatalf("unwatch webhook = %+v, %v", report, err)
		}
		if model.plex.get(1, "m5").watched || model.jellyfin.get(1, "m5").watched {
			t.Fatalf("m5 after the unwatch: plex %+v, jellyfin %+v; want unwatched on both", model.plex.get(1, "m5"), model.jellyfin.get(1, "m5"))
		}
	})

	t.Run("a resume position on Plex reaches Jellyfin and Emby", func(t *testing.T) {
		// member2 sees Plex library sl0, which holds episode e4.
		model.plex.set(2, "e4", householdState{positionMS: 420_000, lastPlayed: time.Now().Add(-5 * time.Minute).Unix()})
		report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{hint(model.plexConnection, 2, "e4")})
		if err != nil || report.Writes != 2 || report.Failed != 0 {
			t.Fatalf("resume webhook = %+v, %v", report, err)
		}
		if model.jellyfin.get(2, "e4").positionMS != 420_000 || model.emby.get(2, "e4").positionMS != 420_000 {
			t.Fatalf("e4 positions: jellyfin %+v, emby %+v; want 420000 ms", model.jellyfin.get(2, "e4"), model.emby.get(2, "e4"))
		}
	})

	t.Run("an item in an excluded library is ignored without a scan", func(t *testing.T) {
		// member4 sees Plex library sl2, which is turned off. Show 2 lives there.
		excluded := "e" + fmt.Sprint(2*smallHousehold.episodesPerShow())
		if model.plex.libraryOf(excluded) != householdExcludedPlexLibrary {
			t.Fatalf("test setup: %s is in %s", excluded, model.plex.libraryOf(excluded))
		}
		eligible, err := model.sync.WebhookEligible(ctx, hint(model.plexConnection, 4, excluded))
		if err != nil || eligible {
			t.Fatalf("WebhookEligible(excluded library) = %t, %v; want false", eligible, err)
		}
		eligible, err = model.sync.WebhookEligible(ctx, hint(model.plexConnection, 4, "m0"))
		if err != nil || !eligible {
			t.Fatalf("WebhookEligible(synchronized library) = %t, %v; want true", eligible, err)
		}
	})

	t.Run("an unknown item causes one full scan, not one per event", func(t *testing.T) {
		unknown := syncdomain.PlaybackRefreshHint{ConnectionID: model.jellyfinConnection.ID, AccountRemoteID: "u1", RemoteItemID: "m99999"}
		first := model.measure(func() {
			report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{unknown})
			if err != nil || report.ScanMode != "full" || report.FallbackReason == "" {
				t.Fatalf("first event for an unknown item = %+v, %v; want a full reconciliation", report, err)
			}
		})
		repeated := model.measure(func() {
			for range 5 {
				report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{unknown})
				if err != nil || report.ScanMode != "targeted" || report.Writes != 0 {
					t.Fatalf("repeated event for an unknown item = %+v, %v; want it skipped", report, err)
				}
			}
		})
		if repeated.requests > 5 || first.requests <= repeated.requests {
			t.Fatalf("unknown item: first event %d requests, five more events %d requests", first.requests, repeated.requests)
		}
	})

	t.Run("a library hidden from a user on another server is left alone", func(t *testing.T) {
		// member5 finishes m3 on Plex. On Jellyfin and Emby that movie is in a
		// library the member cannot open: there is nothing to write there.
		if model.plex.libraryOf("m3") != "ml3" || model.jellyfin.libraryOf("m3") != householdHiddenLibrary {
			t.Fatalf("test setup: m3 is in %s on Plex and %s on Jellyfin", model.plex.libraryOf("m3"), model.jellyfin.libraryOf("m3"))
		}
		model.plex.set(5, "m3", householdState{watched: true, lastPlayed: time.Now().Add(-15 * time.Minute).Unix()})
		report, err := model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{hint(model.plexConnection, 5, "m3")})
		if err != nil || report.Failed != 0 || report.Writes != 0 {
			t.Fatalf("webhook reconcile = %+v, %v; want no write and no failure", report, err)
		}
		if model.jellyfin.refused.Load() != 0 || model.emby.refused.Load() != 0 {
			t.Fatalf("writes into a hidden library: jellyfin %d, emby %d", model.jellyfin.refused.Load(), model.emby.refused.Load())
		}
		// m9 is in the visible library ml3 of nobody: on Jellyfin it is in ml3 too.
		// m10 is in Plex ml3 and Jellyfin ml4, which member5 can open.
		if model.plex.libraryOf("m10") != "ml3" || model.jellyfin.libraryOf("m10") == householdHiddenLibrary {
			t.Fatalf("test setup: m10 is in %s on Plex and %s on Jellyfin", model.plex.libraryOf("m10"), model.jellyfin.libraryOf("m10"))
		}
		model.plex.set(5, "m10", householdState{watched: true, lastPlayed: time.Now().Add(-14 * time.Minute).Unix()})
		report, err = model.sync.ReconcileWebhooks(ctx, []syncdomain.PlaybackRefreshHint{hint(model.plexConnection, 5, "m10")})
		if err != nil || report.Failed != 0 || report.Writes != 2 || !model.jellyfin.get(5, "m10").watched || !model.emby.get(5, "m10").watched {
			t.Fatalf("webhook reconcile for a visible library = %+v, %v", report, err)
		}
	})

	t.Run("polling catches a change that sent no webhook", func(t *testing.T) {
		model.emby.set(3, "m7", householdState{watched: true, lastPlayed: time.Now().Add(-20 * time.Minute).Unix()})
		report, err := model.sync.ReconcilePoll(ctx)
		if err != nil || report.Writes == 0 || report.Failed != 0 {
			t.Fatalf("poll = %+v, %v", report, err)
		}
		if !model.jellyfin.get(3, "m7").watched {
			t.Fatal("Jellyfin did not receive the change found by the poll")
		}
		// member3 has no access to the Plex library of m7 (ml0), so Plex is not written.
		if model.plex.libraryOf("m7") != "ml0" || model.plex.get(3, "m7").watched {
			t.Fatalf("Plex m7 for member3 = %+v in %s; want it untouched", model.plex.get(3, "m7"), model.plex.libraryOf("m7"))
		}
	})

	// Throughout, only the people who did something changed, and Plex never
	// had to refuse a request for a library or for the session list.
	changed := map[int]map[string]bool{1: {"m5": true}, 2: {"e4": true}, 3: {"m7": true}, 5: {"m3": true, "m10": true}}
	for server, snapshots := range bystanders {
		for account := range householdAccounts {
			after := server.snapshot(account)
			for key, value := range snapshots[account] {
				if after[key] != value && !changed[account][key] {
					t.Errorf("%s %s changed from %+v to %+v without an action by that person", householdName(account), key, value, after[key])
				}
			}
			for key := range after {
				if _, existed := snapshots[account][key]; !existed && !changed[account][key] {
					t.Errorf("%s %s appeared without an action by that person", householdName(account), key)
				}
			}
		}
	}
	if model.plex.forbidden.Load() != 0 {
		t.Errorf("Plex refused %d requests", model.plex.forbidden.Load())
	}
	if model.emby.badRequests.Load() != 0 || model.jellyfin.badRequests.Load() != 0 {
		t.Errorf("a server rejected a request: emby %d, jellyfin %d", model.emby.badRequests.Load(), model.jellyfin.badRequests.Load())
	}
}
