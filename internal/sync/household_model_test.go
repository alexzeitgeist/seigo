package sync_test

// A model of one household: Plex, Jellyfin and Emby on shared storage, six
// people with an account on each server, and Plex Home members who each see
// only some Plex libraries. The real provider adapters talk to in-process fake
// servers, and the database is SQLite in a file, so the tests cover the same
// code paths as a deployment and can measure requests and disk writes.

import (
	stdjson "encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"time"
)

const householdAccounts = 6

// householdSize sets the catalogue size. Shows have three seasons.
type householdSize struct {
	movies, shows, episodesPerSeason int
}

func (size householdSize) episodesPerShow() int { return 3 * size.episodesPerSeason }
func (size householdSize) episodes() int        { return size.shows * size.episodesPerShow() }

type householdState struct {
	watched    bool
	positionMS int64
	lastPlayed int64
}

type householdServer struct {
	// dropNextWatched makes the server answer the next "mark watched" request
	// with success without applying it. dropWatched does so for every such
	// request while it is set, dropNextUnwatched for the next "mark unwatched".
	dropNextWatched, dropWatched, dropNextUnwatched atomic.Bool
	// failReadAfterWrite makes the first read of an item after the next write
	// fail once, as if the server were briefly unavailable.
	failReadAfterWrite, failNextItemRead atomic.Bool
	// finishLate makes Plex turn a position in the last tenth of an item into
	// "watched", like a server that applies a "played" threshold to it.
	finishLate atomic.Bool

	size                householdSize
	embyDates           bool
	movieLibs, showLibs int
	mu                  stdsync.Mutex
	state               [householdAccounts]map[string]householdState // key: "m<i>" or "e<i>"
	// shared lists the libraries a Plex account may read; nil means all.
	shared [householdAccounts]map[string]bool
	// hidden lists the libraries a Jellyfin or Emby user's policy does not enable.
	hidden [householdAccounts]map[string]bool

	// refused counts writes to an item the user cannot open.
	requests, bytes, writes, forbidden, badRequests, refused atomic.Int64
}

func (server *householdServer) mediaBrowserLibraries() []string {
	libraries := make([]string, 0, server.movieLibs+server.showLibs)
	for index := range server.movieLibs {
		libraries = append(libraries, "ml"+strconv.Itoa(index))
	}
	for index := range server.showLibs {
		libraries = append(libraries, "sl"+strconv.Itoa(index))
	}
	return libraries
}

// householdBaseTime is "now" for generated play dates.
var householdBaseTime = time.Now().Add(-90 * 24 * time.Hour).Unix()

// householdInitial is the state the three servers agree on before the test changes anything.
func householdInitial(account int, key string) (householdState, bool) {
	index, _ := strconv.Atoi(key[1:])
	last := householdBaseTime + int64(index)
	if key[0] == 'm' {
		if index < 40 {
			// The first movies are reserved for scenarios and start unwatched.
			return householdState{}, false
		}
		if (index*7+account*3)%16 == 0 {
			return householdState{watched: true, lastPlayed: last}, true
		}
		if (index*11+account)%13 == 1 {
			return householdState{positionMS: 600_000, lastPlayed: last}, true
		}
		return householdState{}, false
	}
	if index < 30 {
		return householdState{}, false
	}
	if (index*5+account*7)%19 == 0 {
		return householdState{watched: true, lastPlayed: last}, true
	}
	if (index*13+account)%41 == 3 {
		return householdState{positionMS: 300_000, lastPlayed: last}, true
	}
	return householdState{}, false
}

func newHouseholdServer(size householdSize, movieLibs, showLibs int) *householdServer {
	server := &householdServer{size: size, movieLibs: movieLibs, showLibs: showLibs}
	for account := range householdAccounts {
		server.state[account] = make(map[string]householdState)
		for index := range size.movies {
			key := "m" + strconv.Itoa(index)
			if value, ok := householdInitial(account, key); ok {
				server.state[account][key] = value
			}
		}
		for index := range size.episodes() {
			key := "e" + strconv.Itoa(index)
			if value, ok := householdInitial(account, key); ok {
				server.state[account][key] = value
			}
		}
	}
	return server
}

