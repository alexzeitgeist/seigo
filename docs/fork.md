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

In a clone of this fork, add the upstream remote once with
`git remote add upstream https://github.com/nuxencs/seigo.git`. To integrate
upstream changes and run the test suite, use the following commands.

```sh
git switch downstream
git fetch upstream
git merge upstream/main
docker build --target test .
```

The changes touch the provider adapters, the scan and poll loops, the webhook
parser and scheduler, and the propagation step. Back up the database and key
together before upgrading. An upstream migration can make a database
incompatible with earlier builds. See [Upgrade and rollback](upgrade.md).

Merge conflicts are most likely in `internal/sync/steady.go`,
`internal/sync/propagation.go`, `internal/automation/service.go` and
`internal/providers/plex.go`, where this fork changes the most. The tests to
watch are the household tests in `internal/sync/` and
`TestRecordedWebhookShapesAreRouted`; [Development](development.md#checks-and-builds)
describes them.

## Known limitations

Both limitations affect playback events for newly added media. See
[Provider notes](providers.md#webhooks) for details on how events are handled.

**Remembered events do not survive a restart.** An event for media that is not
scanned yet is kept in memory until a scan has seen its title, for 24 hours at
most. If seigo restarts in between, the startup check can record the title's
state as a baseline. Restarting also resets the delay for retrying changes
that a server failed to apply.

**A scan can record a new title before its playback event is processed.**
If the first scan reads the title after someone changes its playback state,
it can record that change as the baseline. A webhook queued during the scan
or received just afterwards then finds no difference to sync.

In either case, the originating server keeps the change. Later scans can
continue to see the same baseline. A subsequent change to the playback state
of the known title can synchronize normally.
