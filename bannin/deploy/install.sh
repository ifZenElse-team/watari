#!/bin/sh
# install.sh — install or upgrade the bannin agent on a VPN server (run as root).
#
#   install.sh -v 1.2.3 [-p] [-u URL_TEMPLATE] [-t TOKEN_FILE] [-H HEADER]
#              [-d DIR] [-S] [-I IDENTITY] [-n]
#
#   -v  version without "v" (required); a release version X.Y.Z, or a
#       pre-release (1.2.3-rc.1) together with -p
#   -p  allow a pre-release version (also BANNIN_ALLOW_PRERELEASE=1): a
#       release candidate is downloaded and verified like a release
#   -u  download URL template; {version} (without "v") and {file} are
#       substituted, e.g. (a mirror of the releases)
#         https://gitlab.example.com/api/v4/projects/group%2Fwatari/packages/generic/bannin/{version}/{file}
#       default: $BANNIN_URL, then DEFAULT_URL below (the project releases:
#         https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file})
#   -t  file with a token for a private download source (sent only with -t,
#       and only to the host of the download URL: a redirect to another host
#       is followed without it)
#   -H  header name for the token: Authorization (default; sent as
#       "Authorization: Bearer <token>") or any other name, sent as
#       "<name>: <token>" (e.g. DEPLOY-TOKEN or PRIVATE-TOKEN for GitLab)
#   -d  take the files from a local directory instead of downloading:
#       bannin-linux-<arch>, bannin.service, config.example.yaml,
#       config.example.ru.yaml, SHA256SUMS and, to verify the signature,
#       SHA256SUMS.sigstore.json
#   -S  require a verified release signature (also BANNIN_REQUIRE_SIGNATURE=1):
#       fail when cosign is not installed or the signature cannot be checked
#   -I  expected signer identity for a source other than the project releases
#       (also BANNIN_SIGNER_IDENTITY; {version} is substituted); the issuer
#       is $BANNIN_SIGNER_ISSUER, default GitHub Actions
#   -n  do not run `bannin check` before restarting the service
#
# Idempotent: running the same version again changes nothing and does not
# restart the service. Verifies the SHA256 of every file against SHA256SUMS.
# Does nothing with Amnezia or Docker; never creates or overwrites
# /etc/bannin/config.yaml. Creates /etc/bannin/clients.d (the files of
# `bannin client add`) on a new installation and on an upgrade alike; an
# existing config is used as it is (the include line is optional).
#
# Release signature: SHA256SUMS of a project release is signed with cosign
# (keyless) by the release workflow; the bundle is SHA256SUMS.sigstore.json.
# When cosign is installed the signature is verified and a mismatch stops
# the installation. Without cosign the script prints a warning with the
# command to verify by hand and goes on (SHA256SUMS alone, coming from the
# same source as the files, protects only against corrupted downloads); -S
# makes the signature mandatory. See verify_signature below and SECURITY.md.
set -eu

# Where releases are downloaded from by default (the only place to change);
# -u and BANNIN_URL override it, -d takes the files from a directory.
DEFAULT_URL="https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file}"
# Who signs SHA256SUMS of the project releases: the release workflow at the
# tag of the version (a certificate issued to it by the GitHub Actions OIDC
# issuer).
DEFAULT_IDENTITY="https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v{version}"
DEFAULT_ISSUER="https://token.actions.githubusercontent.com"
SIG_BUNDLE="SHA256SUMS.sigstore.json"

VERSION=""
URL_TEMPLATE="${BANNIN_URL:-$DEFAULT_URL}"
TOKEN_FILE=""
TOKEN_HEADER="Authorization"
SRC_DIR=""
CHECK=1
REQUIRE_SIG="${BANNIN_REQUIRE_SIGNATURE:-0}"
ALLOW_PRERELEASE="${BANNIN_ALLOW_PRERELEASE:-0}"
SIGNER_IDENTITY="${BANNIN_SIGNER_IDENTITY:-}"
SIGNER_ISSUER="${BANNIN_SIGNER_ISSUER:-$DEFAULT_ISSUER}"
HDR=""

die() { echo "install.sh: $*" >&2; exit 1; }

# url_authority URL — the host[:port] part of an https URL, lower case.
url_authority() {
  printf '%s' "$1" | sed -e 's|^[A-Za-z][A-Za-z0-9+.-]*://||' -e 's|[/?#].*$||' -e 's|^.*@||' | tr 'A-Z' 'a-z'
}

