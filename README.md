# Shiki

Shiki is a Go manga library server with source plugins, a shared download queue, per-user reading progress and Mihon-compatible backup import and export. It can run as a standalone server or be embedded in a Go application.

## Run the server

```sh
go run ./cmd/shiki -listen 127.0.0.1:4580 -data ./data
```

First-run setup reads the token written to `data/setup-token`. The HTTP API is under `/api/v1` and `/api/v1/info` reports the running version and setup status. The [API types](api/api.go) document batch limits and request and response fields. The [Go client](client/client.go) exposes the API, and the [plugin SDK](sdk/sdk.go) is a separate Go module.

GitHub Actions tests both Go modules on Linux and Windows. Runs for `v*` tags produce versioned server artifacts after checking the binary's `/api/v1/info` response.

## Plugin repositories

A plugin repository is a directory of static files that `shiki-repo build` writes: a signed `index.json`, the plugin modules and `repo.pub`, the public key. An administrator adds it with the URL of `index.json`. Shiki pins the repository's key, verifies every later index against it, and never replaces it on its own. Each index also carries a signed `sequence`, the time `shiki-repo build` issued it: once a repository has served one, Shiki refuses an index with a lower sequence or none, so an older index, though validly signed, cannot be served again to bring back plugin versions the repository has replaced. Trusting a new key for the repository starts its sequence afresh from the index signed with that key, so an index that a leaked old key signed with a high sequence does not lock out the publisher.

- With only the URL (API level 10), Shiki takes the key from `repo.pub` in the same directory. Every request and redirect of this step must be HTTPS. This trusts whoever serves the files at that moment.
- With `publicKey` given, Shiki uses that key and ignores `repo.pub`. Obtain it from the publisher through another channel to rule out a tampered server.

If a repository starts signing with another key, refreshing, installing and updating fail with `key_changed` and both fingerprints, and the pinned key stays. An administrator who has confirmed the change with the publisher accepts it with `PUT /api/v1/repos/{id}/key`. A fingerprint is `SHA256:` followed by the unpadded base64 SHA-256 of the 32-byte key, as `shiki-repo build` prints it.

## Back up and restore

Use a Mihon `.tachibk` backup to transfer a user's library, reading progress and compatible history. Imports merge with the account's data: where both have a value, such as a manga's tags or NSFW mark, the account's own stays unless the import asks to prefer the backup (`prefer=backup`, API level 28). Use a Shiki server snapshot to recover the database and installed plugins. Downloads and the image cache start empty after a restore.

A `.tachibk` backup omits manga whose source has no Mihon id. API level 3 adds `GET /api/v1/backup/export/preview`, which reports the skipped count and some of their titles before exporting; that preview is advisory, and the export's `X-Shiki-Skipped` header counts what the file actually left out. For full server recovery, use a Shiki snapshot instead.

If `downloads` in the data directory is a volume of its own, Shiki may start before it is mounted. When none of the downloaded files are there, Shiki keeps their records, touches no files and starts no downloads, and `GET /api/v1/downloader` reports `filesMissing`. Mount the volume and restart Shiki or resume downloads. If the files really are gone, an administrator confirms it with `POST /api/v1/downloads/forget-missing` and body `{}`. Shiki keeps a small `.shiki-downloads` file in the directory to recognize it.

Stop the server before restoring a snapshot into its data directory.

```sh
shiki restore -data ./data ./server-backup.zip
```

Shiki validates the archive before replacing the directory and moves any previous data directory next to it with a `.before-restore-` suffix. A running server and a restore cannot hold the same data directory at once.

## Sync an embedded library

A Go host running with `Embedded: true` can call `PreviewSyncYomi(ctx)` locally, then
`SyncYomi(ctx, config, progress)`. The host stores the API key securely and decides
when to run. On `ErrSyncYomiConsent`, show the destination and ask permission
before retrying with `Confirm: true`. Cancel the context to stop. Use HTTPS except
on loopback. Shiki requires SyncYomi v2 with known-fields support, tested with
[1.9.1](https://github.com/SyncYomi/SyncYomi/releases/tag/v1.9.1).

The selected server receives source IDs, manga and chapter metadata including
URLs, favorites, categories, chapter bookmarks, zero-based pages, read flags and
history. It can change these records locally. Images, downloads, credentials for
sources, preferences, trackers and Shiki-specific records stay local. Only use a
trusted server. Changing the server or key requires fresh consent to merge the
current library. Restoring a Shiki snapshot starts a new device.

Matching uses the Mihon source ID and stored manga and chapter URLs. For example,
Zaimanhua (plugin 1.3.1, source 524579092615598717) uses keys like `42` and
`42/73`. A missing export ID skips the manga. Different Android extensions can
use incompatible keys or add pages. Ambiguous category orders or aliases can
prevent a merge. A manga removal retains local chapter data unless the server
also deletes those records. A retry after an interrupted upload requests a full
exchange. Sync does not replace backups.

Android handoff still needs device testing. TachiyomiSY 1.13.2 uses the legacy
v1 endpoint, so a successful desktop exchange does not establish v2 compatibility
with that build. Shiki has no v1 fallback.

## Verify a checkout

```sh
go run ./internal/tools/check
```

It runs what CI runs for the server module and the `sdk` module: `gofmt`, `go vet` (for `sdk` also on the `wasip1` target) and the tests. Pass `-race` after concurrency changes; the race detector needs cgo and a C compiler.

The tests also hold repository rules: committed migrations are pinned by hash in `internal/store/testdata/migrations.sum` and never edited, every table is `STRICT` and keeps shared catalog data apart from per-user data, files are replaced atomically, and `cmd/shiki`, `api`, `client` and `sdk` keep to their allowed imports.

Plugin integration tests use the installed Go toolchain to build fixture modules for WASI. The server module's `go.mod` declares the required toolchain version.

`go test ./...` also fails when `THIRD_PARTY_LICENSES.txt` no longer matches the dependencies; regenerate it with `go run ./internal/tools/licenses`.

## License

Shiki is licensed under the [Apache License 2.0](LICENSE). Release archives include [NOTICE](NOTICE) and [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt), the licenses of the code compiled into the binaries.
