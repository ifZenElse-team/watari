#!/bin/sh
# it-container.sh — a test AmneziaWG container for the integration test.
#   scripts/it-container.sh            start it (name bannin-awg-it)
#   scripts/it-container.sh rm         remove it
# Then: BANNIN_IT_CONTAINER=bannin-awg-it go test -run Integration -v ./internal/agent/
# The amneziavpn/amneziawg-go image (amneziawg-go + amneziawg-tools,
# alpine/busybox) is the base of Amnezia containers on servers. Requires
# /dev/net/tun and NET_ADMIN.
set -eu
NAME="${BANNIN_IT_NAME:-bannin-awg-it}"
IMAGE="${BANNIN_IT_IMAGE:-mirror.gcr.io/amneziavpn/amneziawg-go:latest}"
if [ "${1:-}" = rm ]; then docker rm -f "$NAME" >/dev/null; exit 0; fi
docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --name "$NAME" --platform linux/amd64 --cap-add NET_ADMIN --device /dev/net/tun \
  --entrypoint sh "$IMAGE" -c 'tail -f /dev/null' >/dev/null
docker exec "$NAME" awg --version
echo "BANNIN_IT_CONTAINER=$NAME"