# fetch URL OUT — download over HTTPS, following redirects.
#
# Without a token curl follows the redirects itself. With a token (-t) they
# are followed here, one request at a time, and the token header is sent
# only while the URL is on the host of the original URL: curl itself drops
# only "Authorization" on a redirect to another host (and only since 7.58) —
# a header with another name (PRIVATE-TOKEN, DEPLOY-TOKEN) would travel with
# the redirect to whatever host the source points at.
fetch() {
  fetch_url="$1"
  fetch_out="$2"
  if [ -z "$HDR" ]; then
    curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --tlsv1.2 \
      --output "$fetch_out" "$fetch_url"
    return
  fi
  fetch_home="$(url_authority "$fetch_url")"
  fetch_hops=0
  while :; do
    case "$fetch_url" in https://*) ;; *) echo "install.sh: refusing a redirect to a non-https URL" >&2; return 1 ;; esac
    if [ "$(url_authority "$fetch_url")" = "$fetch_home" ]; then
      fetch_res="$(curl --fail --silent --show-error --proto '=https' --tlsv1.2 --header "@$HDR" \
        --output "$fetch_out" --write-out '%{http_code} %{redirect_url}' "$fetch_url")" || return 1
    else
      fetch_res="$(curl --fail --silent --show-error --proto '=https' --tlsv1.2 \
        --output "$fetch_out" --write-out '%{http_code} %{redirect_url}' "$fetch_url")" || return 1
    fi
    fetch_code="${fetch_res%% *}"
    fetch_next="${fetch_res#* }"
    case "$fetch_code" in
      2??) return 0 ;;
      3??)
        [ -n "$fetch_next" ] && [ "$fetch_next" != "$fetch_res" ] || { echo "install.sh: HTTP $fetch_code without a redirect target" >&2; return 1; }
        fetch_hops=$((fetch_hops + 1))
        [ "$fetch_hops" -le 10 ] || { echo "install.sh: too many redirects" >&2; return 1; }
        fetch_url="$fetch_next"
        ;;
      *) echo "install.sh: unexpected HTTP status $fetch_code" >&2; return 1 ;;
    esac
  done
}

# signer_identity — the certificate identity SHA256SUMS must be signed by:
# -I / BANNIN_SIGNER_IDENTITY when given; the release workflow of the project
# when the files come from the project releases (the default URL) or from a
# directory; nothing for another download source (a mirror may re-sign or
# not sign at all — its identity cannot be guessed).
signer_identity() {
  if [ -n "$SIGNER_IDENTITY" ]; then
    printf '%s' "$SIGNER_IDENTITY" | sed -e "s|{version}|$VERSION|g"
  elif [ -n "$SRC_DIR" ] || [ "$URL_TEMPLATE" = "$DEFAULT_URL" ]; then
    printf '%s' "$DEFAULT_IDENTITY" | sed -e "s|{version}|$VERSION|g"
  fi
}

