# Contributing to bannin

Thank you for your interest. `bannin` runs as a privileged-adjacent service on
VPN servers that also carry other people's connections, so correctness and
safety come first. Please read the [README](README.md) (model, threat model)
before changing behaviour.

## Building and testing

Requirements: Go (the version in `go.mod`), Docker for the optional
integration test.

```sh
go build ./...
go test -race ./...                     # unit tests, fake Amnezia container
go test -fuzz FuzzParseConf ./internal/amnezia/   # fuzzing (run for a while)
golangci-lint run ./...                 # config: .golangci.yml in the repository root
govulncheck ./...
```

Integration test against a real `awg` (needs `/dev/net/tun` and `NET_ADMIN`):

```sh
scripts/it-container.sh
BANNIN_IT_CONTAINER=bannin-awg-it go test -race -run Integration -v ./internal/agent/
scripts/it-container.sh rm
```

Everything the agent does to the server goes through `internal/host.Executor`;
the fake container `internal/host/fake` rejects unknown commands. A change that
adds a new command to the server must extend the fake deliberately and keep
the "foreign entries unchanged" checks in tests.

## Code style

- Comments, identifiers, test names and test messages are in English.
- **Human-facing text goes only through the i18n catalog**
  (`internal/i18n`). Build a message with a key and named parameters:
  `i18n.M("agent.slot_limit", "max", n)`, or a localizable error with
  `i18n.Errorf(...)` / `i18n.Wrap(err, ...)`; render it where the audience is
  known (CLI language, API `Accept-Language`). Do not build human text with
  `fmt.Sprintf` in code.
- Keys must be **string literals** at the call site (a test reads them from
  the source). Add every new key to **both** `messages_en.go` and
  `messages_ru.go` with the same `{parameter}` names.
- **Logs** (`log/slog`, JSON) use stable English `msg` strings plus
  structured fields; they are never translated. Never log keys, PSKs or other
  secrets — tests check this.
- Low-level error causes (OS, Docker, parsing) are plain English Go errors
  (lower case, no trailing period).
- The tests enforce this: `TestCatalogComplete` (every key in every language,
  same parameters), `TestKeysUsed` (keys used in code exist, no dead keys,
  literal keys), `TestNoCyrillicOutsideCatalog` (no Cyrillic outside the
  Russian catalog and `*.ru.*` files).

## Compatibility rules

- The protocol (`api/openapi.yaml`) and the Go package `client` change **only
  backward-compatibly**: add optional fields and new functions; do not rename,
  remove or change the meaning of existing fields, paths, functions or
  signatures. Older controllers must keep working with a newer agent
  (`internal/compat/testdata/clientv010` and `clientv020` are frozen copies of released
  clients used in tests (under `testdata`, so they are built only by the tests
  that import them) — do not "update" them; add a new copy for a new
  release that clients depend on).
- Machine values are stable English identifiers: error `code`s, `result`
  values, drift codes, metric names and labels. Human-readable texts may
  change.
- A config file accepted by a released version must be accepted by the next
  one with the same meaning. New keys need safe defaults.
- Update `api/openapi.yaml`, both READMEs and `CHANGELOG.md` together with
  behaviour changes.

## Adding a language

1. Add the `Lang` constant and the catalog to `internal/i18n/i18n.go`
   (`Supported` and `catalogs`).
2. Add `internal/i18n/messages_xx.go` with every key of `messages_en.go`,
   keeping the `{parameter}` names.
3. Allow the value in the config `language` validation and update the docs.
4. If files in that language are added outside the catalog, extend the
   allow-list in `TestNoCyrillicOutsideCatalog` accordingly (for
   non-Cyrillic scripts no change is needed).

## Commits and merge requests

- Keep changes focused; one logical change per commit with a clear message.
- Include tests for new behaviour and for every fixed bug.
- `go test -race ./...`, `golangci-lint run` and `govulncheck ./...` must
  pass; the CI runs them.
- Describe in the merge/pull request what was verified and how (unit tests,
  integration test with a real `awg`, manual run), and what is assumed.
- Security issues: do not open a public issue — see [SECURITY.md](SECURITY.md).
