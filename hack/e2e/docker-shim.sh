#!/bin/sh
# docker-shim.sh: "docker" for a bannin agent running INSIDE the AmneziaWG
# container (end-to-end run hack/e2e-k3d.sh): the agent calls
# `docker exec [-i] <container> <command...>` and `docker inspect`; here that
# simply runs the command in this same container.
#
# A slow VPN server: while /etc/bannin/e2e-peer-delay holds a number of
# seconds, a peer added or updated with `awg set <if> peer <key> …` reaches
# the interface only that much later (the command answers at once, as the
# agent's call did; its own reconciliation repeats it meanwhile). A new
# slot's tunnel then needs a few seconds to come up, as on a real server
# (the upgrade step: a starting canary must not read as a broken instance).
# Removals are never delayed.
PEER_DELAY_FILE=${E2E_PEER_DELAY_FILE:-/etc/bannin/e2e-peer-delay}
case "$1" in
  inspect) echo true ;;
  ps) echo e2e-awg ;;
  exec)
    shift
    [ "$1" = "-i" ] && shift
    shift # container name
    delay=$(cat "$PEER_DELAY_FILE" 2>/dev/null || true)
    if [ -n "$delay" ] && [ "$delay" != 0 ] && [ "$1" = awg ] && [ "${2:-}" = set ] && [ "${4:-}" = peer ]; then
      case " $* " in
        *" remove "*) ;;
        *)
          tmp=$(mktemp)
          cmd=
          for a in "$@"; do
            # The preshared key comes on stdin: kept for the delayed call.
            if [ "$a" = /dev/stdin ]; then
              cat > "$tmp"
              a=$tmp
            fi
            cmd="$cmd '$a'" # keys, addresses and names: no quotes in them
          done
          nohup sh -c "sleep $delay; $cmd; rm -f '$tmp'" >/dev/null 2>&1 &
          exit 0 ;;
      esac
    fi
    exec "$@" ;;
  *) echo "docker-shim: $*: not supported" >&2; exit 125 ;;
esac