# unverified REASON — the signature is not checked: fatal with -S, a loud
# warning otherwise.
unverified() {
  if [ "$REQUIRE_SIG" = 1 ]; then
    die "the release signature is required (-S) but was not verified: $1"
  fi
  cat >&2 <<EOF
install.sh: ======================================================================
install.sh: WARNING: THE RELEASE SIGNATURE WAS NOT VERIFIED: $1
install.sh: The checksums below only show that the download is not corrupted;
install.sh: they come from the same place as the files. To verify a project
install.sh: release, install cosign (https://docs.sigstore.dev) and run again,
install.sh: or check by hand, next to SHA256SUMS and $SIG_BUNDLE:
install.sh:   cosign verify-blob --bundle $SIG_BUNDLE \\
install.sh:     --certificate-identity $(printf '%s' "$DEFAULT_IDENTITY" | sed -e "s|{version}|$VERSION|g") \\
install.sh:     --certificate-oidc-issuer $DEFAULT_ISSUER SHA256SUMS
install.sh: Pass -S to refuse to install without a verified signature.
install.sh: ======================================================================
EOF
}

# verify_signature DIR — verify the cosign (keyless) signature over
# DIR/SHA256SUMS with the bundle DIR/SHA256SUMS.sigstore.json: it must come
# from signer_identity, with a certificate of SIGNER_ISSUER. A signature
# that does not verify stops the installation; so does a release without a
# bundle when it was downloaded and cosign is here to check it (removing the
# bundle must not be a way around the check).
verify_signature() {
  sig_dir="$1"
  sig_id="$(signer_identity)"
  if [ -z "$sig_id" ]; then
    unverified "the download source is not the project releases and no signer identity was given (-I)"
    return 0
  fi
  if ! command -v cosign >/dev/null 2>&1; then
    unverified "cosign is not installed"
    return 0
  fi
  if [ ! -s "$sig_dir/$SIG_BUNDLE" ]; then
    if [ -z "$SRC_DIR" ]; then
      die "no $SIG_BUNDLE at the download source: the release is not signed or the bundle was removed (a release from before signing: download its files, check them and use -d DIR)"
    fi
    unverified "no $SIG_BUNDLE in $SRC_DIR"
    return 0
  fi
  # cosign 2.4–2.x reads this bundle format only with the flag; 3.x has it on.
  sig_flag=""
  if cosign verify-blob --help 2>&1 | grep -q -e '--new-bundle-format'; then
    sig_flag="--new-bundle-format"
  fi
  # shellcheck disable=SC2086 # sig_flag is one optional word
  if ! cosign verify-blob $sig_flag --bundle "$sig_dir/$SIG_BUNDLE" \
      --certificate-identity "$sig_id" --certificate-oidc-issuer "$SIGNER_ISSUER" \
      "$sig_dir/SHA256SUMS" >"$sig_dir/.cosign.log" 2>&1; then
    sed -e 's/^/install.sh: cosign: /' "$sig_dir/.cosign.log" >&2
    die "the signature of SHA256SUMS does not verify (expected signer $sig_id): nothing was installed"
  fi
  echo "signature verified: SHA256SUMS is signed by $sig_id"
}

# parse_args ARGS — the options of the command line.
parse_args() {
  while getopts "v:pu:t:H:d:SI:n" opt; do
    case "$opt" in
      v) VERSION="$OPTARG" ;;
      p) ALLOW_PRERELEASE=1 ;;
      u) URL_TEMPLATE="$OPTARG" ;;
      t) TOKEN_FILE="$OPTARG" ;;
      H) TOKEN_HEADER="$OPTARG" ;;
      d) SRC_DIR="$OPTARG" ;;
      S) REQUIRE_SIG=1 ;;
      I) SIGNER_IDENTITY="$OPTARG" ;;
      n) CHECK=0 ;;
      *) sed -n '2,46p' "$0"; exit 2 ;;
    esac
  done
}

# check_version — VERSION is a release version X.Y.Z, or a semver
# pre-release X.Y.Z-<pre-release> (1.2.3-rc.1) when allowed by -p.
check_version() {
  case "$ALLOW_PRERELEASE" in 0|1) ;; *) die "BANNIN_ALLOW_PRERELEASE: 0 or 1" ;; esac
  if echo "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*$'; then
    [ "$ALLOW_PRERELEASE" = 1 ] || die "-v $VERSION: a pre-release version is installed only with -p (or BANNIN_ALLOW_PRERELEASE=1); a release version is like 1.2.3"
    return 0
  fi
  echo "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || die "-v: a release version like 1.2.3 (or a pre-release like 1.2.3-rc.1 with -p), without \"v\""
}

# release_url FILE — the download URL of FILE of VERSION.
release_url() {
  printf '%s' "$URL_TEMPLATE" | sed -e "s|{version}|$VERSION|g" -e "s|{file}|$1|g"
}

# check_binary_version LINE — the output of `bannin version` names exactly
# VERSION: "bannin v<version> (<go>, <os>/<arch>)".
check_binary_version() {
  case "$1" in
    "bannin v$VERSION "*) ;;
    *) die "the binary reports another version: $1" ;;
  esac
}

# binary_version FILE — the version an installed binary reports ("v1.8.0");
# empty when there is none or it does not run.
binary_version() {
  [ -x "$1" ] || return 0
  "$1" version 2>/dev/null | awk 'NR == 1 && $1 == "bannin" { print $2 }' || true
}

# say_binary PREV — what replacing /usr/local/bin/bannin did; PREV is the
# version of the binary that was there ("" — none: a first installation).
say_binary() {
  if [ -z "$1" ]; then
    echo "installed /usr/local/bin/bannin ($GOT)"
  elif [ "$1" = "v$VERSION" ]; then
    echo "reinstalled bannin v$VERSION: /usr/local/bin/bannin differed from the release binary"
  else
    echo "updated bannin $1 → v$VERSION (/usr/local/bin/bannin)"
  fi
}

