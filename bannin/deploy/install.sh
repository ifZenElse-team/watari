#!/bin/sh
# install.sh — install or upgrade the bannin agent on a VPN server (run as root).
#
#   install.sh -v 1.2.3 [-u URL_TEMPLATE] [-t TOKEN_FILE] [-H HEADER] [-d DIR] [-n]
#
#   -v  version without "v" (required)
#   -u  download URL template; {version} (without "v") and {file} are
#       substituted, e.g. (a mirror of the releases)
#         https://gitlab.example.com/api/v4/projects/group%2Fwatari/packages/generic/bannin/{version}/{file}
#       default: $BANNIN_URL, then DEFAULT_URL below (the project releases:
#         https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file})
#   -t  file with a token for a private download source (sent only with -t)
#   -H  header name for the token: Authorization (default; sent as
#       "Authorization: Bearer <token>") or any other name, sent as
#       "<name>: <token>" (e.g. DEPLOY-TOKEN or PRIVATE-TOKEN for GitLab)
#   -d  take the files from a local directory instead of downloading:
#       bannin-linux-<arch>, bannin.service, config.example.yaml,
#       config.example.ru.yaml, SHA256SUMS
#   -n  do not run `bannin check` before restarting the service
#
# Idempotent: running the same version again changes nothing and does not
# restart the service. Verifies the SHA256 of every file against SHA256SUMS.
# Does nothing with Amnezia or Docker; never creates or overwrites
# /etc/bannin/config.yaml. Creates /etc/bannin/clients.d (the files of
# `bannin client add`) on a new installation and on an upgrade alike; an
# existing config is read as before, with or without an include line.
#
# Known limitation: SHA256SUMS comes from the same source as the files, so it
# protects against corrupted downloads, not against a compromised source. See
# verify_signature below and SECURITY.md.
set -eu

# Where releases are downloaded from by default (the only place to change);
# -u and BANNIN_URL override it, -d takes the files from a directory.
DEFAULT_URL="https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file}"

VERSION=""
URL_TEMPLATE="${BANNIN_URL:-$DEFAULT_URL}"
TOKEN_FILE=""
TOKEN_HEADER="Authorization"
SRC_DIR=""
CHECK=1

while getopts "v:u:t:H:d:n" opt; do
  case "$opt" in
    v) VERSION="$OPTARG" ;;
    u) URL_TEMPLATE="$OPTARG" ;;
    t) TOKEN_FILE="$OPTARG" ;;
    H) TOKEN_HEADER="$OPTARG" ;;
    d) SRC_DIR="$OPTARG" ;;
    n) CHECK=0 ;;
    *) sed -n '2,28p' "$0"; exit 2 ;;
  esac
done

die() { echo "install.sh: $*" >&2; exit 1; }

# verify_signature DIR — reserved for verifying a release signature over
# SHA256SUMS (e.g. minisign, cosign or GPG) once releases are signed. Until
# then it does nothing; see SECURITY.md.
verify_signature() {
  :
}

[ "$(id -u)" = 0 ] || die "must be run as root"
echo "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || die "-v: a version like 1.2.3"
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
else
  [ -n "$URL_TEMPLATE" ] || die "no download source: pass -u URL_TEMPLATE (or set BANNIN_URL), or -d DIR"
  case "$URL_TEMPLATE" in *"{file}"*) ;; *) die "-u: the template must contain {file}" ;; esac
  case "$URL_TEMPLATE" in https://*) ;; *) die "-u: only https:// URLs" ;; esac
  command -v curl >/dev/null || die "curl is required (or -d DIR)"
  HDR=""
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
    url="$(printf '%s' "$URL_TEMPLATE" | sed -e "s|{version}|$VERSION|g" -e "s|{file}|$f|g")"
    if [ -n "$HDR" ]; then
      curl --fail --silent --show-error --location --proto '=https' --tlsv1.2 \
        --header "@$HDR" --output "$TMP/$f" "$url" || die "failed to download $f of version $VERSION"
    else
      curl --fail --silent --show-error --location --proto '=https' --tlsv1.2 \
        --output "$TMP/$f" "$url" || die "failed to download $f of version $VERSION"
    fi
  done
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
echo "$GOT" | grep -q "^bannin v$VERSION " || die "the binary reports another version: $GOT"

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

