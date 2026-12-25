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

## Changes in behavior

| Change | Why |
| --- | --- |
| Writes are read back | After a write, seigo reads the destination item and records the confirmed state. Without it, the stored state stayed stale until the next poll: a change on that account in the meantime, including a change back, could go unnoticed or was not written. |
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
git rebase upstream/main        # or merge
docker build --target test .    # the household and fixture tests guard the changes above
```

The changes touch the provider adapters, the scan and poll loops, the webhook
parser and scheduler, and the propagation step. They add no migration.
