package automation

import (
	"bufio"
	"bytes"
	stdjson "encoding/json"
	"mime/multipart"
	"os"
	"strings"
	"testing"
)

// The fixtures hold the structure of webhook payloads recorded from Plex
// (native webhooks), Jellyfin (Webhook plugin, generic destination with all
// properties) and Emby (notification webhooks). Every value was replaced by a
// placeholder; names, types and nesting are the servers' own.
const (
	routeIgnored   = "ignored"
	routeProgress  = "refresh item, batched"
	routeImmediate = "refresh item"
	routeDeferred  = "full reconciliation, deferred"
)

func TestRecordedWebhookShapesAreRouted(t *testing.T) {
	expected := map[string]string{
		"plex admin.database.backup": routeIgnored,
		"plex library.new":           routeDeferred,
		"plex library.on.deck":       routeDeferred,
		"plex media.play":            routeProgress,
		"plex media.resume":          routeProgress,
		"plex playback.started":      routeProgress,
		"plex media.pause":           routeImmediate,
		"plex media.stop":            routeImmediate,
		"plex media.scrobble":        routeImmediate,

		"jellyfin ItemAdded/Movie":                        routeDeferred,
		"jellyfin ItemAdded/Series":                       routeDeferred,
		"jellyfin ItemAdded/Season":                       routeDeferred,
		"jellyfin ItemAdded/Episode":                      routeDeferred,
		"jellyfin PlaybackStart/Movie":                    routeProgress,
		"jellyfin PlaybackStart/Episode":                  routeProgress,
		"jellyfin UserDataSaved/PlaybackStart/Movie":      routeProgress,
		"jellyfin UserDataSaved/PlaybackStart/Episode":    routeProgress,
		"jellyfin UserDataSaved/PlaybackProgress/Movie":   routeProgress,
		"jellyfin UserDataSaved/PlaybackProgress/Episode": routeProgress,
		"jellyfin PlaybackStop/Movie":                     routeImmediate,
		"jellyfin PlaybackStop/Episode":                   routeImmediate,
		"jellyfin UserDataSaved/PlaybackFinished/Movie":   routeImmediate,
		"jellyfin UserDataSaved/PlaybackFinished/Episode": routeImmediate,
		"jellyfin UserDataSaved/TogglePlayed/Movie":       routeImmediate,
		"jellyfin UserDataSaved/TogglePlayed/Episode":     routeImmediate,
		"jellyfin UserDataSaved/UpdateUserData/Movie":     routeImmediate,
		"jellyfin UserDataSaved/UpdateUserData/Episode":   routeImmediate,

		"emby library.new/Movie":         routeDeferred,
		"emby library.new/Episode":       routeDeferred,
		"emby playback.start/Movie":      routeProgress,
		"emby playback.start/Episode":    routeProgress,
		"emby playback.unpause/Movie":    routeProgress,
		"emby playback.pause/Movie":      routeImmediate,
		"emby playback.stop/Movie":       routeImmediate,
		"emby playback.stop/Episode":     routeImmediate,
		"emby item.markplayed/Movie":     routeImmediate,
		"emby item.markplayed/Episode":   routeImmediate,
		"emby item.markunplayed/Movie":   routeImmediate,
		"emby item.markunplayed/Episode": routeImmediate,
		// Live TV is not synchronized.
		"emby playback.start/TvChannel":   routeIgnored,
		"emby playback.pause/TvChannel":   routeIgnored,
		"emby playback.unpause/TvChannel": routeIgnored,
		"emby playback.stop/TvChannel":    routeIgnored,
	}

	file, err := os.Open("testdata/webhooks.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 8<<20)
	seen := make(map[string]bool, len(expected))
	for scanner.Scan() {
		var fixture struct {
			Sender      string             `json:"sender"`
			Event       string             `json:"event"`
			ContentType string             `json:"content_type"`
			Payload     stdjson.RawMessage `json:"payload"`
		}
		if err := stdjson.Unmarshal(scanner.Bytes(), &fixture); err != nil {
			t.Fatal(err)
		}
		name := fixture.Sender + " " + fixture.Event
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			body, contentType := []byte(fixture.Payload), fixture.ContentType
			if strings.HasPrefix(contentType, "multipart/form-data") {
				// Plex posts the JSON document as the "payload" form field.
				var buffer bytes.Buffer
				writer := multipart.NewWriter(&buffer)
				if err := writer.WriteField("payload", string(fixture.Payload)); err != nil {
					t.Fatal(err)
				}
				_ = writer.Close()
				body, contentType = buffer.Bytes(), writer.FormDataContentType()
			}
			event := parseWebhook("connection", contentType, body)
			route := "unclassified"
			switch {
			case event.ignored:
				route = routeIgnored
			case event.deferred:
				route = routeDeferred
			case len(event.request.hints) == 1 && event.progress:
				route = routeProgress
			case len(event.request.hints) == 1:
				route = routeImmediate
			}
			want, known := expected[name]
			if !known {
				t.Fatalf("fixture has no expected route; parsed as %q", route)
			}
			if route != want {
				t.Fatalf("route = %q (event %q, fallback %q), want %q", route, event.request.eventName, event.request.fallbackReason, want)
			}
			if route != routeProgress && route != routeImmediate {
				return
			}
			hint := event.request.hints[0]
			if hint.RemoteItemID == "" {
				t.Fatal("item is not identified")
			}
			// Plex names the account; Jellyfin and Emby send its ID.
			if fixture.Sender == "plex" && (hint.AccountName == "" || hint.LibraryRemoteID == "") {
				t.Fatalf("Plex hint = %+v, want account name and library", hint)
			}
			if fixture.Sender != "plex" && hint.AccountRemoteID == "" {
				t.Fatalf("%s hint = %+v, want account ID", fixture.Sender, hint)
			}
		})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for name := range expected {
		if !seen[name] {
			t.Errorf("no fixture for %q", name)
		}
	}
}