# An installation under the agent's previous name (peers): its config, keys and
# state move to the new places. The old service is stopped first (two agents
# must not work with one server), its files stay where they were — for a
# rollback: systemctl disable --now bannin && systemctl enable --now peers.
MIGRATED=0
if [ ! -f /etc/bannin/config.yaml ] && [ -f /etc/peers/config.yaml ]; then
  echo "found an installation under the previous name (peers): moving its config, keys and state"
  systemctl stop peers 2>/dev/null || true
  cp -a /etc/peers/. /etc/bannin/
  chown -R root:bannin /etc/bannin
  sed -i -e 's|/etc/peers|/etc/bannin|g' -e 's|/var/lib/peers|/var/lib/bannin|g' /etc/bannin/config.yaml
  if [ -d /var/lib/peers ]; then
    cp -a /var/lib/peers/. /var/lib/bannin/
    chown -R bannin:bannin /var/lib/bannin
  fi
  MIGRATED=1
fi
# back_to_peers: the new agent did not pass its check — the old one works again.
back_to_peers() {
  [ "$MIGRATED" = 1 ] || return 0
  rm -f /etc/bannin/config.yaml
  systemctl start peers 2>/dev/null && echo "the previous service (peers) is running again; /etc/bannin/config.yaml removed, fix the cause and run the installer again"
}

CHANGED=0
if ! cmp -s "$TMP/$BIN" /usr/local/bin/bannin 2>/dev/null; then
  install -o root -g root -m 0755 "$TMP/$BIN" /usr/local/bin/bannin.new
  mv -f /usr/local/bin/bannin.new /usr/local/bin/bannin
  CHANGED=1
  echo "installed /usr/local/bin/bannin ($GOT)"
fi
if ! cmp -s "$TMP/bannin.service" /etc/systemd/system/bannin.service 2>/dev/null; then
  install -o root -g root -m 0644 "$TMP/bannin.service" /etc/systemd/system/bannin.service
  systemctl daemon-reload
  CHANGED=1
  echo "installed /etc/systemd/system/bannin.service"
fi

if [ ! -f /etc/bannin/config.yaml ]; then
  cat <<EOF
No config yet: the service is not started.
  1. cp /etc/bannin/config.example.yaml /etc/bannin/config.yaml and fill it in (README, "Quick start");
     keep read_only: true for the first run (Russian comments: config.example.ru.yaml);
     more clusters later: bannin client add (one file per cluster in /etc/bannin/clients.d);
  2. create the keys (bannin keygen) or put certificates into /etc/bannin/tls (root:bannin, 0640);
  3. runuser -u bannin -- bannin check -config /etc/bannin/config.yaml
  4. systemctl enable --now bannin
EOF
  exit 0
fi

# A config from before clients.d keeps working as it is; `bannin client add`
# needs one more line in it and says so itself. The config is never edited here.
if ! grep -Eq '^include:' /etc/bannin/config.yaml; then
  echo "note: /etc/bannin/config.yaml has no include line; to register clusters with 'bannin client add', add:"
  echo "  include: [clients.d/*.yaml]"
fi

if [ "$CHECK" = 1 ]; then
  runuser -u bannin -- /usr/local/bin/bannin check -config /etc/bannin/config.yaml || { back_to_peers; die "bannin check failed — the service was not restarted (-n to skip)"; }
fi

systemctl enable bannin >/dev/null 2>&1
if [ "$CHANGED" = 1 ] || ! systemctl is-active --quiet bannin; then
  systemctl restart bannin || { back_to_peers; die "bannin did not start"; }
  echo "service bannin restarted"
else
  echo "no changes: version $VERSION is already installed and running"
fi
if [ "$MIGRATED" = 1 ]; then
  systemctl disable peers >/dev/null 2>&1 || true
  echo "moved from peers: the old service is stopped and disabled; its files are kept for a rollback"
  echo "  (/etc/peers, /var/lib/peers, /usr/local/bin/peers, /etc/systemd/system/peers.service, user peers) —"
  echo "  remove them once the new agent has worked for a while"
fi
