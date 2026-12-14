# omc-kedaya

Use [Kedaya](https://kedaya.ai) in Oh My CPA. Choose the groups each model can use, route new sessions by estimated cost, and sync group prices to OMC.

Built against CPA v8.1.25 (SDK schema 13) and stock OMC v0.4.30. No OMC changes.

## How it works

- **Account.** Sign in on the plugin page (OMC → Plugins → Kedaya) with a `uak_` personal key that has key write enabled. The plugin uses it only for `/api/v1/*`.
- **Groups.** Click an active model or **Choose groups** before adding it. Select one group to pin the model. Select several to restrict automatic routing. **Allow all groups** includes future groups.
- **Keys.** The existing key stays as the model default. With routed naming and auto move enabled, price sync and monitor checks can create one inference key per eligible group per model. Check your key quota before upgrading. Removing a model deletes its managed keys.
- **Sessions.** New sessions choose the lowest forecast cost among usable, allowed groups with a verified key. Later turns keep that group until expiry, exclusion, failure or loss of eligibility. The plugin does not replay failed requests. A stale OMC price affects cost accounting there, not routing.
- **Execution.** Requests go to Kedaya in the client's own protocol (`/v1/messages`, `/v1/responses`, `/v1/chat/completions`, `/v1beta`), streaming or not.
- **Pricing.** OMC price = Kedaya per-token price × group multiplier ÷ `fx_cny_per_usd` (one Kedaya dollar costs one CNY). Long-context intervals and peak windows become OMC tiers. **Sync prices to OMC** writes them with your OMC session, after asking OMC to re-read CPA's model list.

## Naming

| `naming` | Client asks for | OMC records and prices | After a group move |
| --- | --- | --- | --- |
| `routed` (default) | `kedaya/<model>` | `kd-<group>/<model>`; every usable group is published and priced up front | Correct with no sync. Usage is split per group. |
| `stable` | `kedaya/<model>` | `kedaya/<model>` at the current group's price | Under-priced until you sync. OMC never reprices those requests. |

Measured on this box (`docs/decisions.tsv`, `docs/evidence/`): after a move from group 10 (0.05×) to 53 (0.8×), `routed` recorded 1.00000× Kedaya's bill. `stable` recorded 0.0625× until the next sync, and those requests stayed wrong after it. In `stable` naming the monitor therefore never moves lanes on its own; use the page.

## Config (`plugins.configs.omc-kedaya`)

`naming` (routed), `fx_cny_per_usd` (7.1), `auto_move` (true), `monitor_interval_minutes` (10), `session_idle_minutes` (30), `session_turns` (10), `min_samples` (20). The legacy `min_dwell_minutes` and `move_margin` settings do not govern new session choices.

## Session costs and upgrades

After upgrading, review **Allowed groups**, then choose **Sync prices to OMC** to correct OMC cost tracking. Use **Check groups now** to refresh health and retry missing keys. Routing keeps working when prices drift; new groups get keys only once their price is synced. Stable naming or `auto_move: false` uses the model default.

The forecast adds one cold turn to the estimated cost of later turns. Each turn costs `multiplier × (prompt × (hit × read + (1 − hit) × miss) + output × output_price)`. A cold turn has zero hits. Anthropic misses use the cache write price when available. Other misses use input pricing. The calculation applies peak multipliers and long-context tiers.

The initial profile uses 60,000 prompt tokens and 1,500 output tokens. Routing estimates the incoming prompt from the request size at four bytes per token. The picker shows a representative forecast. The plugin learns output size, context growth and completed session length. For each model and group, warm observations decay with a three-hour half-life. The group monitor contributes `min_samples` equivalent observations. Unknown cache rates start at 50%.

CPA metadata, client session headers and supported conversation identifiers supply affinity. Unidentified requests share one pin per model. Pins and learned estimates are process-local and reset on restart. The idle timeout approximates upstream cache lifetime. Neither a pin nor a forecast guarantees a cache hit or a lower bill.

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
- Use the plugin to change groups. Changes made directly on Kedaya can affect billing before the next monitor check.
- Requests already in flight when a key moves are billed at the new group's rate but recorded under the old group's name. The window is the length of one request.
- Not live-tested: peak windows (no Kedaya group has one today), a prompt exactly at a long-context boundary, Gemini, and the remote-move-then-failed-save path (unit logic and the reconcile half are proven).
- Request size is bounded by CPA's `server.max-request-body-bytes` (unlimited by default) and available memory. The plugin adds no lower cap, so image-heavy conversations pass through at full size.
- Gemini protocol forwarding and peak-hour tiers are covered by unit tests only. No live Gemini group was healthy and no group has peak pricing enabled today.
