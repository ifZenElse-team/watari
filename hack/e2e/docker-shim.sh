#!/bin/sh
# docker-shim.sh: "docker" for a bannin agent running INSIDE the AmneziaWG
# container (end-to-end run hack/e2e-k3d.sh): the agent calls
# `docker exec [-i] <container> <command...>` and `docker inspect`; here that
# simply runs the command in this same container.
case "$1" in
  inspect) echo true ;;
  ps) echo e2e-awg ;;
  exec)
    shift
    [ "$1" = "-i" ] && shift
    shift # container name
    exec "$@" ;;
  *) echo "docker-shim: $*: not supported" >&2; exit 125 ;;
esac
