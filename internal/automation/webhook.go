package automation

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"slices"
	"strings"
	"time"

	syncdomain "github.com/nuxencs/seigo/internal/sync"
)

type webhookEvent struct {
	account *syncdomain.PlaybackRefreshHint
	request reconcileRequest
	// progress marks an event sent while playback keeps running.
	progress bool
	ignored  bool
	// deferred marks an event that names no playback change of one item, such
	// as new media. It leads to one delayed full reconciliation.
	deferred bool
}

type progressBatch struct {
	request     reconcileRequest
	first, last time.Time
	timer       *time.Timer
}

// deferredBatch collects events that each ask for a full reconciliation.
type deferredBatch struct {
	request reconcileRequest
	first   time.Time
	timer   *time.Timer
}

const (
	// deferredQuietPeriod is how long no further library event may arrive
	// before the reconciliation runs. Servers announce new media one item at
	// a time, and each server finishes its own library scan at a different
	// moment.
	deferredQuietPeriod = 2 * time.Minute
	// deferredMaximumWait bounds the delay while events keep arriving.
	deferredMaximumWait = 10 * time.Minute
)

// ignoredEventPrefixes are Emby event groups that never change playback state.
var ignoredEventPrefixes = []string{"system.", "user.", "users.", "plugins.", "packages.", "devices.", "livetv.", "recordings.", "scheduledtasks.", "external.", "activitylog."}

