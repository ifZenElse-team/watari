#!/usr/bin/env bash
# Benchmarks of a built service on this machine: time to ready, memory at
# rest and under load, 20 MB download speed, 200 requests 20 at a time.
#
#   go build -o /tmp/watari ./cmd/watari
#   scripts/bench.sh /tmp/watari /path/to/config.yaml
#
# The config needs listen.http and listen.admin on 127.0.0.1. Keys are only
# file paths; the script does not read them. Do not run it alongside another
# process using the same keys.
set -euo pipefail
export LC_ALL=C
bin=${1:?path to the binary}
cfg=${2:?path to the config}
http=$(awk '/^ *http:/{print $2; exit}' "$cfg" | tr -d '"')
admin=$(awk '/^ *admin:/{print $2; exit}' "$cfg" | tr -d '"')
socks=$(awk '/^ *socks5:/{print $2; exit}' "$cfg" | tr -d '"')
big=${BENCH_BIG_URL:-https://speed.cloudflare.com/__down?bytes=20000000}
small=${BENCH_SMALL_URL:-https://www.cloudflare.com/cdn-cgi/trace}
log=$(mktemp)

rss() { ps -o rss= -p "$1" | awk '{printf "%.1f", $1/1024}'; }

t0=$(perl -MTime::HiRes=time -e 'printf "%.3f", time')
"$bin" -config "$cfg" >"$log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null; wait $pid 2>/dev/null; rm -f "$log"' EXIT
until curl -sf "http://$admin/readyz" >/dev/null; do sleep 0.02; done
t1=$(perl -MTime::HiRes=time -e 'printf "%.3f", time')
echo "time to ready: $(echo "$t1 - $t0" | bc) s"
sleep 10
echo "memory at rest (RSS): $(rss $pid) MB"

for via in http socks; do
  if [ "$via" = http ]; then px=(-x "http://$http"); else [ -n "$socks" ] || continue; px=(--socks5-hostname "$socks"); fi
  curl -s -o /dev/null "${px[@]}" -w "20 MB download via $via: %{size_download} bytes in %{time_total} s = " "$big" | tee /dev/stderr >/dev/null
  curl -s -o /dev/null "${px[@]}" -w '%{speed_download}' "$big" | awk '{printf "%.0f Mbit/s (second run)\n", $1*8/1e6}'
done

( while kill -0 $pid 2>/dev/null; do ps -o rss= -p $pid; sleep 0.1; done ) >"$log.rss" &
sampler=$!
s=$(perl -MTime::HiRes=time -e 'printf "%.3f", time')
seq 200 | xargs -P 20 -I{} curl -s -o /dev/null -m 30 -x "http://$http" -w '%{http_code} %{time_total}\n' "$small" >"$log.req"
e=$(perl -MTime::HiRes=time -e 'printf "%.3f", time')
kill $sampler 2>/dev/null || true
wait $sampler 2>/dev/null || true
ok=$(awk '$1==200' "$log.req" | wc -l | tr -d ' ')
echo "200 requests, 20 at a time: $ok succeeded in $(echo "$e - $s" | bc) s"
awk '{print $2}' "$log.req" | sort -n | awk '{a[NR]=$1} END {printf "  request time: p50 %.2f s, p95 %.2f s, max %.2f s\n", a[int(NR*0.5)], a[int(NR*0.95)], a[NR]}'
peak=$(sort -n "$log.rss" | tail -1 | awk '{printf "%.1f", $1/1024}')
echo "memory under load: peak RSS $peak MB, after: $(rss $pid) MB"
rm -f "$log.rss" "$log.req"