# say_untouched — after an update: what an update never changes.
say_untouched() {
  echo "not touched: the configuration (/etc/bannin/config.yaml, clients.d/), the keys (/etc/bannin/tls/), the registered clients and the state (/var/lib/bannin/)"
}

# say_same — the version is installed already and the service runs.
say_same() {
  echo "already at bannin v$VERSION and running: nothing replaced, nothing restarted"
}

# install_unit SRC DEST — puts the systemd unit of this version in place.
# The same file: nothing is done and nothing said. No file: installed. A
# different file (the unit of another version, or edited by hand): the old
# one is kept as DEST.bak and replaced, and this is said plainly — own
# changes belong in a drop-in, which an update never touches. Sets
# UNIT_CHANGED=1 when the unit was written (then systemd is reloaded).
install_unit() {
  UNIT_CHANGED=0
  if cmp -s "$1" "$2" 2>/dev/null; then
    return 0
  fi
  if [ -f "$2" ]; then
    cp -p "$2" "$2.bak"
    install -o root -g root -m 0644 "$1" "$2"
    systemctl daemon-reload
    echo "replaced the systemd unit $2 with the one of this version (the previous one saved as $2.bak; put your own changes into a drop-in: systemctl edit bannin)"
  else
    install -o root -g root -m 0644 "$1" "$2"
    systemctl daemon-reload
    echo "installed $2"
  fi
  UNIT_CHANGED=1
}

# For the tests of the functions above: nothing below runs.
if [ "${BANNIN_INSTALL_FUNCTIONS_ONLY:-}" = 1 ]; then
  return 0 2>/dev/null || exit 0
fi

parse_args "$@"

[ "$(id -u)" = 0 ] || die "must be run as root"
check_version
case "$REQUIRE_SIG" in 0|1) ;; *) die "BANNIN_REQUIRE_SIGNATURE: 0 or 1" ;; esac
echo "$TOKEN_HEADER" | grep -Eq '^[A-Za-z0-9-]+$' || die "-H: a header name (letters, digits, dashes)"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "architecture $(uname -m) is not supported" ;;
esac
command -v systemctl >/dev/null || die "systemd is required"
command -v sha256sum >/dev/null || die "sha256sum is required"
getent group docker >/dev/null || die "no docker group — is Docker installed?"

BIN="bannin-linux-$ARCH"
FILES="$BIN bannin.service config.example.yaml config.example.ru.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT INT TERM

if [ -n "$SRC_DIR" ]; then
  for f in SHA256SUMS $FILES; do
    [ -f "$SRC_DIR/$f" ] || die "missing $SRC_DIR/$f"
    cp "$SRC_DIR/$f" "$TMP/$f"
  done
  if [ -f "$SRC_DIR/$SIG_BUNDLE" ]; then cp "$SRC_DIR/$SIG_BUNDLE" "$TMP/$SIG_BUNDLE"; fi
else
  [ -n "$URL_TEMPLATE" ] || die "no download source: pass -u URL_TEMPLATE (or set BANNIN_URL), or -d DIR"
  case "$URL_TEMPLATE" in *"{file}"*) ;; *) die "-u: the template must contain {file}" ;; esac
  case "$URL_TEMPLATE" in https://*) ;; *) die "-u: only https:// URLs" ;; esac
  command -v curl >/dev/null || die "curl is required (or -d DIR)"
  if [ -n "$TOKEN_FILE" ]; then
    [ -r "$TOKEN_FILE" ] || die "cannot read the token file $TOKEN_FILE (-t)"
    HDR="$TMP/.hdr"
    if [ "$TOKEN_HEADER" = "Authorization" ]; then
      ( umask 077; printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")" > "$HDR" )
    else
      ( umask 077; printf '%s: %s\n' "$TOKEN_HEADER" "$(cat "$TOKEN_FILE")" > "$HDR" )
    fi
  fi
  for f in SHA256SUMS $FILES; do
    fetch "$(release_url "$f")" "$TMP/$f" || die "failed to download $f of version $VERSION"
  done
  # The signature bundle, when there is an identity to check it against. Its
  # absence is judged by verify_signature.
  if [ -n "$(signer_identity)" ]; then
    fetch "$(release_url "$SIG_BUNDLE")" "$TMP/$SIG_BUNDLE" 2>/dev/null || rm -f "$TMP/$SIG_BUNDLE"
  fi
  [ -z "$HDR" ] || rm -f "$HDR"
fi

verify_signature "$TMP"

