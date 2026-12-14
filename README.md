# omc-kedaya

A CLIProxyAPI plugin that runs a [Kedaya](https://kedaya.ai) account from Oh My CPA: you pick models, the plugin creates and maintains the inference keys, keeps each one on the cheapest healthy group, moves it when caching on that group goes bad, and writes Kedaya's real prices into OMC so the dashboard shows what Kedaya bills.

Built against CPA v8.1.25 (SDK schema 13) and stock OMC v0.4.30. No OMC changes.

## How it works

- **Account.** Sign in on the plugin page (OMC → Plugins → Kedaya) with a `uak_` personal key that has key write enabled. The plugin uses it only for `/api/v1/*`.
- **Lanes.** Each selected model is a lane: one `sk-` key bound to one group. The plugin picks the group with the lowest expected cost for a typical agent request (60k-token prompt, mostly cached; 1.5k output), skipping groups Kedaya's monitor rates `critical`.
- **Moves.** `PUT /api/v1/keys/:id` rebinds the same key, so CPA's credential never changes. The monitor (every `monitor_interval_minutes`) compares the current group, at the cache hit rate this lane actually got there, with each alternative, at the rate the lane measured there before or Kedaya's group-wide figure. It moves when the saving beats `move_margin` and the lane has been on its group for `min_dwell_minutes`, or at once when the group becomes unusable. Moves are logged on the page.
- **Execution.** Requests go to Kedaya in the client's own protocol (`/v1/messages`, `/v1/responses`, `/v1/chat/completions`, `/v1beta`), streaming or not.
- **Pricing.** OMC price = Kedaya per-token price × group multiplier ÷ `fx_cny_per_usd` (one Kedaya dollar costs one CNY). Long-context intervals and peak windows become OMC tiers. **Sync prices to OMC** writes them with your OMC session, after asking OMC to re-read CPA's model list.

## Naming

| `naming` | Client asks for | OMC records and prices | After a group move |
| --- | --- | --- | --- |
| `routed` (default) | `kedaya/<model>` | `kd-<group>/<model>`; every usable group is published and priced up front | Correct with no sync. Usage is split per group. |
| `stable` | `kedaya/<model>` | `kedaya/<model>` at the current group's price | Under-priced until you sync. OMC never reprices those requests. |

Measured on this box (`docs/decisions.tsv`, `docs/evidence/`): after a move from group 10 (0.05×) to 53 (0.8×), `routed` recorded 1.00000× Kedaya's bill. `stable` recorded 0.0625× until the next sync, and those requests stayed wrong after it. In `stable` naming the monitor therefore never moves lanes on its own; use the page.

## Config (`plugins.configs.omc-kedaya`)

`naming` (routed), `fx_cny_per_usd` (7.1), `auto_move` (true), `monitor_interval_minutes` (10), `min_dwell_minutes` (120), `move_margin` (0.25), `min_samples` (20).

## Build and test

```sh
cd go && go test ./... && go vet ./...
CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -ldflags "-s -w" -o omc-kedaya.so .
# The CPA image is Debian 12 (glibc 2.36). Check the build needs no newer glibc:
objdump -T omc-kedaya.so | grep -o 'GLIBC_[0-9.]*' | sort -uV | tail -1   # 2.34 on Ubuntu 24.04
```

Copy `omc-kedaya.so` into CPA's plugin directory and enable it under `plugins.configs.omc-kedaya`.

`scripts/` holds the end-to-end harness: `traffic.py` sends a cache-friendly request mix through CPA, `compare.py`/`compare.sh` compare OMC's recorded cost with Kedaya's `actual_cost` per key, and `ui.js` drives the plugin page in OMC with Playwright.

## Known limits

- CPA v8.1.25 misreads two Kedaya answers, so the plugin evens them out: it drops `prompt_cache_retention` from non-streaming Responses bodies (otherwise CPA records zero tokens), and it zeroes prompt-side usage in Anthropic `message_start` (some groups put unbilled cache-write estimates there).
- A plugin cannot delete auth files, so a removed lane leaves a disabled stub file.
- A client that disconnects cancels the upstream request (via CPA's `host.context.wait`); a stream that sends nothing for 10 minutes is dropped.
- The secrets live in the auth files, as every CPA credential does: CPA's management list hides them, its raw download returns them.
- After the monitor evacuates a lane from an unusable group, the lane waits `min_dwell_minutes` before a cost move back.
- A move happens only when OMC already holds the destination's current price (same rates, FX and multiplier as the last **Sync prices**); otherwise the page shows it as waiting. Each monitor run also adopts the group Kedaya reports for every key, so a move made on kedaya.ai or a save that failed mid-move heals itself.
- Requests already in flight when a key moves are billed at the new group's rate but recorded under the old group's name. The window is the length of one request.
- Not live-tested: peak windows (no Kedaya group has one today), a prompt exactly at a long-context boundary, Gemini, and the remote-move-then-failed-save path (unit logic and the reconcile half are proven).
- Gemini protocol forwarding and peak-hour tiers are covered by unit tests only. No live Gemini group was healthy and no group has peak pricing enabled today.
