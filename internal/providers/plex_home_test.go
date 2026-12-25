package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// plexHomeFixture answers like plex.tv and a Plex Media Server do for an owner
// with Plex Home members. The Home listing identifies a member by UUID and
// numeric ID. The share listing knows the same member only by numeric ID and
// carries the token of its share. A friend outside the Home has a share too.
type plexHomeFixture struct {
	cloud, server *httptest.Server
	switchQueries []string
}

func newPlexHomeFixture(t *testing.T) *plexHomeFixture {
	t.Helper()
	fixture := &plexHomeFixture{}
	fixture.cloud = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v2/user":
			_, _ = writer.Write([]byte(`{"id":72000001,"uuid":"aaaa000000000001","username":"owner","title":"owner","friendlyName":"","email":"owner@example.invalid","home":true,"homeAdmin":true}`))
		case "/api/v2/home/users":
			_, _ = writer.Write([]byte(`{"id":1,"name":"home","guestUserID":0,"users":[
				{"id":72000001,"uuid":"aaaa000000000001","title":"owner","username":"owner","email":"owner@example.invalid","friendlyName":"","admin":true,"guest":false,"restricted":false,"protected":false,"hasPassword":true},
				{"id":72000002,"uuid":"aaaa000000000002","title":"Robin","username":null,"email":null,"friendlyName":"Robin","admin":false,"guest":false,"restricted":true,"protected":false,"hasPassword":false},
				{"id":72000003,"uuid":"aaaa000000000003","title":"Sam S.","username":null,"email":null,"friendlyName":"Sam S.","admin":false,"guest":false,"restricted":true,"protected":false,"hasPassword":false},
				{"id":72000005,"uuid":"aaaa000000000005","title":"Guest","username":null,"email":null,"friendlyName":"Guest","admin":false,"guest":false,"restricted":true,"protected":true,"hasPassword":false}]}`))
		case "/api/users":
			_, _ = writer.Write([]byte(`<MediaContainer friendlyName="myPlex" identifier="com.plexapp.plugins.myplex" machineIdentifier="x" totalSize="3" size="3">
				<User id="72000002" title="Robin" thumb="https://plex.tv/users/aaaa000000000002/avatar?c=1" protected="0" home="1" restricted="1" allowSync="0" filterAll=""><Server id="1" serverId="1" machineIdentifier="machine" name="Server" owned="0" allLibraries="0"/></User>
				<User id="72000003" title="Sam S." thumb="https://plex.tv/users/aaaa000000000003/avatar?c=1" protected="0" home="1" restricted="1" allowSync="0" filterAll=""><Server id="2" serverId="1" machineIdentifier="machine" name="Server" owned="0" allLibraries="0"/></User>
				<User id="11900004" title="friend" username="friend" email="friend@example.invalid" thumb="https://plex.tv/users/bbbb000000000004/avatar?c=1" protected="0" home="0" restricted="0" allowSync="0" filterAll=""><Server id="3" serverId="1" machineIdentifier="machine" name="Server" owned="0" allLibraries="0"/></User>
			</MediaContainer>`))
		case "/api/servers/machine/shared_servers":
			_, _ = writer.Write([]byte(`<MediaContainer friendlyName="myPlex" size="3">
				<SharedServer id="1" username="" email="" userID="72000002" accessToken="token-robin" name="Server" owned="0" allLibraries="0"><Section id="1" key="1" title="Movies" type="movie" shared="1"/><Section id="2" key="2" title="Shows" type="show" shared="0"/></SharedServer>
				<SharedServer id="2" username="" email="" userID="72000003" accessToken="token-sam" name="Server" owned="0" allLibraries="0"><Section id="1" key="1" title="Movies" type="movie" shared="0"/><Section id="2" key="2" title="Shows" type="show" shared="1"/></SharedServer>
				<SharedServer id="3" username="friend" email="friend@example.invalid" userID="11900004" accessToken="token-friend" name="Server" owned="0" allLibraries="0"/>
			</MediaContainer>`))
		case "/api/v2/home/users/aaaa000000000005/switch":
			fixture.switchQueries = append(fixture.switchQueries, request.URL.RawQuery)
			if pin := request.URL.Query().Get("pin"); pin != "" && pin != "1234" {
				writer.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = writer.Write([]byte(`{"authToken":"profile-token"}`))
		case "/api/v2/resources":
			if request.Header.Get("X-Plex-Token") != "profile-token" {
				writer.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = writer.Write([]byte(`[{"provides":"client","clientIdentifier":"other","accessToken":"wrong"},{"provides":"server","clientIdentifier":"machine","accessToken":"token-guest"}]`))
		default:
			http.NotFound(writer, request)
		}
	}))
	fixture.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/accounts":
			// The server knows the owner as account 1 and everyone else by the
			// numeric plex.tv ID. Its names are the ones webhooks carry.
			_, _ = writer.Write([]byte(`{"MediaContainer":{"size":6,"Account":[
				{"id":0,"key":"/accounts/0","name":""},
				{"id":1,"key":"/accounts/1","name":"owner"},
				{"id":72000002,"key":"/accounts/72000002","name":"Robin"},
				{"id":72000003,"key":"/accounts/72000003","name":"sam"},
				{"id":72000005,"key":"/accounts/72000005","name":"Guest"},
				{"id":11900004,"key":"/accounts/11900004","name":"friend"}]}}`))
		case "/library/sections":
			sections := map[string]string{
				"owner-token": `{"key":"1","title":"Movies","type":"movie"},{"key":"2","title":"Shows","type":"show"},{"key":"3","title":"Music","type":"artist"}`,
				"token-robin": `{"key":"1","title":"Movies","type":"movie"}`,
				"token-sam":   `{"key":"2","title":"Shows","type":"show"}`,
			}[request.Header.Get("X-Plex-Token")]
			_, _ = writer.Write([]byte(`{"MediaContainer":{"Directory":[` + sections + `]}}`))
		case "/library/sections/2/all":
			if request.Header.Get("X-Plex-Token") == "token-robin" {
				writer.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = writer.Write([]byte(`{"MediaContainer":{"totalSize":0,"Metadata":[]}}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(fixture.cloud.Close)
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (fixture *plexHomeFixture) adapter() *PlexAdapter {
	return NewPlexAdapter(&http.Client{Timeout: 2 * time.Second}, fixture.cloud.URL)
}

func TestPlexHomeMembersAreDiscoveredOnceWithTheirShareTokens(t *testing.T) {
	fixture := newPlexHomeFixture(t)
	accounts, err := fixture.adapter().DiscoverAccounts(t.Context(), Endpoint{BaseURL: fixture.server.URL, Token: "owner-token"}, ServerInfo{ID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	type account struct {
		remoteID string
		state    CredentialState
		token    string
		admin    bool
	}
	got := make(map[string]account, len(accounts))
	for _, discovered := range accounts {
		if _, duplicate := got[discovered.Name]; duplicate {
			t.Fatalf("account %q was discovered twice: %+v", discovered.Name, accounts)
		}
		got[discovered.Name] = account{discovered.RemoteID, discovered.CredentialState, discovered.Token, discovered.IsAdministrator}
	}
	want := map[string]account{
		"owner": {"aaaa000000000001", CredentialConnection, "", true},
		"Robin": {"aaaa000000000002", CredentialAccount, "token-robin", false},
		// The server's own name replaces the plex.tv display name "Sam S.".
		"sam": {"aaaa000000000003", CredentialAccount, "token-sam", false},
		// A Home member without a share still needs a profile switch.
		"Guest":  {"aaaa000000000005", CredentialRequiresPIN, "", false},
		"friend": {"11900004", CredentialAccount, "token-friend", false},
	}
	if len(got) != len(want) {
		t.Fatalf("accounts = %+v, want %d", accounts, len(want))
	}
	for name, expected := range want {
		if got[name] != expected {
			t.Errorf("account %q = %+v, want %+v", name, got[name], expected)
		}
	}
}

func TestPlexAccountsKeepPlexTVNamesWhenTheServerDoesNotListAccounts(t *testing.T) {
	fixture := newPlexHomeFixture(t)
	unreachable := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(unreachable.Close)
	accounts, err := fixture.adapter().DiscoverAccounts(t.Context(), Endpoint{BaseURL: unreachable.URL, Token: "owner-token"}, ServerInfo{ID: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool, len(accounts))
	for _, account := range accounts {
		names[account.Name] = true
	}
	if len(accounts) != 5 || !names["Sam S."] || !names["owner"] {
		t.Fatalf("accounts = %+v, want the plex.tv names", accounts)
	}
}

func TestPlexProfileSwitchAcceptsAProfileWithoutPIN(t *testing.T) {
	fixture := newPlexHomeFixture(t)
	adapter := fixture.adapter()
	request := AccountCredentialRequest{Endpoint: Endpoint{Token: "owner-token"}, ServerID: "machine", AccountRemoteID: "aaaa000000000005"}

	token, err := adapter.ProvisionAccountCredential(t.Context(), request)
	if err != nil || token != "token-guest" {
		t.Fatalf("switch without PIN = %q, %v", token, err)
	}
	request.PIN = "1234"
	if token, err = adapter.ProvisionAccountCredential(t.Context(), request); err != nil || token != "token-guest" {
		t.Fatalf("switch with PIN = %q, %v", token, err)
	}
	if len(fixture.switchQueries) != 2 || fixture.switchQueries[0] != "" || fixture.switchQueries[1] != "pin=1234" {
		t.Fatalf("switch queries = %q, want none and then the PIN", fixture.switchQueries)
	}
	request.PIN = "0000"
	if _, err = adapter.ProvisionAccountCredential(t.Context(), request); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong PIN error = %v, want ErrUnauthorized", err)
	}
	for _, pin := range []string{"12", "12345", "12a4"} {
		request.PIN = pin
		if _, err = adapter.ProvisionAccountCredential(t.Context(), request); !errors.Is(err, errPlexPINFormat) {
			t.Fatalf("PIN %q error = %v, want the format error", pin, err)
		}
	}
	if len(fixture.switchQueries) != 3 {
		t.Fatalf("a malformed PIN reached plex.tv: %q", fixture.switchQueries)
	}
}

func TestPlexAccountSeesOnlyItsSharedLibraries(t *testing.T) {
	fixture := newPlexHomeFixture(t)
	adapter := fixture.adapter()
	for token, want := range map[string][]string{
		"owner-token": {"1", "3", "2"}, // sorted by title: Movies, Music, Shows
		"token-robin": {"1"},
		"token-sam":   {"2"},
	} {
		libraries, err := adapter.AccessibleLibraries(t.Context(), Endpoint{BaseURL: fixture.server.URL, Token: token}, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(libraries) != len(want) {
			t.Fatalf("%s libraries = %v, want %v", token, libraries, want)
		}
		for index := range want {
			if libraries[index] != want[index] {
				t.Fatalf("%s libraries = %v, want %v", token, libraries, want)
			}
		}
	}
	// A library that is not shared answers 403, which is not a broken credential.
	_, err := adapter.ReadInventory(context.Background(), InventoryRequest{
		Endpoint: Endpoint{BaseURL: fixture.server.URL, Token: "token-robin"}, LibraryRemoteID: "2", CollectionType: "show",
	})
	if !errors.Is(err, ErrForbidden) || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unshared library error = %v, want ErrForbidden that also matches ErrUnauthorized", err)
	}
}

func TestRejectedCredentialIsNotReportedAsForbidden(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	_, err := NewPlexAdapter(server.Client(), server.URL).DiscoverLibraries(t.Context(), Endpoint{BaseURL: server.URL, Token: "expired"})
	if !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrForbidden) {
		t.Fatalf("error = %v, want ErrUnauthorized only", err)
	}
}

func TestWatchedDateUsesEachServersFormat(t *testing.T) {
	playedAt := time.Date(2026, 12, 25, 9, 30, 5, 0, time.FixedZone("CET", 3600))
	for kind, want := range map[Kind]string{Jellyfin: "2026-12-25T08:30:05Z", Emby: "20261225083005"} {
		var received string
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodPost && request.URL.Path == "/Users/user/PlayedItems/item" {
				received = request.URL.Query().Get("DatePlayed")
			}
			_, _ = writer.Write([]byte(`{}`))
		}))
		err := NewMediaBrowserAdapter(kind, server.Client()).WritePlaybackState(t.Context(), StateWriteRequest{
			Endpoint: Endpoint{BaseURL: server.URL, Token: "key"}, AccountRemoteID: "user", RemoteItemID: "item",
			Playback: Playback{Status: PlaybackWatched, LastPlayedAt: playedAt},
		})
		server.Close()
		if err != nil || received != want {
			t.Errorf("%s DatePlayed = %q (%v), want %q", kind, received, err, want)
		}
	}
}

func TestMediaBrowserUserSeesOnlyThePoliciesLibraries(t *testing.T) {
	// Jellyfin names a library by the GUID the policy uses; Emby has a numeric library ID next to it.
	for kind, folders := range map[Kind]string{
		Jellyfin: `[{"Name":"Movies","ItemId":"a1a1a1a1b2b2c3c3d4d4e5e5e5e5e5e5"},{"Name":"Kids","ItemId":"0f0f0f0fa1a1b2b2c3c3d4d4d4d4d4d4"},{"Name":"Shows","ItemId":"5e5e5e5ef6f6a7a7b8b8c9c9c9c9c9c9"}]`,
		Emby:     `[{"Name":"Movies","ItemId":"3","Guid":"a1a1a1a1b2b2c3c3d4d4e5e5e5e5e5e5"},{"Name":"Kids","ItemId":"13","Guid":"0f0f0f0fa1a1b2b2c3c3d4d4d4d4d4d4"},{"Name":"Shows","ItemId":"5","Guid":"5e5e5e5ef6f6a7a7b8b8c9c9c9c9c9c9"}]`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/Users/admin":
				_, _ = writer.Write([]byte(`{"Id":"admin","Policy":{"EnableAllFolders":true,"EnabledFolders":[]}}`))
			case "/Users/child":
				_, _ = writer.Write([]byte(`{"Id":"child","Policy":{"EnableAllFolders":false,"EnabledFolders":["0F0F0F0F-A1A1-B2B2-C3C3-D4D4D4D4D4D4","5e5e5e5ef6f6a7a7b8b8c9c9c9c9c9c9","00000000000000000000000000000000"]}}`))
			case "/Library/VirtualFolders":
				_, _ = writer.Write([]byte(folders))
			default:
				http.NotFound(writer, request)
			}
		}))
		adapter := NewMediaBrowserAdapter(kind, server.Client())
		endpoint := Endpoint{BaseURL: server.URL, Token: "key"}
		all, err := adapter.AccessibleLibraries(t.Context(), endpoint, "admin")
		if err != nil || all != nil {
			t.Errorf("%s administrator libraries = %v, %v; want nil for no restriction", kind, all, err)
		}
		limited, err := adapter.AccessibleLibraries(t.Context(), endpoint, "child")
		want := map[Kind][]string{Jellyfin: {"0f0f0f0fa1a1b2b2c3c3d4d4d4d4d4d4", "5e5e5e5ef6f6a7a7b8b8c9c9c9c9c9c9"}, Emby: {"13", "5"}}[kind]
		if err != nil || len(limited) != 2 || limited[0] != want[0] || limited[1] != want[1] {
			t.Errorf("%s child libraries = %v, %v; want %v", kind, limited, err, want)
		}
		if _, err := adapter.AccessibleLibraries(t.Context(), endpoint, "missing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s unknown user error = %v, want ErrNotFound", kind, err)
		}
		server.Close()
	}
}
