package providers

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMediaBrowserListsCarryThePlayDate runs every list request of the adapter
// against a server that answers like the real ones: Jellyfin always sends the
// last play date, Emby sends it in a list only when the list asks for it.
func TestMediaBrowserListsCarryThePlayDate(t *testing.T) {
	t.Parallel()
	for _, kind := range []Kind{Jellyfin, Emby} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var asked []string
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				fields := request.URL.Query().Get("Fields")
				mu.Lock()
				asked = append(asked, fields)
				mu.Unlock()
				userData := map[string]any{"Played": true}
				if kind == Jellyfin || slices.Contains(strings.Split(fields, ","), "UserDataLastPlayedDate") {
					// Emby writes seven fractional digits.
					userData["LastPlayedDate"] = "2026-08-22T10:00:00.0000000Z"
				}
				writer.Header().Set("Content-Type", "application/json")
				writeTestJSON(t, writer, map[string]any{
					"Items":            []any{map[string]any{"Id": "m-1", "Type": "Movie", "Name": "Film", "RunTimeTicks": 3_000_000_000, "UserData": userData}},
					"TotalRecordCount": 1,
				})
			}))
			t.Cleanup(server.Close)

			adapter := NewMediaBrowserAdapter(kind, server.Client())
			request := InventoryRequest{Endpoint: Endpoint{BaseURL: server.URL, Token: "token"}, AccountRemoteID: "user-1", LibraryRemoteID: "lib-1"}
			want := time.Date(2026, 8, 22, 10, 0, 0, 0, time.UTC)
			check := func(list string, played time.Time, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %v", list, err)
				}
				if !played.Equal(want) {
					t.Errorf("%s: last played = %v, want %v", list, played, want)
				}
			}

			inventory, err := adapter.ReadInventory(t.Context(), request)
			if err == nil && len(inventory) != 1 {
				t.Fatalf("inventory = %d items", len(inventory))
			}
			check("inventory", inventory[0].Playback.LastPlayedAt, err)
			account, err := adapter.ReadAccountPlayback(t.Context(), request)
			check("account playback", account[0].Playback.LastPlayedAt, err)
			active, err := adapter.ReadActivePlayback(t.Context(), request)
			check("active playback", active[0].Playback.LastPlayedAt, err)
			progress, err := adapter.ReadInProgress(t.Context(), request)
			check("in progress", progress[0].Playback.LastPlayedAt, err)
			recent, err := adapter.ReadRecentWatched(t.Context(), request, 0, 50)
			check("recently watched", recent.Records[0].Playback.LastPlayedAt, err)

			mu.Lock()
			defer mu.Unlock()
			if len(asked) != 6 {
				t.Fatalf("%d list requests, want 6", len(asked))
			}
			if kind == Jellyfin {
				// Jellyfin is not sent a field name that only Emby knows.
				for _, fields := range asked {
					if strings.Contains(fields, "UserData") {
						t.Errorf("Jellyfin was asked for %q", fields)
					}
				}
			}
		})
	}
}