func parseWebhook(connectionID, contentType string, payload []byte) webhookEvent {
	result := webhookEvent{request: reconcileRequest{trigger: TriggerWebhook, connectionID: connectionID, events: 1, fallbackReason: "invalid_payload"}}
	jsonPayload := payload
	mediaType, parameters, err := mime.ParseMediaType(contentType)
	if err == nil && mediaType == "multipart/form-data" {
		boundary := parameters["boundary"]
		if boundary == "" {
			return result
		}
		parts := multipart.NewReader(bytes.NewReader(payload), boundary)
		jsonPayload = nil
		for {
			part, partErr := parts.NextPart()
			if errors.Is(partErr, io.EOF) {
				break
			}
			if partErr != nil {
				return result
			}
			if part.FormName() == "payload" {
				jsonPayload, err = io.ReadAll(part)
				_ = part.Close()
				if err != nil {
					return result
				}
				break
			}
			_ = part.Close()
		}
	}
	if len(jsonPayload) == 0 {
		return result
	}
	var event struct {
		SaveReason string `json:"SaveReason"`
		// Plex sends "event", Emby sends "Event"; JSON names are matched exactly.
		Event            string `json:"event"`
		EmbyEvent        string `json:"Event"`
		NotificationType string `json:"NotificationType"`
		UserID           string `json:"UserId"`
		Username         string `json:"Username"`
		NotificationUser string `json:"NotificationUsername"`
		ItemID           string `json:"ItemId"`
		ItemType         string `json:"ItemType"`
		Name             string `json:"Name"`
		Account          struct {
			Title string `json:"title"`
		} `json:"Account"`
		Metadata struct {
			RatingKey   string `json:"ratingKey"`
			Title       string `json:"title"`
			SeriesTitle string `json:"grandparentTitle"`
			Season      int    `json:"parentIndex"`
			Episode     int    `json:"index"`
			Type        string `json:"type"`
			// A number in current Plex versions; kept raw so a string also parses.
			LibrarySectionID jsontext.Value `json:"librarySectionID"`
		} `json:"Metadata"`
		User struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
		Item struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
			Type string `json:"Type"`
		} `json:"Item"`
	}
	if err := json.Unmarshal(jsonPayload, &event); err != nil {
		return result
	}
	eventName := strings.ToLower(firstWebhookValue(event.Event, event.EmbyEvent, event.NotificationType))
	result.request.eventName = eventName
	result.request.fallbackReason = "non_playback_event"
	itemType := strings.ToLower(firstWebhookValue(event.Metadata.Type, event.ItemType, event.Item.Type))
	libraryID := strings.Trim(string(event.Metadata.LibrarySectionID), `"`)
	if libraryID == "null" {
		libraryID = ""
	}
	for _, prefix := range ignoredEventPrefixes {
		if strings.HasPrefix(eventName, prefix) {
			result.ignored = true
			return result
		}
	}
	switch eventName {
	case "media.rate", "admin.database.backup", "admin.database.corrupted", "device.new", "playbackreport", "authenticationfailure", "authenticationsuccess", "sessionstart", "sessionend",
		// Emby: ratings and favorites are not playback state.
		"item.rate", "item.markfavorite", "item.markunfavorite",
		// Jellyfin webhook plugin: server, plugin and user administration.
		"pendingrestart", "taskcompleted", "subtitledownloadfailure", "generic",
		"plugininstallationcancelled", "plugininstallationfailed", "plugininstalled", "plugininstalling", "pluginuninstalled", "pluginupdated",
		"usercreated", "userdeleted", "userlockedout", "userpasswordchanged", "userupdated":
		result.ignored = true
		return result
	case "media.play", "media.resume", "media.progress", "playbackstart", "playbackstarted", "playback.started", "playbackprogress", "playback.progress",
		// Emby
		"playback.start", "playback.unpause":
		result.progress = true
	case "media.pause", "media.stop", "media.scrobble", "media.unscrobble", "playbackstop", "playbackstopped", "playback.stopped", "playbackpause", "playback.paused", "markplayed", "markunplayed",
		// Emby
		"playback.pause", "playback.stop", "item.markplayed", "item.markunplayed":
	case "userdatasaved", "userdatachanged", "userdata.changed":
		reason := strings.ToLower(event.SaveReason)
		result.progress = reason == "playbackprogress" || reason == "playbackstart"
	case "library.new", "library.on.deck", "library.deleted", "itemadded", "itemdeleted":
		// Media was added or removed. No playback changed, but the inventory did.
		switch itemType {
		case "", "movie", "episode", "show", "series", "season":
		default:
			result.ignored = true
			return result
		}
		result.deferred = true
		result.request.fallbackReason = "library_event"
		if libraryID != "" {
			// Lets the caller drop events for libraries that are not synchronized.
			result.account = &syncdomain.PlaybackRefreshHint{ConnectionID: connectionID, LibraryRemoteID: libraryID}
		}
		return result
	default:
		// An unknown event may concern playback, so it is not dropped.
		result.deferred = true
		return result
	}
	if itemType != "" && itemType != "movie" && itemType != "episode" {
		result.ignored = true
		return result
	}
	hint := syncdomain.PlaybackRefreshHint{
		ConnectionID: connectionID, AccountRemoteID: firstWebhookValue(event.UserID, event.User.ID),
		AccountName:     firstWebhookValue(event.Account.Title, event.NotificationUser, event.Username, event.User.Name),
		RemoteItemID:    firstWebhookValue(event.Metadata.RatingKey, event.ItemID, event.Item.ID),
		LibraryRemoteID: libraryID,
	}
	result.account = &hint
	result.request.fallbackReason = "incomplete_hint"
	if hint.RemoteItemID != "" && (hint.AccountRemoteID != "" || hint.AccountName != "") {
		result.request.hints = []syncdomain.PlaybackRefreshHint{hint}
		title := firstWebhookValue(event.Metadata.Title, event.Item.Name, event.Name)
		if event.Metadata.SeriesTitle != "" {
			title = fmt.Sprintf("%s S%02dE%02d - %s", event.Metadata.SeriesTitle, event.Metadata.Season, event.Metadata.Episode, title)
		}
		if title != "" {
			result.request.itemTitles = map[syncdomain.PlaybackRefreshHint]string{hint: title}
		}
		result.request.fallbackReason = ""
	}
	return result
}

