#!/usr/bin/env python3
"""Compare what OMC recorded for Kedaya traffic with what Kedaya billed.

For each lane key: OMC's priced cost (USD) next to Kedaya's actual_cost
converted at the plugin's CNY/USD rate, plus token totals from both sides, so
a mismatch can be traced to price, multiplier or token counting.

Env: OMC_URL, OMC_COOKIE_JAR (a curl cookie jar holding an OMC session),
KEDAYA_KEY_FILE (file with the uak_ personal key), CPA_URL, CPA_MANAGEMENT_KEY,
SINCE_MS (only requests at or after this epoch-ms), FX (CNY per USD).
Prints JSON. Never prints a key.
"""
import http.cookiejar
import json
import os
import sys
import urllib.parse
import urllib.request
from collections import defaultdict
from datetime import datetime


def get(url, headers=None, opener=None):
    req = urllib.request.Request(url, headers=headers or {})
    with (opener or urllib.request.build_opener()).open(req, timeout=60) as resp:
        return json.load(resp)


def omc_events(base, jar_path, since_ms):
    jar = http.cookiejar.MozillaCookieJar()
    jar.load(jar_path, ignore_discard=True, ignore_expires=True)
    opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))
    out, cursor = [], None
    while True:
        q = {"limit": "200"}
        if cursor:
            q["cursor"] = cursor
        page = get(f"{base}/api/v1/usage/events?{urllib.parse.urlencode(q)}", opener=opener)
        items = page.get("items") or []
        out += [e for e in items if e.get("provider") == "kedaya" and e["timestamp_ms"] >= since_ms]
        cursor = page.get("next_cursor")
        if not page.get("has_more") or not cursor or (items and items[-1]["timestamp_ms"] < since_ms):
            return out


def main():
    since_ms = int(os.environ.get("SINCE_MS", "0"))
    fx = float(os.environ["FX"])
    uak = open(os.environ["KEDAYA_KEY_FILE"]).read().strip()
    state = get(os.environ["CPA_URL"] + "/v0/management/kedaya/state",
                {"Authorization": "Bearer " + os.environ["CPA_MANAGEMENT_KEY"]})
    lanes = state.get("lanes") or []
    events = omc_events(os.environ["OMC_URL"], os.environ["OMC_COOKIE_JAR"], since_ms)

    omc = defaultdict(lambda: {"requests": 0, "unpriced": 0, "cost_usd": 0.0, "input": 0, "output": 0, "cache_read": 0, "cache_creation": 0, "models": set()})
    for e in events:
        # Lane identity: the Kedaya model behind the recorded id (kedaya/<m> or kd-<g>/<m>).
        name = e["model"].split("/", 1)[1] if "/" in e["model"] else e["model"]
        row = omc[name]
        row["requests"] += 1
        row["models"].add(e["model"])
        if e.get("pricing_status") == "priced":
            row["cost_usd"] += e.get("cost_usd") or 0
        else:
            row["unpriced"] += 1
        t = e.get("tokens") or {}
        for k in ("input", "output", "cache_read", "cache_creation"):
            row[k] += t.get(k) or 0

    report = []
    for lane in lanes:
        url = f"https://kedaya.ai/api/v1/usage?page=1&page_size=200&api_key_id={lane['key_id']}"
        rows = get(url, {"Authorization": "Bearer " + uak})["data"]["items"]
        rows = [r for r in rows if datetime.fromisoformat(r["created_at"]).timestamp() * 1000 >= since_ms]
        k = {"requests": len(rows), "actual_cny": sum(r["actual_cost"] for r in rows),
             "input": sum(r["input_tokens"] for r in rows), "output": sum(r["output_tokens"] for r in rows),
             "cache_read": sum(r["cache_read_tokens"] for r in rows), "cache_creation": sum(r["cache_creation_tokens"] for r in rows),
             "groups": sorted({r["group_id"] for r in rows})}
        o = omc[lane["model"]]
        kedaya_usd = k["actual_cny"] / fx
        report.append({
            "lane": lane["model"], "key_id": lane["key_id"], "now_on_group": lane["group_id"],
            "omc": {**o, "models": sorted(o["models"])},
            "kedaya": {**k, "actual_usd": kedaya_usd},
            "omc_over_kedaya": (o["cost_usd"] / kedaya_usd) if kedaya_usd else None,
        })
    json.dump({"since_ms": since_ms, "fx": fx, "lanes": report}, sys.stdout, indent=1, default=list)
    print()


if __name__ == "__main__":
    main()
