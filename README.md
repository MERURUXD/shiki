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

Stop the server before restoring a snapshot into its data directory.

```sh
shiki restore -data ./data ./server-backup.zip
```

Shiki validates the archive before replacing the directory and moves any previous data directory next to it with a `.before-restore-` suffix. A running server and a restore cannot hold the same data directory at once.

## Verify a checkout

```sh
go vet ./...
go test ./...
(cd sdk && go vet ./... && go test ./...)
```

Plugin integration tests use the installed Go toolchain to build fixture modules for WASI. The server module's `go.mod` declares the required toolchain version.

`go test ./...` also fails when `THIRD_PARTY_LICENSES.txt` no longer matches the dependencies; regenerate it with `go run ./internal/tools/licenses`.

## License

Shiki is licensed under the [Apache License 2.0](LICENSE). Release archives include [NOTICE](NOTICE) and [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt), the licenses of the code compiled into the binaries.