func (server *householdServer) libraryOf(key string) string {
	index, _ := strconv.Atoi(key[1:])
	if key[0] == 'm' {
		return "ml" + strconv.Itoa(index%server.movieLibs)
	}
	return "sl" + strconv.Itoa((index/server.size.episodesPerShow())%server.showLibs)
}

func (server *householdServer) keysIn(library string, movies, episodes bool) []string {
	keys := make([]string, 0, 512)
	if movies {
		for index := range server.size.movies {
			key := "m" + strconv.Itoa(index)
			if library == "" || server.libraryOf(key) == library {
				keys = append(keys, key)
			}
		}
	}
	if episodes {
		for index := range server.size.episodes() {
			key := "e" + strconv.Itoa(index)
			if library == "" || server.libraryOf(key) == library {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

func (server *householdServer) send(writer http.ResponseWriter, value any) {
	payload, _ := stdjson.Marshal(value)
	server.bytes.Add(int64(len(payload)))
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(payload)
}

func householdDuration(key string) int64 {
	if key[0] == 'm' {
		return 6_000_000
	}
	return 1_500_000
}

func (server *householdServer) path(key string) string {
	index, _ := strconv.Atoi(key[1:])
	if key[0] == 'm' {
		return fmt.Sprintf("/srv/media/movies/Movie %04d (2020)/Movie.%04d.2020.1080p.mkv", index, index)
	}
	perSeason := server.size.episodesPerSeason
	show, rest := index/server.size.episodesPerShow(), index%server.size.episodesPerShow()
	return fmt.Sprintf("/srv/media/shows/Show %02d/Season %d/Show.%02d.S%02dE%02d.mkv", show, rest/perSeason+1, show, rest/perSeason+1, rest%perSeason+1)
}

func (server *householdServer) filtered(account int, keys []string, filter string, sortPlayed bool) []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	if filter != "" {
		kept := keys[:0:0]
		for _, key := range keys {
			value, ok := server.state[account][key]
			if (filter == "watched" && ok && value.watched) || (filter == "progress" && ok && !value.watched && value.positionMS > 0) {
				kept = append(kept, key)
			}
		}
		keys = kept
	}
	if sortPlayed {
		sort.SliceStable(keys, func(left, right int) bool {
			return server.state[account][keys[left]].lastPlayed > server.state[account][keys[right]].lastPlayed
		})
	}
	return keys
}

func (server *householdServer) get(account int, key string) householdState {
	server.mu.Lock()
	defer server.mu.Unlock()
	return server.state[account][key]
}

func (server *householdServer) set(account int, key string, value householdState) {
	server.mu.Lock()
	defer server.mu.Unlock()
	if value == (householdState{}) {
		delete(server.state[account], key)
		return
	}
	server.state[account][key] = value
}

// snapshot copies one account's state for later comparison.
func (server *householdServer) snapshot(account int) map[string]householdState {
	server.mu.Lock()
	defer server.mu.Unlock()
	copied := make(map[string]householdState, len(server.state[account]))
	for key, value := range server.state[account] {
		copied[key] = value
	}
	return copied
}

func (server *householdServer) counters() (requests, writes int64) {
	return server.requests.Load(), server.writes.Load()
}

// ---- Plex ----

func plexRatingKey(key string) string {
	index, _ := strconv.Atoi(key[1:])
	if key[0] == 'm' {
		return strconv.Itoa(1000 + index)
	}
	return strconv.Itoa(100000 + index)
}

func fromPlexRatingKey(ratingKey string) string {
	value, _ := strconv.Atoi(ratingKey)
	if value >= 100000 {
		return "e" + strconv.Itoa(value-100000)
	}
	return "m" + strconv.Itoa(value-1000)
}

func (server *householdServer) plexEntry(account int, key string, full bool) map[string]any {
	value := server.get(account, key)
	entry := map[string]any{"ratingKey": plexRatingKey(key), "duration": householdDuration(key)}
	if value.watched {
		entry["viewCount"] = 1
	}
	if value.positionMS > 0 {
		entry["viewOffset"] = value.positionMS
	}
	if value.lastPlayed > 0 {
		entry["lastViewedAt"] = value.lastPlayed
	}
	if full {
		index, _ := strconv.Atoi(key[1:])
		entry["year"] = 2020
		entry["Media"] = []any{map[string]any{"Part": []any{map[string]any{"file": server.path(key)}}}}
		if key[0] == 'm' {
			entry["type"], entry["title"] = "movie", fmt.Sprintf("Movie %04d", index)
			entry["Guid"] = []any{map[string]string{"id": "tmdb://" + strconv.Itoa(700000+index)}, map[string]string{"id": "imdb://tt" + strconv.Itoa(9000000+index)}}
		} else {
			perSeason := server.size.episodesPerSeason
			show, rest := index/server.size.episodesPerShow(), index%server.size.episodesPerShow()
			entry["type"], entry["title"] = "episode", fmt.Sprintf("Episode %d", rest+1)
			entry["grandparentTitle"] = fmt.Sprintf("Show %02d", show)
			entry["grandparentRatingKey"] = strconv.Itoa(50000 + show)
			entry["parentIndex"], entry["index"] = rest/perSeason+1, rest%perSeason+1
		}
	}
	return entry
}

func (server *householdServer) plexShared(account int, library string) bool {
	return server.shared[account] == nil || server.shared[account][library]
}

func (server *householdServer) servePlex(writer http.ResponseWriter, request *http.Request) {
	server.requests.Add(1)
	account, err := strconv.Atoi(strings.TrimPrefix(request.Header.Get("X-Plex-Token"), "tok-"))
	if err != nil || account < 0 || account >= householdAccounts {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	path, query := request.URL.Path, request.URL.Query()
	switch {
	case path == "/":
		server.send(writer, map[string]any{"MediaContainer": map[string]any{"machineIdentifier": "plex-machine", "friendlyName": "Plex", "version": "1.43"}})
	case path == "/accounts":
		accounts := []any{map[string]any{"id": 0, "name": ""}, map[string]any{"id": 1, "name": householdName(0)}}
		for member := 1; member < householdAccounts; member++ {
			accounts = append(accounts, map[string]any{"id": 72000000 + member, "name": householdName(member)})
		}
		server.send(writer, map[string]any{"MediaContainer": map[string]any{"Account": accounts}})
	case path == "/status/sessions":
		if account != 0 {
			// Only the owner may list sessions.
			server.forbidden.Add(1)
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		server.send(writer, map[string]any{"MediaContainer": map[string]any{}})
	case path == "/library/sections":
		directories := make([]any, 0)
		for index := range server.movieLibs {
			if key := "ml" + strconv.Itoa(index); server.plexShared(account, key) {
				directories = append(directories, map[string]string{"key": key, "title": "Movies " + strconv.Itoa(index), "type": "movie"})
			}
		}
		for index := range server.showLibs {
			if key := "sl" + strconv.Itoa(index); server.plexShared(account, key) {
				directories = append(directories, map[string]string{"key": key, "title": "Shows " + strconv.Itoa(index), "type": "show"})
			}
		}
		server.send(writer, map[string]any{"MediaContainer": map[string]any{"Directory": directories}})
	case strings.HasPrefix(path, "/library/sections/") && strings.HasSuffix(path, "/all"):
		library := strings.TrimSuffix(strings.TrimPrefix(path, "/library/sections/"), "/all")
		if !server.plexShared(account, library) {
			// Plex answers 403 for a section that is not shared with the account.
			server.forbidden.Add(1)
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		start, _ := strconv.Atoi(request.Header.Get("X-Plex-Container-Start"))
		size, _ := strconv.Atoi(request.Header.Get("X-Plex-Container-Size"))
		if query.Get("type") == "2" {
			metadata := make([]any, 0)
			for show := range server.size.shows {
				if "sl"+strconv.Itoa(show%server.showLibs) == library {
					metadata = append(metadata, map[string]any{"ratingKey": strconv.Itoa(50000 + show), "Guid": []any{map[string]string{"id": "tvdb://" + strconv.Itoa(300000+show)}}})
				}
			}
			server.send(writer, map[string]any{"MediaContainer": map[string]any{"totalSize": len(metadata), "Metadata": metadata}})
			return
		}
		filter := ""
		if query.Get("unwatched") == "0" || query.Get("episode.unwatched") == "0" {
			filter = "watched"
		} else if query.Get("inProgress") == "1" || query.Get("episode.inProgress") == "1" {
			filter = "progress"
		}
		keys := server.filtered(account, server.keysIn(library, query.Get("type") == "1", query.Get("type") == "4"), filter, query.Get("sort") != "")
		total := len(keys)
		start = min(start, total)
		end := min(start+size, total)
		metadata := make([]any, 0, end-start)
		for _, key := range keys[start:end] {
			metadata = append(metadata, server.plexEntry(account, key, query.Get("includeGuids") == "1"))
		}
		server.send(writer, map[string]any{"MediaContainer": map[string]any{"totalSize": total, "Metadata": metadata}})
	case strings.HasPrefix(path, "/library/metadata/"):
		key := fromPlexRatingKey(strings.TrimPrefix(path, "/library/metadata/"))
		index, _ := strconv.Atoi(key[1:])
		known := (key[0] == 'm' && index < server.size.movies) || (key[0] == 'e' && index < server.size.episodes())
		if !known || index < 0 || !server.plexShared(account, server.libraryOf(key)) {
			http.NotFound(writer, request)
			return
		}
		server.send(writer, map[string]any{"MediaContainer": map[string]any{"Metadata": []any{server.plexEntry(account, key, false)}}})
	case path == "/:/scrobble":
		server.writes.Add(1)
		server.set(account, fromPlexRatingKey(query.Get("key")), householdState{watched: true, lastPlayed: time.Now().Unix()})
	case path == "/:/unscrobble":
		server.writes.Add(1)
		server.set(account, fromPlexRatingKey(query.Get("key")), householdState{})
	case path == "/:/timeline/":
		server.writes.Add(1)
		position, _ := strconv.ParseInt(query.Get("time"), 10, 64)
		key := fromPlexRatingKey(query.Get("ratingKey"))
		state := householdState{positionMS: position, lastPlayed: time.Now().Unix()}
		if server.finishLate.Load() && position*10 >= householdDuration(key)*9 {
			state = householdState{watched: true, lastPlayed: state.lastPlayed}
		}
		server.set(account, key, state)
	default:
		http.NotFound(writer, request)
	}
}

// ---- Jellyfin / Emby ----

// mediaBrowserEntry is one item of a list or a single item. dated says whether
// the user data carries the last play date.
func (server *householdServer) mediaBrowserEntry(account int, key string, full, dated bool) map[string]any {
	value := server.get(account, key)
	userData := map[string]any{"Played": value.watched, "PlaybackPositionTicks": value.positionMS * 10_000}
	if value.lastPlayed > 0 && dated {
		userData["LastPlayedDate"] = time.Unix(value.lastPlayed, 0).UTC().Format(time.RFC3339)
	}
	entry := map[string]any{"Id": key, "RunTimeTicks": householdDuration(key) * 10_000, "UserData": userData}
	if full {
		index, _ := strconv.Atoi(key[1:])
		entry["ProductionYear"], entry["Path"] = 2020, server.path(key)
		if key[0] == 'm' {
			entry["Type"], entry["Name"] = "Movie", fmt.Sprintf("Movie %04d", index)
			entry["ProviderIds"] = map[string]string{"Tmdb": strconv.Itoa(700000 + index), "Imdb": "tt" + strconv.Itoa(9000000+index)}
		} else {
			perSeason := server.size.episodesPerSeason
			show, rest := index/server.size.episodesPerShow(), index%server.size.episodesPerShow()
			entry["Type"], entry["Name"] = "Episode", fmt.Sprintf("Episode %d", rest+1)
			entry["SeriesId"], entry["SeriesName"] = "s"+strconv.Itoa(show), fmt.Sprintf("Show %02d", show)
			entry["ParentIndexNumber"], entry["IndexNumber"] = rest/perSeason+1, rest%perSeason+1
			entry["ProviderIds"] = map[string]string{}
		}
	}
	return entry
}

func (server *householdServer) serveMediaBrowser(writer http.ResponseWriter, request *http.Request) {
	server.requests.Add(1)
	path, query := request.URL.Path, request.URL.Query()
	switch {
	case path == "/System/Info":
		server.send(writer, map[string]string{"Id": "mb-" + request.Host, "ServerName": "MediaBrowser", "Version": "1"})
	case path == "/Sessions":
		server.send(writer, []any{})
	case path == "/Users":
		users := make([]any, 0)
		for account := range householdAccounts {
			users = append(users, map[string]any{"Id": "u" + strconv.Itoa(account), "Name": householdName(account), "Policy": map[string]bool{"IsAdministrator": account == 0}})
		}
		server.send(writer, users)
	case path == "/Library/VirtualFolders":
		folders := make([]any, 0)
		for _, library := range server.mediaBrowserLibraries() {
			folder := map[string]string{"ItemId": library, "Name": "Library " + library, "CollectionType": "movies"}
			if library[0] == 's' {
				folder["CollectionType"] = "tvshows"
			}
			if server.embyDates {
				// Emby names a library by number in the API and by GUID in a policy.
				folder["Guid"] = "guid-" + library
			}
			folders = append(folders, folder)
		}
		server.send(writer, folders)
	case strings.HasPrefix(path, "/Users/"):
		parts := strings.Split(strings.TrimPrefix(path, "/Users/"), "/")
		account, _ := strconv.Atoi(strings.TrimPrefix(parts[0], "u"))
		switch {
		case len(parts) == 1:
			enabled := make([]string, 0)
			for _, library := range server.mediaBrowserLibraries() {
				if !server.hidden[account][library] {
					if server.embyDates {
						library = "guid-" + library
					}
					enabled = append(enabled, library)
				}
			}
			server.send(writer, map[string]any{"Id": parts[0], "Policy": map[string]any{"EnableAllFolders": len(server.hidden[account]) == 0, "EnabledFolders": enabled}})
		case len(parts) == 2 && parts[1] == "Items":
			library := query.Get("ParentId")
			filter := map[string]string{"IsPlayed": "watched", "IsResumable": "progress"}[query.Get("Filters")]
			keys := server.keysIn(library, true, true)
			// Emby lists nothing from a library the user cannot open. Jellyfin
			// lists it when the library is named, and only refuses writes.
			if server.embyDates || library == "" {
				visible := keys[:0:0]
				for _, key := range keys {
					if !server.hidden[account][server.libraryOf(key)] {
						visible = append(visible, key)
					}
				}
				keys = visible
			}
			keys = server.filtered(account, keys, filter, query.Get("SortBy") == "DatePlayed")
			full := strings.Contains(query.Get("Fields"), "Path")
			// Emby leaves the play date out of a list unless it is asked for.
			dated := !server.embyDates || strings.Contains(query.Get("Fields"), "UserDataLastPlayedDate")
			items := make([]any, 0, len(keys))
			if strings.Contains(query.Get("IncludeItemTypes"), "Series") {
				for show := range server.size.shows {
					if library == "" || "sl"+strconv.Itoa(show%server.showLibs) == library {
						items = append(items, map[string]any{"Id": "s" + strconv.Itoa(show), "Type": "Series", "Name": fmt.Sprintf("Show %02d", show), "ProviderIds": map[string]string{"Tvdb": strconv.Itoa(300000 + show)}})
					}
				}
			}
			for _, key := range keys {
				items = append(items, key)
			}
			total := len(items)
			start, _ := strconv.Atoi(query.Get("StartIndex"))
			limit, _ := strconv.Atoi(query.Get("Limit"))
			start = min(start, total)
			end := min(start+limit, total)
			page := make([]any, 0, end-start)
			for _, value := range items[start:end] {
				if key, ok := value.(string); ok {
					page = append(page, server.mediaBrowserEntry(account, key, full, dated))
				} else {
					page = append(page, value)
				}
			}
			server.send(writer, map[string]any{"Items": page, "TotalRecordCount": total})
		case len(parts) == 3 && parts[1] == "Items":
			if server.failNextItemRead.Swap(false) {
				writer.WriteHeader(http.StatusInternalServerError)
				return
			}
			index, err := strconv.Atoi(parts[2][1:])
			if err != nil || (parts[2][0] == 'm' && index >= server.size.movies) || (parts[2][0] == 'e' && index >= server.size.episodes()) {
				http.NotFound(writer, request)
				return
			}
			server.send(writer, server.mediaBrowserEntry(account, parts[2], false, true))
		case len(parts) >= 3 && (parts[1] == "PlayedItems" || (len(parts) == 4 && parts[3] == "UserData")) && server.hidden[account][server.libraryOf(parts[2])]:
			// A user cannot change user data in a library that is hidden from them.
			server.refused.Add(1)
			http.NotFound(writer, request)
		case len(parts) == 3 && parts[1] == "PlayedItems":
			server.writes.Add(1)
			if server.failReadAfterWrite.Swap(false) {
				server.failNextItemRead.Store(true)
			}
			if request.Method == http.MethodDelete {
				if !server.dropNextUnwatched.Swap(false) {
					server.set(account, parts[2], householdState{})
				}
			} else {
				played := time.Now().Unix()
				if raw := query.Get("DatePlayed"); raw != "" {
					// Jellyfin binds ISO 8601; Emby parses exactly yyyyMMddHHmmss.
					layout := time.RFC3339
					if server.embyDates {
						layout = "20060102150405"
					}
					parsed, err := time.Parse(layout, raw)
					if err != nil {
						server.badRequests.Add(1)
						writer.WriteHeader(http.StatusBadRequest)
						return
					}
					played = parsed.Unix()
				}
				if !server.dropNextWatched.Swap(false) && !server.dropWatched.Load() {
					server.set(account, parts[2], householdState{watched: true, lastPlayed: played})
				}
			}
			server.send(writer, map[string]any{})
		case len(parts) == 4 && parts[3] == "UserData":
			server.writes.Add(1)
			var body struct {
				PlaybackPositionTicks int64
				LastPlayedDate        string
			}
			raw, _ := io.ReadAll(request.Body)
			_ = stdjson.Unmarshal(raw, &body)
			played := time.Now().Unix()
			if parsed, err := time.Parse(time.RFC3339, body.LastPlayedDate); err == nil {
				played = parsed.Unix()
			}
			server.set(account, parts[2], householdState{positionMS: body.PlaybackPositionTicks / 10_000, lastPlayed: played})
			server.send(writer, map[string]any{})
		default:
			http.NotFound(writer, request)
		}
	default:
		http.NotFound(writer, request)
	}
}

func householdName(account int) string {
	if account == 0 {
		return "alex"
	}
	return "member" + strconv.Itoa(account)
}

// householdCloud answers like plex.tv for an owner whose other accounts are
// Plex Home members without a PIN: the Home listing names them by UUID and
// numeric ID, the share listing only by numeric ID together with a token.
func householdCloud() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v2/user":
			_, _ = writer.Write([]byte(`{"id":72000000,"uuid":"uuid-0","username":"alex","title":"alex","friendlyName":""}`))
		case "/api/v2/home/users":
			users := []string{`{"id":72000000,"uuid":"uuid-0","title":"alex","username":"alex","friendlyName":"","admin":true,"protected":false}`}
			for member := 1; member < householdAccounts; member++ {
				users = append(users, fmt.Sprintf(`{"id":%d,"uuid":"uuid-%d","title":%q,"username":null,"friendlyName":%q,"admin":false,"restricted":true,"protected":false}`,
					72000000+member, member, householdName(member), householdName(member)))
			}
			_, _ = writer.Write([]byte(`{"id":1,"name":"home","users":[` + strings.Join(users, ",") + `]}`))
		case "/api/users":
			var users strings.Builder
			for member := 1; member < householdAccounts; member++ {
				fmt.Fprintf(&users, `<User id="%d" title=%q home="1" restricted="1" protected="0"/>`, 72000000+member, householdName(member))
			}
			_, _ = writer.Write([]byte("<MediaContainer>" + users.String() + "</MediaContainer>"))
		case "/api/servers/plex-machine/shared_servers":
			var shares strings.Builder
			for member := 1; member < householdAccounts; member++ {
				fmt.Fprintf(&shares, `<SharedServer userID="%d" accessToken="tok-%d"/>`, 72000000+member, member)
			}
			_, _ = writer.Write([]byte("<MediaContainer>" + shares.String() + "</MediaContainer>"))
		default:
			http.NotFound(writer, request)
		}
	}))
}