func TestWebhookEventClassification(t *testing.T) {
	tests := []struct {
		name, payload string
		ignored       bool
		deferred      bool
		reason        string
	}{
		{name: "Emby test notification", payload: `{"Event":"system.notificationtest"}`, ignored: true},
		{name: "Emby scheduled task", payload: `{"Event":"scheduledtasks.completed"}`, ignored: true},
		{name: "Emby favorite", payload: `{"Event":"item.markfavorite","User":{"Id":"u"},"Item":{"Id":"1","Type":"Movie"}}`, ignored: true},
		{name: "Emby music added", payload: `{"Event":"library.new","Item":{"Id":"1","Type":"Audio"}}`, ignored: true},
		{name: "Plex music added", payload: `{"event":"library.new","Metadata":{"type":"track","librarySectionID":3}}`, ignored: true},
		{name: "Jellyfin plugin update", payload: `{"NotificationType":"PluginUpdated"}`, ignored: true},
		{name: "Jellyfin item removed", payload: `{"NotificationType":"ItemDeleted","ItemType":"Movie","ItemId":"a"}`, deferred: true, reason: "library_event"},
		{name: "unknown event", payload: `{"event":"something.new"}`, deferred: true, reason: "non_playback_event"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event := parseWebhook("connection", "application/json", []byte(test.payload))
			if event.ignored != test.ignored || event.deferred != test.deferred {
				t.Fatalf("ignored = %t, deferred = %t; want %t, %t", event.ignored, event.deferred, test.ignored, test.deferred)
			}
			if test.deferred && event.request.fallbackReason != test.reason {
				t.Fatalf("reason = %q, want %q", event.request.fallbackReason, test.reason)
			}
		})
	}
}

func TestPlexLibraryEventNamesItsLibrary(t *testing.T) {
	for _, payload := range []string{
		`{"event":"library.new","Metadata":{"type":"episode","librarySectionID":16}}`,
		`{"event":"library.new","Metadata":{"type":"episode","librarySectionID":"16"}}`,
	} {
		event := parseWebhook("connection", "application/json", []byte(payload))
		if !event.deferred || event.account == nil || event.account.LibraryRemoteID != "16" || event.account.ConnectionID != "connection" {
			t.Fatalf("event = %+v, account = %+v", event, event.account)
		}
	}
}
