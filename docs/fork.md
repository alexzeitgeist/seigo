# Changes in this fork

This fork extends [Seigo](https://github.com/nuxencs/seigo) for multi-user
environments running Plex, Jellyfin and Emby with shared media storage. It
improves support for managed Plex Home accounts, individual library permissions,
webhook-driven synchronization and low-resource operation.

The `downstream` branch contains these changes. The `main` branch tracks the
upstream project. The fork started at `a45fa39` and uses the same database
schema as that revision.

## Provider and synchronization fixes

| Change | Why |
| --- | --- |
| A Plex account only reads the libraries shared with it | Plex answers 403 for a library that is not shared with a Plex Home member or friend. Every scan and poll counted that as a failure, so seigo stayed "degraded" and retried a full scan every 30 minutes. |
| A Jellyfin or Emby user only takes part in the libraries its policy enables | With the administrator key Jellyfin lists a hidden library for any user but answers 404 when asked to save watch state there. One such item kept a run degraded, and an initial sync that contained one never completed. |
| Plex Home members are discovered once | plex.tv lists a member by UUID in the Home listing and by numeric ID in the share listing. Both became accounts: one that asked for a PIN and one with a token. Their equal names made every Plex webhook ambiguous. |
| Plex account names come from the server | Webhooks and sessions name the account as the server knows it, which can differ from the plex.tv display name. |
| A profile switch works without a PIN | Managed Plex Home users often have none. |
| Emby's native webhooks are understood | Emby sends `Event` (capital E) with names such as `playback.stop` and `item.markplayed`; none was recognized, so each event caused a full scan. |
| Emby receives the watched date as `yyyyMMddHHmmss` | Emby does not parse the ISO 8601 timestamp that Jellyfin accepts. |
| An echo of a watched item is recognized | Plex keeps the stop position on a finished item, the destination reads back without one, and the comparison of positions took the echo for a new action. |
| An empty library counts as scanned | It was scanned again in full by every poll. |
| A write only counts when the server holds it afterwards | A server can answer a write with success and not apply it. The write was recorded as done, and no later check sent it again. |
| A change that seigo has not seen is not overwritten | A write went to an item as it was when seigo last read it. If the person had changed it since, and no event or scan had shown that yet, the write replaced the newer action. |
| The first event for new media is carried on | A playback event for an item that was not in the inventory started a scan. The scan took the item's state for one that had always been there, so the action never reached the other servers. |
| Emby is asked for the play date in lists | Emby leaves the last play date out of a list unless it is asked for. An action that a scan found on Emby was dated by the scan and so looked newer than a later action on another server. |
| The next check shown is the scheduler's | It was computed as the start of the last run plus the interval, so every webhook run moved it. |

## Changes in behavior

| Change | Why |
| --- | --- |
| Every write is framed by two reads | Before a write, seigo reads the destination item: if it no longer holds the state seigo last saw, it is not written to, and the decision is made again with the new state in the same run. After the write, seigo reads it again and records the confirmed state. Only a confirmed write is done; any other is a failure and is repeated by the next run. See [Provider notes](providers.md#how-a-change-is-written). |
| A server that keeps ignoring changes is asked less often | A server may accept a change that it cannot take, such as a position below a resume threshold of its own. After the second change in a row that a server accepted without applying, the next attempts for that item wait 10 minutes, 1 hour, 6 hours and then a day. Each failed attempt makes its run degraded, and a degraded run is followed by a full check. |
| Polling can be turned off | Set the check interval to `0`. Webhooks and the scheduled full scan then do the work. |
| A quiet poll writes nothing | Each poll committed one scan timestamp per library. |
| Library events are collected | New media on three servers arrives as a stream of events; each one started a full scan. They now end in one scan after two quiet minutes. |
| Events for excluded libraries are ignored | When Plex names a library that is turned off, the event is dropped instead of ending in a full scan that cannot find the item. |
| Unknown items are scanned for once | A second event for an item or account that a full scan did not find is skipped for six hours. |
| Progress events can be thinned out or ignored | `SEIGO_PROGRESS_INTERVAL`. By default a playing item was synchronized to the other servers every 30 to 120 seconds. |
| A failed check retries less often | The wait grows to one hour, and only a full scan that succeeds ends the streak. Before, any successful webhook reset the wait to 30 seconds while a server was down. |
| The initial sync can merge | The upstream initial sync copies one account over the others, including "unwatched". A merge never removes progress. See [First setup](first-setup.md#6-preview-the-initial-sync). |
| The run history can expire | `SEIGO_RUN_RETENTION`. |
| The image build runs the tests | The Dockerfile has a test stage with a temporary PostgreSQL server. |

## Keeping up with upstream

```sh
git fetch upstream
git merge upstream/main         # or rebase, if no image in use was built from the commits a rebase replaces
docker build --target test .    # the household and fixture tests guard the changes above
```

The changes touch the provider adapters, the scan and poll loops, the webhook
parser and scheduler, and the propagation step. They add no migration, so a
database moves between this fork and upstream in both directions. When upstream
adds a migration, an upgrade is one-way: back up the database and the key
first, as [Upgrade and rollback](upgrade.md) describes.

After a rebase, conflicts are most likely in `internal/sync/steady.go`,
`internal/sync/propagation.go`, `internal/automation/service.go` and
`internal/providers/plex.go`, where this fork changes the most. The tests to
watch are the household tests in `internal/sync/` and
`TestRecordedWebhookShapesAreRouted`; [Development](development.md#checks-and-builds)
describes them.

## Known limitations

Both concern a playback event for media that seigo has not scanned yet
([Provider notes](providers.md#webhooks) describe how such an event is carried
on). They are accepted as they are.

**Remembered events do not survive a restart.** An event for media that is not
scanned yet is kept in memory until a scan has seen its title, for 24 hours at
most. If seigo restarts in between, the full check after the restart records
the title's state as a baseline, as it does for any media it sees for the
first time. The count of changes that a server did not apply is kept in memory
as well; a restart only means that such a change is sent again at once.

**An event can lose against a scan that is already running.** A scan and an
event are handled one after the other. If a scan reads a new title after the
person's action, and the event for that action arrives while this scan is
still running or a moment after it, the scan has already recorded the new
state as a baseline. The event then finds nothing changed. This takes an
action on media that was added minutes ago, falling into the few seconds of a
scan; the scan that follows new media by two minutes is the likely one.

In both cases the action stays where it was taken and is not carried to the
other servers. Nothing is overwritten or removed. The servers agree again as
soon as the same Person plays or marks that title on any of them, because
that is a change of a known item and is synchronized normally.
