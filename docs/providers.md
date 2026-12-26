# Provider notes

## Plex

- Use a Plex token that can inspect the server, users, libraries, and active sessions.
- Each Plex Home member is discovered once. plex.tv lists a member in the Home listing and again, under another ID, among the users the server is shared with; `seigo` joins both entries.
- A member or friend whose share has a server access token is ready without a PIN. This covers managed Plex Home users.
- A Plex Home member without such a share needs one profile switch during setup. Enter the four-digit PIN in the server management dialog, or leave it empty for a profile without a PIN. `seigo` exchanges it for a server-specific token and does not store the PIN.
- An account only reads the libraries that are shared with it. `seigo` asks the server which libraries each account sees before every scan and poll, so a library that is not shared is skipped and is not reported as a failure. When a share is removed, the account's items in that library leave the inventory at the next scan.
- Watch, unwatch, and resume writes are supported.
- `last_played_at` is read from Plex but not written because the state endpoints do not accept that timestamp.
- Active sessions and webhooks identify an account by the name the server itself uses for it. `seigo` reads those names from the server, so a different display name on plex.tv does not matter. Keep mapped account names distinct.

## Jellyfin

- Use an administrator API key.
- Jellyfin 12 disables legacy authentication by default. `seigo` sends the key in the supported `Authorization` header. Keep the existing key when you upgrade.
- The connection credential reads and writes all discovered user states.
- A user only takes part in the libraries that the user's policy enables. The key can list any library for any user, but Jellyfin refuses to save watch state in a library the user cannot open.
- Watch, unwatch, resume, duration, last-played time, and active-session protection are supported.

## Emby

- Use an administrator API key.
- Emby uses the shared MediaBrowser protocol adapter and the same state contract as Jellyfin.
- Watch, unwatch, resume, duration, last-played time, and active-session protection are supported.
- The watched date is sent in Emby's own `yyyyMMddHHmmss` format; Jellyfin receives an ISO 8601 timestamp.
- Emby leaves the last play date out of an item list unless the list asks for it, so `seigo` asks (`Fields=UserDataLastPlayedDate`). Jellyfin always sends it.
- As with Jellyfin, a user only takes part in the libraries that the user's policy enables.

## Webhooks

Create a separate URL for every server in its server dialog. Treat the full URL as a secret.

Events are handled in one of four ways:

| Event | Handling |
| --- | --- |
| Playback paused, stopped or finished; item marked watched or unwatched | The named account's item is read from the server and synchronized right away. |
| Playback started, resumed or progressing | Collected per account and item, then handled like the row above. |
| Media added or removed, and events `seigo` does not know | Collected into one full scan after two quiet minutes, at most ten minutes after the first event. |
| Ratings, favorites, server administration, live TV, music and photos | Ignored. |

Playback events for a known account are ignored when that account is unlinked, its Person has fewer than two linked accounts, or initial sync is incomplete. Events for an item in an excluded library are ignored too, when the server names the library (Plex does). These events do not start checks or create activity. Plex identifies the account by its name on the server. Jellyfin and Emby provide the account ID.

A playback event for an account or item that `seigo` does not know starts a full scan, so new media is picked up. If the scan does not find it either, further events for the same account or item are skipped for six hours instead of scanning again each time. The scheduled full scan remains the recovery path.

An item that a scan sees for the first time normally only sets a baseline, because its state can be years old. An event changes that for the media it names: when the item, or the same Person's copy of it on another server, is first seen with progress, that progress is synchronized as the Person's action. This also holds when the copies on the other servers appear later. Three limits keep it safe:

- Only the Person whose account sent the event is affected.
- "Unwatched" on a first-seen item never removes progress elsewhere.
- A copy that the event did not name needs a play date of its own to compete. If two first-seen copies contradict each other within two minutes, `seigo` opens a conflict instead of choosing.

Such events are kept in memory for 24 hours, until their item has been observed. A restart forgets them, and an event that arrives while a scan is already reading the new title can come too late. Both cases are described under [Known limitations](fork.md#known-limitations).

By default the first progress event of an item waits up to one minute, and repeated arrivals adjust the window to twice their average interval, between 30 seconds and two minutes from the first event. Set `SEIGO_PROGRESS_INTERVAL` to collect progress events for a fixed time instead, such as `10m`, or to `off` to ignore them. Pause, stop, watched, and manual watch-state changes always process immediately and flush pending progress for that item. Each refresh reads the provider's current state, not an earlier webhook position.

### How a change is written

Every write to a destination item is framed by two reads of that item:

1. **Before.** If the item no longer holds the state that `seigo` last saw, a person has changed it and no event or scan has shown that yet. `seigo` does not write. It takes the new state into account and decides again in the same run: the latest action wins, and two contradicting actions within two minutes become a conflict. If the item already holds the state to be written, nothing is sent.
2. **After.** The item must hold the written state. Then the write is done, and the announcement that Jellyfin or Emby sends for it is recognized as its echo.

A write that the server refused, that could not be read back, or that the server accepted without applying is a failure. The run is degraded, the Activity entry names the state the server reports, and the next run repeats the write. If the server has applied it in the meantime, the next read finds that and nothing is sent again.

A server may not take a state as it was sent. It can make another one of it: a server with a "played" threshold can answer a position near the end of an item with "watched". `seigo` then treats what the server holds as its latest state, and the other servers follow it. If the server did that within two minutes of the action itself, the two states are a conflict like any other pair; it ends when the person plays on to the end, or with your decision. Or the server keeps its state unchanged however often it is asked. Then the attempts for that item are spread out: after the second change in a row that was not applied, the next ones wait 10 minutes, 1 hour, 6 hours and then a day. Until then the destination counts as deferred, like an item that is being played. A confirmed write ends the waiting.

### Plex

Add the URL under **Settings > Webhooks** of the server owner's account. Plex sends play, resume, pause, stop, watched, and new-media events in its standard multipart payload. It does not send periodic progress events.

### Jellyfin

Install the Webhook plugin and add a **Generic** destination with the URL. Enable **Playback Start**, **Playback Stop**, **User Data Saved** and **Item Added**, for the users that `seigo` maps. Either enable **Send All Properties** or use this template:

```json
{"NotificationType":"{{NotificationType}}","SaveReason":"{{SaveReason}}","UserId":"{{UserId}}","ItemId":"{{ItemId}}","ItemType":"{{ItemType}}"}
```

`SaveReason` lets `seigo` batch progress saves while it processes manual watch-state changes immediately.

### Emby

Add the URL as a **Webhooks** notification with the JSON content type. Enable the playback events (start, pause, unpause, stop), mark played, mark unplayed, and new media. `seigo` reads Emby's native payload (`playback.stop`, `item.markplayed`, `library.new` and so on); no template is needed.

Rotating a URL invalidates the previous URL immediately. Replace it in the provider before relying on the webhook.

## Library scope

Use the server management dialog to include or exclude supported libraries. Excluding a library removes its media from matching and sync. Run a scan after you include a library so `seigo` can discover its media again.
