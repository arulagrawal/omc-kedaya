#!/usr/bin/env bash
# compare.sh <a|b> [since_ms]  — OMC recorded cost vs Kedaya billed cost per lane.
set -euo pipefail
S=$1; SINCE=${2:-$(cat /tmp/kd-e2e/t0)}
source /tmp/kd-e2e/omc.sh "$S" >/dev/null
omc_login >/dev/null
O POST /api/v1/usage/ingest/refresh -o /dev/null
sleep 4
OMC_URL=$OMC OMC_COOKIE_JAR=$JAR KEDAYA_KEY_FILE=/tmp/kedaya-key CPA_URL=$CPA CPA_MANAGEMENT_KEY=$CPA_MANAGEMENT_KEY \
  SINCE_MS=$SINCE FX=7.1 python3 "$HOME/repos/cpa-kedaya/scripts/compare.py" > "/tmp/kd-e2e/compare-$S-$SINCE.json"
python3 - "/tmp/kd-e2e/compare-$S-$SINCE.json" <<'EOF'
import json, sys
d = json.load(open(sys.argv[1]))
tot_o = tot_k = 0
print(f"{'lane':28} {'OMC req':>7} {'unpr':>4} {'OMC $':>11} {'KDY req':>7} {'KDY $':>11} {'OMC/KDY':>8}  tokens in/out/read/write OMC | KDY   groups")
for l in d["lanes"]:
    o, k = l["omc"], l["kedaya"]
    tot_o += o["cost_usd"]; tot_k += k["actual_usd"]
    r = l["omc_over_kedaya"]
    print(f"{l['lane'][:28]:28} {o['requests']:>7} {o['unpriced']:>4} {o['cost_usd']:>11.8f} {k['requests']:>7} {k['actual_usd']:>11.8f} {(r or 0):>8.5f}  "
          f"{o['input']-o['cache_read']-o['cache_creation']}/{o['output']}/{o['cache_read']}/{o['cache_creation']} | {k['input']}/{k['output']}/{k['cache_read']}/{k['cache_creation']}   {k['groups']} {o['models']}")
print(f"{'TOTAL':28} {'':>7} {'':>4} {tot_o:>11.8f} {'':>7} {tot_k:>11.8f} {tot_o/tot_k if tot_k else 0:>8.5f}")
EOF