# Checksums: the line of every needed file must be in SHA256SUMS and match.
( cd "$TMP"
  for f in $FILES; do
    line="$(grep -E "^[0-9a-f]{64}  $f\$" SHA256SUMS)" || die "$f is not listed in SHA256SUMS"
    echo "$line" | sha256sum -c --quiet - || die "checksum mismatch for $f"
  done )
echo "checksums match"

chmod 0755 "$TMP/$BIN"
GOT="$("$TMP/$BIN" version)" || die "the binary does not run"
check_binary_version "$GOT"

# Service user: system account, no login, in the docker group (= root on the host — see README).
if ! getent passwd bannin >/dev/null; then
  useradd --system --home-dir /var/lib/bannin --no-create-home --shell /usr/sbin/nologin bannin
  echo "created user bannin"
fi
if ! id -nG bannin | tr ' ' '\n' | grep -qx docker; then
  usermod -aG docker bannin
  echo "added bannin to the docker group"
fi

install -d -o root -g bannin -m 0750 /etc/bannin /etc/bannin/tls /etc/bannin/clients.d
[ -d /var/lib/bannin ] || install -d -o bannin -g bannin -m 0700 /var/lib/bannin
install -o root -g bannin -m 0640 "$TMP/config.example.yaml" /etc/bannin/config.example.yaml
install -o root -g bannin -m 0640 "$TMP/config.example.ru.yaml" /etc/bannin/config.example.ru.yaml

PREV="$(binary_version /usr/local/bin/bannin)"
CHANGED=0
if ! cmp -s "$TMP/$BIN" /usr/local/bin/bannin 2>/dev/null; then
  install -o root -g root -m 0755 "$TMP/$BIN" /usr/local/bin/bannin.new
  mv -f /usr/local/bin/bannin.new /usr/local/bin/bannin
  CHANGED=1
  say_binary "$PREV"
fi
install_unit "$TMP/bannin.service" /etc/systemd/system/bannin.service
[ "$UNIT_CHANGED" = 0 ] || CHANGED=1
if [ "$CHANGED" = 1 ] && [ -n "$PREV" ] && [ -f /etc/bannin/config.yaml ]; then
  say_untouched
fi

if [ ! -f /etc/bannin/config.yaml ]; then
  cat <<EOF
No config yet: the service is not started. First choose how the agent verifies the cluster:
  - pinned (no CA): the controller key fingerprint — README, "Quick start (pinned keys, no CA)";
  - a client certificate from your CA (cert-manager, Vault; recommended when the cluster has one):
    README, "Quick start: client certificate from a CA" — the same steps, with -client-ca FILE
    in step 2 and tls.mode: ca in step 3.
Next (the README's step numbers; step 1, the installation, is done):
  2. the agent key (prints the agent fingerprint; the key becomes root:bannin 0640):
     bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key -name NAME -host HOST
     (client certificate from a CA: add -client-ca /path/to/client-ca.crt)
  3. the config, readable by the service (no clients needed yet; Russian comments: config.example.ru.yaml):
     install -o root -g bannin -m 0640 /etc/bannin/config.example.yaml /etc/bannin/config.yaml
     then set server.name and server.endpoint, and the mode: tls.mode stays pinned, or for a client
     certificate from a CA becomes ca with client_ca_file (the README gives the sed lines); it starts with read_only: true
  4. bannin egress     (the entry of this server for spec.servers of the Egress object)
  5. runuser -u bannin -- bannin check
     systemctl enable --now bannin
  6. go live: set read_only: false, then systemctl reload bannin
  7. register a cluster: bannin client add -name N -key sha256:... -cluster C -max-slots S -source CIDR (or bannin token create);
     client certificate from a CA: -uri URI-SAN instead of -key; bannin rejected shows the address the cluster connects from
EOF
  exit 0
fi

# A config without an include line works; `bannin client add` and join
# tokens need it, so say so. The config is never edited here.
if ! grep -Eq '^include:' /etc/bannin/config.yaml; then
  echo "note: /etc/bannin/config.yaml has no include line; to register clusters with 'bannin client add', add:"
  echo "  include: [clients.d/*.yaml]"
fi

if [ "$CHECK" = 1 ]; then
  runuser -u bannin -- /usr/local/bin/bannin check || die "bannin check failed — the service was not restarted (-n to skip)"
fi

systemctl enable bannin >/dev/null 2>&1
if [ "$CHANGED" = 1 ] || ! systemctl is-active --quiet bannin; then
  systemctl restart bannin || die "bannin did not start"
  echo "service bannin restarted"
else
  say_same
fi
