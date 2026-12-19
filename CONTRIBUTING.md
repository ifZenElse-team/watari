# Contributing

## Building and testing

```sh
go build ./cmd/watari
go test -race -count=3 ./...        # unit tests; no VPN network needed
go generate ./...                   # CRD and chart templates from api/v1alpha1, the Grafana dashboard from internal/dashboard (tests compare them)
hack/chart-test.sh                  # helm lint, helm template (golden), kubeconform, rejected values, package
hack/third-party-licenses.sh        # THIRD_PARTY_LICENSES/ from the build modules
hack/e2e-k3d.sh                     # end-to-end run on a clean k3d cluster (docs/operator.md)
```

Image: `docker build -f deploy/Dockerfile .`. The agent for VPN servers lives
in `bannin/` (same module): `go build ./bannin/cmd/bannin`; its own notes are in
`bannin/CONTRIBUTING.md`.

## Rules

- Human-readable texts in new code go through `internal/i18n` (key + named
  parameters), never as literals; `reason` in status and events is a
  CamelCase code. See "Messages and translations" below.
- The `/status` contract of the controller and the instances: fields are
  only added.
- The API type is changed in `api/v1alpha1`, followed by `go generate ./...`.
- Metrics follow the stability promise of `docs/operator.md` ("Metrics"):
  names, types, units and labels are only added to; no label for a client,
  a destination or a connection. The dashboard is changed in
  `internal/dashboard` (then `go generate ./internal/dashboard`), never in
  the JSON; its test fails on a query that names an unregistered metric,
  and the alerts in `charts/watari/templates/prometheusrule.yaml` are
  checked the same way.
- No names, addresses or secrets of specific installations in code, tests or
  documentation: addresses from RFC 5737 / RFC 3849, names under
  `example.com`.
- Commit messages say what and why; every behaviour change comes with tests.
- Tests do not depend on how fast the machine is (CI runners are slow, and
  `-race` slows them further): no sleep followed by an assertion that
  something has happened, no narrow real-time windows. Use an injected
  clock or `testing/synctest`, explicit synchronisation, or wait for the
  condition itself with `internal/testwait` (a generous deadline, scaled by
  `WATARI_TEST_TIMEOUT_SCALE`). Timeouts that a test does not exercise are
  generous; a test of a timeout sets its own.

## Messages and translations

