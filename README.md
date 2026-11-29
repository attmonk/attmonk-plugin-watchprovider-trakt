# Trakt watch provider for Silo

Connect each Silo profile to its Trakt account. This ATTMonk fork maintains the
[archived Silo plugin](https://github.com/Silo-Server/silo-plugin-watchprovider-trakt)
under the stable ID `silo.attmonk.trakt`; upstream's retired ID is refused by Silo.
Builds use SDK v0.37.0. Core sync needs host SDK v0.21+; custom lists need v0.36+.

## Setup and disconnect

1. Create an [API app](https://trakt.tv/oauth/applications/new) with redirect URI
   `urn:ietf:wg:oauth:2.0:oob` (required by Trakt but unused by device sign-in).
2. Install the plugin and set its **Client ID** and **Client secret**. All profiles
   use this app; requests are refused until it is configured.
3. Each profile connects from watch-provider settings and approves its own code
   at trakt.tv/activate.

Disconnecting removes the Silo connection but keeps imported history and lists.
Revoke access separately in
[Trakt authorized applications](https://trakt.tv/oauth/authorized_applications).
Migrating from Silo's removed integration requires entering the app credentials
and connecting each profile again. Existing imported history remains; the first
full sync does not duplicate a watch already recorded by Silo.

## Supported sync

- Import watched movies/episodes, play counts, watch times and resume progress.
- Import favorites, watchlist, ratings and dropped shows as complete snapshots;
  export additions/removals, ratings and completed plays.
- Dropping a show hides it from Up Next/progress/calendar without deleting history.
  Trakt omits app-created drops from its drop list, so an omission does not undo
  a drop Silo sent. Watching a dropped show can undrop it on Trakt.
- Marking a title unwatched removes all its Trakt plays. Ratings use 1–10.
- Send live start/pause events. Terminal events use pause; only Silo's completion
  flag creates history, regardless of progress percentage.

Before exporting a play, the adapter reads remote history and matches media and
occurrence minute. Retries keep the original time and serialize mutations per
connection. Completed stops remove only a matching resume entry. Trakt has no
durable idempotency key: read lag, independent writers and separate plugin
processes can still race.

Full paginated lists are checked for changes during traversal. Multi-page reads
need two matching passes; unstable reads retry up to three times, then stop.
Failures never replace a list with a partial or empty successful snapshot.
Reads are paced below 500 per five minutes and writes at one per second.
`Retry-After` waits up to ten seconds retry in place; longer or unstated waits
pause that connection's sync (five minutes when unspecified).

## Personal lists

Discover owned and liked lists, including private lists, or enter a personal-list
URL. Discovery uses stable numeric URLs; owner-scoped reads use the connection's
credentials. Readable `/users/{owner}/lists/{list}` URLs also work. Imports keep
provider rank and count usable movies/shows across pages; zero limit is unlimited.

Continuation tokens are bound to the connection, URL and limit, survive process
restarts, and expire after 15 minutes. Credential rotation or list changes start
a fresh read. Missing/private access reports a permission error. Converted
personal lists are dynamic; standalone smart-list URLs are unsupported.

## Development and verification

Read [CONTRIBUTING.md](CONTRIBUTING.md) for ownership and change requirements.

```sh
GOWORK=off go test -race ./...
GOWORK=off go vet ./...
make build-all
go run . manifest
```

Local API fixtures cover private-list access, pagination, credential errors,
repeated terminal events at 0%/100%, and committed writes with failed responses.
Real Trakt repeated-pause and zero/high-progress behavior still needs a dedicated
test account; fixture results do not establish live API behavior.

A `feat`/`fix` push to `main` releases through the `attmonk-ci` GitHub App and
updates the catalog. See ATTMonk catalog's `RELEASING.md`. License: AGPL-3.0-only.
