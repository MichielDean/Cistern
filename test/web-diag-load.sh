#!/usr/bin/env bash
# web-diag-load.sh — sustained-load soak harness for the cistern-web dashboard
# (droplet ci-a2k8t). Runs -c concurrent dashboard clients against the target
# for -d seconds: each client polls GET /api/dashboard and repeatedly opens
# short-lived GET /api/dashboard/events streams, while a sampler writes one
# /debug/memstats CSV row every -i seconds. Feed the CSV to
# test/webdiag-soak-summary.sh for the steady-state slope verdict.
#
# Usage:
#   test/web-diag-load.sh -u http://127.0.0.1:5737 -d 180000 -c 4 -i 300 \
#     -s /var/tmp/webdiag-2d.csv
set -euo pipefail

url=http://127.0.0.1:5737
dur=86400
conns=4
interval=300
out=
while getopts u:d:c:i:s: opt; do
  case $opt in
    u) url=$OPTARG ;;
    d) dur=$OPTARG ;;
    c) conns=$OPTARG ;;
    i) interval=$OPTARG ;;
    s) out=$OPTARG ;;
    *) echo "usage: $0 [-u url] [-d seconds] [-c conns] [-i seconds] [-s csv]" >&2; exit 2 ;;
  esac
done
[ -n "$out" ] || { echo "error: -s csv is required" >&2; exit 2; }

header='timestamp "rss_bytes" "heap_alloc_bytes" "heap_sys_bytes" "sys_bytes" "num_gc" "num_goroutine" "fetched_at" epoch'
[ -s "$out" ] || printf '%s\n' "$header" > "$out"

# One dashboard client: poll the JSON API, then open a bounded SSE frame
# slice from the events endpoint with a short client timeout, matching the
# per-session fetch-loop shape a real dashboard tab produces.
client() {
  local base=$1
  local deadline=$(( $(date +%s) + dur ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    curl -fsS --max-time 10 "$base/api/dashboard" >/dev/null 2>&1 || true
    curl -fsSN --max-time 20 "$base/api/dashboard/events" >/dev/null 2>&1 || true
    sleep 2
  done
}

for cid in $(seq 1 "$conns"); do
  client "$url" &
done
clients_pids=$(jobs -p)

# Sampler: one /debug/memstats row per interval until the window closes.
deadline=$(( $(date +%s) + dur ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  sleep "$interval"
  now=$(date -u +%FT%TZ)
  curl -fsS --max-time 15 "$url/debug/memstats" 2>/dev/null \
    | grep -o '"rss_bytes":[0-9]*\|"heap_alloc_bytes":[0-9]*\|"heap_sys_bytes":[0-9]*\|"sys_bytes":[0-9]*\|"num_gc":[0-9]*\|"num_goroutine":[0-9]*' \
    | awk -v ts="$now" -F: '
        /rss_bytes/ {r=$2} /heap_alloc_bytes/{ha=$2} /heap_sys_bytes/{hs=$2}
        /sys_bytes/ {sy=$2} /num_gc/ {g=$2} /num_goroutine/ {gr=$2}
        END {
          if (r != "") printf "%s %d %d %d %d %d %d %s %d\n", ts, r, ha, hs, sy, g, gr, ts, systime()
        }' >> "$out" || true
done

kill $clients_pids 2>/dev/null || true
wait 2>/dev/null || true
echo "soak window complete: $out"