The project speaks English (the default) and Russian; see
[docs/operator.md](docs/operator.md#languages) for how the language is
chosen.

- Comments, identifiers, test names and test messages are in English.
  Cyrillic is allowed only in `internal/i18n/messages_*_ru.go`, in `*.ru.*`
  files (`README.ru.md`, `docs/*.ru.md`, `examples/*.ru.yaml`, testdata
  `*.ru.json`).
- A human-readable text is a key and named parameters:
  `i18n.M("rollout.waiting_promotion", "version", v)`; an error for people:
  `i18n.Errorf(key, kv…)` / `i18n.Wrap(err, key, kv…)`. Render it where the
  audience is known: `msg.In(lang)`, `i18n.Text(lang, err)`. Do not build
  human text with `fmt.Sprintf`. Parameters may themselves be messages,
  errors, durations (`i18n.Age`, `i18n.Compact`, `i18n.HM`), numbers
  (`i18n.Number`) or lists (`i18n.List`); they are rendered in the same
  language.
- Catalogs are split by area: `internal/i18n/messages_<area>_en.go` and
  `internal/i18n/messages_<area>_ru.go`, each registering a map in `init()`.
  Keys are dotted and lowercase and start with the area prefix. Add every
  new key to **both** files with the same `{parameter}` names. Templates use
  `{name}`; plural word forms are `{n:instance|instances}` in English and
  three forms (one|few|many) in Russian.
- Keys must be **string literals** at the call site (a test reads them from
  the source). A key that really has to be built at run time needs a
  `// i18n:dynamic` comment on or above the call and every possible key
  listed in `// i18n:keys a.b a.c`. Web UI templates use `{{t "ui.key" …}}`,
  scripts `t("ui.js.key", …)`.
- Logs (`log/slog`): `msg` is a stable English string written in code, not a
  catalog key, with details in fields; never translated. Prometheus HELP
  texts are English.
- Machine values are never translated: verdicts, issue `kind` codes,
  `blocked_by`, states, phases, Kubernetes condition and event reasons, JSON
  field names, metric names and labels, config keys, flag names.
- A text that one process emits and another relays (instance `/status` →
  controller, leader `/v1/replica` → follower) also carries `X_code` and
  `X_params` (`i18n.Encode` / `i18n.EncodeErr`); the reader rebuilds it with
  `i18n.Decode` / `i18n.DecodeErr` in its own language.
- Use the words from [docs/glossary.md](docs/glossary.md) in both languages.

The tests enforce this:

```sh
go test -run 'TestCatalogComplete|TestKeysUsed|TestNoCyrillicOutsideCatalog' ./internal/i18n
```

`TestCatalogComplete` — every key in every language, no empty translations,
the same parameters; `TestKeysUsed` — keys used in code exist, there are no
unused keys, keys are literals or declared; `TestNoCyrillicOutsideCatalog` —
no Cyrillic outside the Russian catalog and `*.ru.*` files (`I18N_SCOPE=dir1,dir2`
limits it to some directories).

To translate a text: add the key to `messages_<area>_en.go` and
`messages_<area>_ru.go`, replace the literal with `i18n.M(...)` (or
`i18n.Errorf` / `i18n.Wrap`), render it at the boundary, run the tests
above. When the documentation changes, update both the English file and its
`*.ru.md` counterpart.

## Releasing

Every release, a release candidate included, has its own section in
[CHANGELOG.md](CHANGELOG.md), and the release is made with it:

1. A pull request adds its entries under `## Unreleased` (the first
   section, kept even when empty), grouped under `### Security`,
   `### Changed` (what needs attention on upgrade; the reader sees it
   first), `### Added`, `### Removed`, `### Deprecated`, `### Fixed`.
2. A release pull request renames `## Unreleased` to
   `## vX.Y.Z-rc.N — YYYY-MM-DD` (or `## vX.Y.Z — YYYY-MM-DD`) and adds a new
   empty `## Unreleased` above it.
3. After it is merged, the tag `vX.Y.Z[-rc.N]` is put on the merge commit.
4. For the final release `vX.Y.Z` the release pull request also merges the
   sections of its release candidates (`vX.Y.Z-rc.1` …) into the one section
   `## vX.Y.Z — YYYY-MM-DD`: the consolidated notes of that release against
   the previous final one. Entries that a later candidate replaced or undid
   are dropped there; the rc sections are removed.

The release workflow (`.github/workflows/release.yml`) publishes that
section as the notes of the GitHub Release, followed by the install and
verification commands. A tag whose commit has no section of its name with
entries fails in the first job, before anything is built or published:
delete the tag, add the section in a pull request, tag the merge commit.
CI checks the shape of the file on every pull request:

```sh
.github/scripts/changelog-check.sh            # Unreleased first; headings well-formed and unique
.github/scripts/changelog-section.sh v1.8.0   # the notes a tag would get
```

A tag on a commit that is not on `main` fails in the same first job.

A published version is never replaced. The first job also fails when the
GitHub Release, the image tag `vX.Y.Z[-rc.N]` or the chart version already
exists, unless the image and the chart were pushed by an earlier attempt of
the same workflow run. So when a run fails after it has pushed something,
re-run it from the Actions page ("Re-run failed jobs"): what it already
pushed is signed and released as it is, nothing is built and pushed again.
Deleting the tag and pushing it again starts a new run, which fails on what
the old one published: release the next `-rc.N` (or patch version) instead.

The release assets are the `watari` and `bannin` binaries (linux/amd64,
linux/arm64), `bannin.service`, both example configs, `install.sh`, the CRD
(`egresses.yaml`), the chart archive, `THIRD_PARTY_LICENSES.tar.gz` (the
licenses of the third-party modules in the binaries and `LICENSE`),
`SHA256SUMS` and its signature `SHA256SUMS.sigstore.json`: 13 files.

The agent's own `bannin/CHANGELOG.md` is not used by the release workflow.

## License

watari is licensed under the MIT License (see [LICENSE](LICENSE)). By
submitting a contribution you agree that it is licensed under the same
terms.
