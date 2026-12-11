# Security policy

## Supported versions

Security fixes are made for the latest minor release. Please upgrade to the
latest release before reporting, if possible.

## Reporting a vulnerability

Please report vulnerabilities **privately**, not in public issues, through
GitHub private vulnerability reporting of the repository:

- <https://github.com/ifZenElse-team/watari/security/advisories/new>
  (the "Report a vulnerability" button on the repository's Security tab).

The report is visible only to you and the maintainers.

Include, as far as you can:

- the affected version (`bannin version`) and the `tls.mode` in use;
- a description of the issue and its impact;
- steps to reproduce or a proof of concept;
- any logs (please remove private keys, PSKs and other secrets);
- whether you would like to be credited.

We aim to acknowledge a report within a few working days, agree on a fix and
a disclosure date with you, and publish a fixed release together with an
advisory. Please give us reasonable time to fix the issue before public
disclosure.

## Deployment requirements (read before exposing the agent)

- **The agent is effectively root on the server.** The service user `bannin`
  is in the `docker` group, and access to the Docker socket is equivalent to
  root on the host. Treat the agent binary, its config and its keys
  accordingly.
- **Mutual TLS is mandatory and cannot be turned off.** Every client must
  present a certificate that is either issued by your CA (`tls.mode: ca`) or
  whose public key fingerprint is pinned in the config (`tls.mode: pinned`).
  Keep private keys (`*.key`) readable only by root and the service
  (`root:bannin 0640`) or by the controller.
- **Open the API port (7443/tcp by default) only to the controller's source
  addresses** — both in the firewall and in `allowed_sources`. Never use the
  example ranges from the documentation (`203.0.113.0/24` etc.) as is. The
  local port (`127.0.0.1:9201`, `/healthz` and `/metrics`) has no
  authentication and must stay on loopback (the config refuses anything
  else).

- **Several clusters on one server: give every client its own limits.** By
  default a client has no slot limit of its own, so one cluster can take
  every slot of `peers.max_slots`: set `clients[].max_slots`
  (`bannin client add -max-slots`, `bannin token create -max-slots`);
  `bannin check` and the service log warn while several clients share the
  server and some have none. Register clients with their source addresses
  (`bannin client add -source`, the `-source` of a join token): they become
  the client's own `allowed_sources`, and its key is then accepted only from
  there — not from the addresses of another cluster. A client written
  without them is accepted from the whole common `allowed_sources`.

- **Join tokens (`bannin token create`) open a narrow door on purpose.**
  While a token is active, connections from the token's source addresses are
  accepted even if they are not in `allowed_sources`, and a client with an
  unknown key may finish the TLS handshake from there — to call
  `POST /v1/join` and nothing else. Whoever holds an unused token and can
  connect from those addresses becomes the client the token describes (its
  clusters, its slot limit). Issue tokens with a short lifetime and exact
  sources, hand them over as secrets, revoke the unused ones
  (`bannin token list`, `bannin token revoke`). The agent keeps only a hash
  of a token and never logs the token. The service gets write access to
  `clients.d` only (not to the main config or the keys). Not available in
  `tls.mode: ca`.

## Release integrity

Every release file — the agent binaries, the systemd unit, the example
configs, `install.sh` — is listed with its SHA-256 in `SHA256SUMS`, and
`SHA256SUMS` is signed by the release workflow with cosign, keyless: the
signature is made with a short-lived certificate that Sigstore issues to the
workflow run and is recorded in the public transparency log; there is no
long-lived signing key to steal. The signature is the release file
`SHA256SUMS.sigstore.json`. A valid signature has

- certificate identity
  `https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v<version>`
- certificate issuer `https://token.actions.githubusercontent.com`

Verify by hand (cosign 2.4 or newer), next to the two files:

```sh
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v1.2.3 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
```

`install.sh` does this itself when `cosign` is installed on the server, and
a signature that does not verify — or a downloaded release whose signature
file is missing — stops the installation. What to know:

- **Without `cosign` the script only warns** (loudly, with the command
  above) and installs after the checksum check, which then protects against
  a corrupted download only, not against a compromised download source. Run
  it with `-S` (or `BANNIN_REQUIRE_SIGNATURE=1`) to refuse to install without
  a verified signature — recommended for unattended installs.
- **`install.sh` cannot vouch for itself.** Take it from the release and
  check it against the signed `SHA256SUMS` (the commands above) before
  running it as root.
- **A mirror or your own build** (`-u`, `BANNIN_URL`) is not verified unless
  you name its signer with `-I` (and `BANNIN_SIGNER_ISSUER`); the script says
  so. Files taken from a directory (`-d`) are verified against the project's
  identity when `SHA256SUMS.sigstore.json` is among them.
- **A download token never leaves the host it was given for.** With `-t`
  the script follows redirects itself and sends the token header only to the
  host and port of the download URL; a redirect elsewhere is fetched without
  it, and a redirect to a non-HTTPS address is refused.
- The signature proves that the files were built by the release workflow of
  this repository at that tag. It does not protect against a compromise of
  the repository or of the workflow itself.

## Known limitations

- **Pinned mode has no automatic revocation**: a stolen key works until its
  fingerprint is removed from every peer (see the README).

## Scope

In scope:

- the agent (`bannin`): the mTLS API, authentication and authorisation
  (`allowed_sources`, CA and pinned-key modes, per-client clusters), input
  validation, the commands it runs on the server, protection of foreign
  (not agent-owned) entries, handling of secrets in logs, responses and
  files;
- the Go package `client`;
- `install.sh` and the systemd unit shipped with releases.

Out of scope (documented design, see the threat model in the README):

- an attacker with root on the VPN server (they can change anything,
  including the agent state);
- the fact that the service user is in the `docker` group, which is
  effectively root on the host — the agent narrows what it does through Docker
  but cannot prevent a compromised `bannin` process from using the socket;
- consequences of a stolen controller key within that controller's clusters
  (creating, replacing or deleting its slots), and the absence of automatic
  revocation in pinned mode;
- the security of the VPN tunnel itself and of the AmneziaVPN app.
