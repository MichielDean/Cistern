#!/usr/bin/env bash
# webdiag-soak-summary.sh — compute the 48h+ soak verdict for droplet ci-a2k8t.
# Runs after test/web-diag-load.sh completes its ≥48h window against the
# production cistern-web dashboard (:5737). Applies the report §6 decision rule:
# slope > 0.5 MiB/h → leak-signal (investigate internal/cistern migration-parse
# churn); otherwise no-fix with the completed window as the basis.
# Durable copies: keep this file committed (test/) and a fallback at
# /var/tmp/webdiag-soak-summary.sh — the scheduled verdict job runs either.
set -uo pipefail
csv=/var/tmp/webdiag-2d.csv
summary=/var/tmp/webdiag-2d-summary.txt
verdict=/var/tmp/webdiag-verdict

{
  echo "# web-diag 48h+ soak summary — generated $(date -u +%FT%TZ)"
  echo "harness: test/web-diag-load.sh -u http://127.0.0.1:5737 -d 180000 -c 4 -i 300 -s $csv"
  echo "samples: $(grep -c rss_bytes "$csv" 2>/dev/null || echo 0)"
  if [ -s "$csv" ]; then
    # steady-state slope over rss_bytes (MiB), one sample per line
    grep -o '"rss_bytes":[0-9]*' "$csv" | cut -d: -f2 | \
      awk '{printf "%d\n", $1/1048576}' > /var/tmp/webdiag-rss.points
    n=$(wc -l < /var/tmp/webdiag-rss.points)
    if [ "$n" -gt 10 ]; then
      slope=$(awk -v n="$n" '{sx+=NR-1; sy+=$1; sxx+=(NR-1)^2; sxy+=(NR-1)*$1}
        END {d=n*sxx-sx*sx; if (d>0) print (n*sxy-sx*sy)/d; else print 0}' \
        /var/tmp/webdiag-rss.points)
      mn=$(sort -n /var/tmp/webdiag-rss.points | head -1)
      mx=$(sort -n /var/tmp/webdiag-rss.points | tail -1)
      # samples every 300s → 12 samples/h → MiB/h = slope * 12
      mbph=$(awk -v s="$slope" 'BEGIN{print s*12}')
      echo "rss slope: $slope MiB/sample; per-hour: $mbph MiB/h"
      echo "rss min/max: $mn / $mx MiB"
      { awk -v m="$mbph" 'BEGIN{if (m > 0.5) print "LEAK-SIGNAL: slope > 0.5 MiB/h — investigate migration-parse churn seam (internal/cistern, report §4)"; else print "NO-LEAK: flat within noise budget (<0.5 MiB/h) — document completed window as basis for no-fix"}'; } \
        | tee "$verdict"
      echo "verdict: $(cat "$verdict")"
    fi
  fi
  echo "journal oom/killed hits (last 3d): $(journalctl --user -u cistern-web.service --since '-3d' 2>/dev/null | grep -c -i 'oom\|killed')"
  echo "service restarts: $(systemctl --user show cistern-web.service -p NRestarts --value 2>/dev/null)"
  echo "service active since: $(systemctl --user show cistern-web.service -p ActiveEnterTimestamp --value 2>/dev/null)"
} > "$summary" 2>&1

ct droplet note ci-a2k8t "48h+ web-diag soak window complete; summary: $(tr '\n' ';' < "$summary")" || true
cp "$summary" "$(dirname "$(readlink -f "$0")")/../docs/web-diag-soak-48h-summary-ci-a2k8t.txt" || true
cp "$summary" /tmp/opencode/webdiag-soak-summary-48h.txt || true
echo "summary written: $summary"