func firstWebhookValue(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func mergeRequests(pending *reconcileRequest, incoming reconcileRequest) {
	pending.events += incoming.events
	if pending.itemTitles == nil {
		pending.itemTitles = make(map[syncdomain.PlaybackRefreshHint]string)
	}
	for hint, title := range incoming.itemTitles {
		pending.itemTitles[hint] = title
	}
	if pending.connectionID != incoming.connectionID {
		pending.connectionID = "multiple"
	}
	if pending.eventName != incoming.eventName {
		pending.eventName = "multiple"
	}
	if len(pending.hints) == 0 || len(incoming.hints) == 0 {
		pending.hints = nil
		if pending.trigger == TriggerPoll && incoming.trigger != TriggerPoll && len(incoming.hints) == 0 {
			pending.trigger = incoming.trigger
		}
		if pending.fallbackReason == "" {
			pending.fallbackReason = incoming.fallbackReason
		}
		return
	}
	for _, hint := range incoming.hints {
		if !slices.Contains(pending.hints, hint) {
			pending.hints = append(pending.hints, hint)
		}
	}
}

// progressDelay combines about two arrivals, with a bounded wait for a quiet stream.
func progressDelay(batch *progressBatch) time.Duration {
	if batch.request.events < 2 {
		return time.Minute
	}
	cadence := batch.last.Sub(batch.first) / time.Duration(batch.request.events-1)
	return min(2*time.Minute, max(30*time.Second, 2*cadence))
}

func (service *Service) queueWebhook(event webhookEvent) {
	if service.runtimeContext().Err() != nil {
		return
	}
	request := event.request
	if event.deferred {
		service.queueDeferred(request)
		return
	}
	if len(request.hints) != 1 {
		service.trigger(request)
		return
	}
	if event.progress && service.options.ProgressInterval < 0 {
		// Playback is still running. The pause, stop or finish event that
		// follows carries the position that matters.
		return
	}
	key := request.hints[0]
	now := service.now()
	service.progressMu.Lock()
	if service.progress == nil {
		service.progress = make(map[syncdomain.PlaybackRefreshHint]*progressBatch)
	}
	batch := service.progress[key]
	if !event.progress {
		if batch != nil {
			batch.timer.Stop()
			request.events += batch.request.events
			if request.itemTitles[key] == "" && batch.request.itemTitles[key] != "" {
				request.itemTitles = map[syncdomain.PlaybackRefreshHint]string{key: batch.request.itemTitles[key]}
			}
			delete(service.progress, key)
		}
		service.progressMu.Unlock()
		service.trigger(request)
		return
	}
	if batch == nil {
		batch = &progressBatch{request: request, first: now, last: now}
		service.progress[key] = batch
		delay := time.Minute
		if service.options.ProgressInterval > 0 {
			delay = service.options.ProgressInterval
		}
		batch.timer = time.AfterFunc(delay, func() { service.flushProgress(key, batch) })
	} else {
		mergeRequests(&batch.request, request)
		batch.last = now
		// A fixed interval keeps its deadline; the adaptive default follows the cadence.
		if service.options.ProgressInterval == 0 {
			deadline := batch.first.Add(progressDelay(batch))
			batch.timer.Reset(max(0, deadline.Sub(now)))
		}
	}
	service.progressMu.Unlock()
}

// queueDeferred collects events that need a full reconciliation into one run
// after the stream of events has been quiet for a moment.
func (service *Service) queueDeferred(request reconcileRequest) {
	now := service.now()
	service.deferredMu.Lock()
	defer service.deferredMu.Unlock()
	if service.deferred == nil {
		batch := &deferredBatch{request: request, first: now}
		batch.timer = time.AfterFunc(service.deferredQuiet, func() { service.flushDeferred(batch) })
		service.deferred = batch
		return
	}
	batch := service.deferred
	mergeRequests(&batch.request, request)
	remaining := batch.first.Add(service.deferredMaximum).Sub(now)
	batch.timer.Reset(max(0, min(service.deferredQuiet, remaining)))
}

func (service *Service) flushDeferred(batch *deferredBatch) {
	service.deferredMu.Lock()
	if service.deferred != batch {
		service.deferredMu.Unlock()
		return
	}
	service.deferred = nil
	request := batch.request
	elapsed := service.now().Sub(batch.first)
	service.deferredMu.Unlock()
	if service.runtimeContext().Err() != nil {
		return
	}
	service.logger.Info().Str("event", request.eventName).Int("webhook_events", request.events).
		Int64("batch_window_ms", elapsed.Milliseconds()).Str("reason", request.fallbackReason).
		Msg("library webhooks batched")
	service.trigger(request)
}

func (service *Service) flushProgress(key syncdomain.PlaybackRefreshHint, batch *progressBatch) {
	service.progressMu.Lock()
	if service.progress[key] != batch {
		service.progressMu.Unlock()
		return
	}
	delete(service.progress, key)
	request := batch.request
	elapsed := service.now().Sub(batch.first)
	var interval time.Duration
	if request.events > 1 {
		interval = batch.last.Sub(batch.first) / time.Duration(request.events-1)
	}
	service.progressMu.Unlock()
	if service.runtimeContext().Err() != nil {
		return
	}
	service.logger.Info().Str("connection_id", key.ConnectionID).Str("event", request.eventName).
		Int("webhook_events", request.events).Int64("batch_window_ms", elapsed.Milliseconds()).
		Int64("arrival_interval_ms", interval.Milliseconds()).Msg("progress webhooks batched")
	service.trigger(request)
}

func (service *Service) cancelProgress() {
	service.progressMu.Lock()
	for _, batch := range service.progress {
		batch.timer.Stop()
	}
	clear(service.progress)
	service.progressMu.Unlock()
	service.deferredMu.Lock()
	if service.deferred != nil {
		service.deferred.timer.Stop()
		service.deferred = nil
	}
	service.deferredMu.Unlock()
}
