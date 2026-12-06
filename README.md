# Shiki

Shiki is a Go manga library server with source plugins, a shared download queue, per-user reading progress and Mihon-compatible backup import and export. It can run as a standalone server or be embedded in a Go application.

## Run the server

```sh
go run ./cmd/shiki -listen 127.0.0.1:4580 -data ./data
```

First-run setup reads the token written to `data/setup-token`. The HTTP API is under `/api/v1` and `/api/v1/info` reports the running version and setup status. The [API types](api/api.go) document batch limits and request and response fields. The [Go client](client/client.go) exposes the API, and the [plugin SDK](sdk/sdk.go) is a separate Go module.

GitHub Actions tests both Go modules on Linux and Windows. Runs for `v*` tags produce versioned server artifacts after checking the binary's `/api/v1/info` response.

## Back up and restore

Use a Mihon `.tachibk` backup to transfer a user's library, reading progress and compatible history. Imports merge with the account's data. Use a Shiki server snapshot to recover the database and installed plugins. Downloads and the image cache start empty after a restore.

A `.tachibk` backup omits manga whose source has no Mihon id. API level 3 adds `GET /api/v1/backup/export/preview`, which reports the skipped count and some of their titles before exporting; that preview is advisory, and the export's `X-Shiki-Skipped` header counts what the file actually left out. For full server recovery, use a Shiki snapshot instead.

Stop the server before restoring a snapshot into its data directory.

```sh
shiki restore -data ./data ./server-backup.zip
```

Shiki validates the archive before replacing the directory and moves any previous data directory next to it with a `.before-restore-` suffix. A running server and a restore cannot hold the same data directory at once.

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
