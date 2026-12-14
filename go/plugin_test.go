package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func f(v float64) *float64 { return &v }

func haiku() plazaModel {
	return plazaModel{Name: "claude-haiku-4-5-20251001", Pricing: modelPricing{BillingMode: "token",
		tokenPrice: tokenPrice{Input: f(1e-6), Output: f(5e-6), CacheWrite: f(1.25e-6), CacheRead: f(1e-7)}}}
}

func group(id int64, rate float64, models ...plazaModel) plazaGroup {
	return plazaGroup{ID: id, Name: "g" + itoa(id), Platform: "anthropic", RateMultiplier: rate, Models: models}
}

func health(overall string, cache float64) groupHealth {
	var h groupHealth
	h.Health.Overall, h.Metrics.CacheRate = overall, cache
	return h
}

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9*math.Max(1, math.Abs(want)) {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
}

// Kedaya bills per-token price x group multiplier in Kedaya dollars (one CNY
// each); OMC wants real USD per million tokens.
func TestPriceForConvertsKedayaDollarsToUSD(t *testing.T) {
	p, err := priceFor(group(10, 0.05), haiku(), "kd-10/claude-haiku-4-5-20251001", 7.1)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "prompt", p.Prompt, 1*0.05/7.1)
	near(t, "completion", p.Completion, 5*0.05/7.1)
	near(t, "cache read", p.CacheRead, 0.1*0.05/7.1)
	near(t, "cache write", p.CacheWrite, 1.25*0.05/7.1)
	if len(p.Tiers) != 0 {
		t.Fatalf("tiers = %v, want none", p.Tiers)
	}
}

func TestPriceForLongContextAndPeakTiersDoNotStack(t *testing.T) {
	m := haiku()
	m.Pricing.Intervals = []priceInterval{
		{MinTokens: 200000, tokenPrice: tokenPrice{Input: f(2e-6), Output: f(10e-6)}},
		{MinTokens: 0, tokenPrice: tokenPrice{Input: f(1e-6), Output: f(5e-6)}},
	}
	g := group(53, 0.8, m)
	g.PeakEnabled, g.PeakStart, g.PeakEnd, g.PeakRateMultiplier = true, "09:00", "18:30", 1.5
	p, err := priceFor(g, m, "x", 1)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "base prompt", p.Prompt, 0.8)
	if len(p.Tiers) != 3 {
		t.Fatalf("want long-context, peak and peak+long-context tiers, got %d", len(p.Tiers))
	}
	long, peak, both := p.Tiers[0], p.Tiers[1], p.Tiers[2]
	if long.MinPromptTokens != 200000 || long.UTCStart != nil {
		t.Fatalf("long tier = %+v", long)
	}
	near(t, "long prompt", *long.Prompt, 1.6)
	if peak.MinPromptTokens != 0 || *peak.UTCStart != 900 || *peak.UTCEnd != 1830 || peak.TimeZone != kedayaZone {
		t.Fatalf("peak tier = %+v", peak)
	}
	near(t, "peak prompt", *peak.Prompt, 1.2)
	if both.MinPromptTokens != 200000 || both.UTCStart == nil {
		t.Fatalf("peak+long tier = %+v", both)
	}
	near(t, "peak long prompt", *both.Prompt, 2.4)
}

func TestCandidatesSkipCriticalGroupsAndRankByCacheAwareCost(t *testing.T) {
	cat := catalog{
		Groups: map[int64]plazaGroup{1: group(1, 0.05, haiku()), 2: group(2, 0.05, haiku()), 3: group(3, 0.8, haiku())},
		Health: map[int64]groupHealth{1: health("critical", 0.9), 2: health("healthy", 0.2), 3: health("healthy", 0.95)},
	}
	got := cat.candidates("claude-haiku-4-5-20251001")
	if len(got) != 2 || got[0].Group.ID != 2 || got[1].Group.ID != 3 {
		t.Fatalf("candidates = %v", ids(got))
	}
}

// A cheap group with poor caching can still beat an expensive group with good
// caching; the ranking is on expected cost, not on hit rate.
func TestExpectedCostCacheMissesAreWritesOnAnthropic(t *testing.T) {
	g := group(1, 1, haiku())
	cold, warm := expectedCost(g, haiku(), 0), expectedCost(g, haiku(), 1)
	near(t, "cold", cold, profilePrompt*1.25e-6+profileOutput*5e-6)
	near(t, "warm", warm, profilePrompt*1e-7+profileOutput*5e-6)
}

func ids(cs []candidate) []int64 {
	var out []int64
	for _, c := range cs {
		out = append(out, c.Group.ID)
	}
	return out
}

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	cfg := defaults()
	cat := catalog{
		Groups: map[int64]plazaGroup{10: group(10, 0.05, haiku()), 53: group(53, 0.8, haiku()), 99: group(99, 0.06, haiku())},
		Health: map[int64]groupHealth{10: health("healthy", 0.9), 53: health("healthy", 0.9), 99: health("healthy", 0.9)},
	}
	lane := credential{Model: "claude-haiku-4-5-20251001", GroupID: 53, BoundAt: now.Add(-3 * time.Hour)}
	if d := decide(lane, cat, observation{}, nil, cfg, now); !d.Move || d.Best != 10 {
		t.Fatalf("expensive group: %+v", d)
	}
	lane.BoundAt = now.Add(-10 * time.Minute)
	if d := decide(lane, cat, observation{}, nil, cfg, now); d.Move || !strings.Contains(d.Reason, "joined") {
		t.Fatalf("dwell must hold a cost move: %+v", d)
	}
	cat.Health[53] = health("critical", 0.9)
	if d := decide(lane, cat, observation{}, nil, cfg, now); !d.Move {
		t.Fatalf("an unusable group is left at once: %+v", d)
	}
	// On the cheapest group, a near-equal alternative is not worth a cold cache.
	lane = credential{Model: "claude-haiku-4-5-20251001", GroupID: 10, BoundAt: now.Add(-3 * time.Hour)}
	if d := decide(lane, cat, observation{}, nil, cfg, now); d.Move {
		t.Fatalf("cheapest group must stay: %+v", d)
	}
	// Measured misses on the current group make the alternative clearly cheaper.
	if d := decide(lane, cat, observation{Requests: 40, HitRate: 0.05}, nil, cfg, now); !d.Move || d.Best != 99 || !strings.Contains(d.HitSource, "own 40") {
		t.Fatalf("observed cache misses must move the lane: %+v", d)
	}
}

func TestObserveCountsOnlyTheCurrentGroupSinceJoining(t *testing.T) {
	joined := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	lane := credential{GroupID: 10, BoundAt: joined}
	rows := []usageRow{
		{GroupID: 10, CreatedAt: joined.Add(time.Minute), InputTokens: 100, CacheReadTokens: 900},
		{GroupID: 10, CreatedAt: joined.Add(2 * time.Minute), InputTokens: 500, CacheCreationTokens: 500},
		{GroupID: 53, CreatedAt: joined.Add(3 * time.Minute), InputTokens: 1000},
		{GroupID: 10, CreatedAt: joined.Add(-time.Minute), CacheReadTokens: 1000},
	}
	o := observe(rows, lane, joined.Add(-time.Hour))
	if o.Requests != 2 {
		t.Fatalf("requests = %d", o.Requests)
	}
	near(t, "hit", o.HitRate, 900.0/2000)
}

func TestUpstreamModel(t *testing.T) {
	for in, want := range map[string]string{"kedaya/gpt-5.6-sol": "gpt-5.6-sol", "kd-109/gpt-5.6-sol": "gpt-5.6-sol", "MiniMaxAI/MiniMax-M3": "MiniMaxAI/MiniMax-M3"} {
		if got, _ := upstreamModel(in); got != want {
			t.Fatalf("upstreamModel(%q) = %q", in, got)
		}
	}
	if _, g := upstreamModel("kd-109/x"); g != 109 {
		t.Fatalf("group = %d", g)
	}
}

func TestRouteModelKeepsThinkingSuffix(t *testing.T) {
	remember(credential{Kind: "lane", Model: "gpt-5.6-sol", GroupID: 109, Secret: "sk-x"})
	defer forgetLane("gpt-5.6-sol")
	r := routeModel(pluginapi.ModelRouteRequest{RequestedModel: "kedaya/gpt-5.6-sol(high)"})
	if !r.Handled || r.Target != provider || r.TargetModel != "kd-109/gpt-5.6-sol(high)" || r.TargetKind != pluginapi.ModelRouteTargetProvider {
		t.Fatalf("route = %+v", r)
	}
	if r := routeModel(pluginapi.ModelRouteRequest{RequestedModel: "gpt-5.6-sol"}); r.Handled {
		t.Fatalf("unprefixed models are not ours: %+v", r)
	}
}

func TestStartRewriterZeroesOnlyMessageStartPromptUsage(t *testing.T) {
	start := `{"type":"message_start","message":{"usage":{"cache_creation":{"ephemeral_1h_input_tokens":3194},"cache_creation_input_tokens":3194,"cache_read_input_tokens":0,"input_tokens":933,"output_tokens":1}}}`
	delta := "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"cache_creation_input_tokens\":0,\"input_tokens\":378}}\n\n"
	stream := "event: message_start\ndata: " + start + "\n\n" + delta
	r := &startRewriter{}
	var out []byte
	for i := 0; i < len(stream); i += 7 { // arbitrary chunk boundaries
		out = append(out, r.push([]byte(stream[i:min(i+7, len(stream))]))...)
	}
	out = append(out, r.flush()...)
	text := string(out)
	if !strings.HasSuffix(text, delta) {
		t.Fatalf("later events must pass untouched: %q", text)
	}
	var doc struct {
		Message struct {
			Usage map[string]any `json:"usage"`
		} `json:"message"`
	}
	first := strings.SplitN(strings.SplitN(text, "data: ", 2)[1], "\n", 2)[0]
	if err := json.Unmarshal([]byte(first), &doc); err != nil {
		t.Fatal(err)
	}
	u := doc.Message.Usage
	if u["input_tokens"] != 0.0 || u["cache_creation_input_tokens"] != 0.0 || u["output_tokens"] != 1.0 || u["cache_creation"] != nil {
		t.Fatalf("usage = %v", u)
	}
}

func TestCleanResponsesBody(t *testing.T) {
	out := cleanResponsesBody([]byte(`{"object":"response","prompt_cache_retention":"24h","usage":{"input_tokens":5}}`))
	if strings.Contains(string(out), "prompt_cache_retention") || !strings.Contains(string(out), `"input_tokens":5`) {
		t.Fatalf("body = %s", out)
	}
}

// Two groups at the same rate: the lane measured poor caching on group 2,
// so it moved to group 1. Measuring poor caching on group 1 too must not send
// it back to group 2 on the strength of group 2's group-wide figure.
func TestDecideUsesOwnHistoryAndDoesNotFlap(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	cfg := defaults()
	cat := catalog{
		Groups: map[int64]plazaGroup{1: group(1, 0.1, haiku()), 2: group(2, 0.1, haiku())},
		Health: map[int64]groupHealth{1: health("healthy", 0.9), 2: health("healthy", 0.9)},
	}
	lane := credential{Model: "claude-haiku-4-5-20251001", GroupID: 1, BoundAt: now.Add(-3 * time.Hour)}
	poor := observation{Requests: 30, HitRate: 0.1}
	if d := decide(lane, cat, poor, nil, cfg, now); !d.Move || d.Best != 2 {
		t.Fatalf("without history group 2 looks better: %+v", d)
	}
	if d := decide(lane, cat, poor, map[int64]observation{2: {Requests: 30, HitRate: 0.05, At: now.Add(-time.Hour)}}, cfg, now); d.Move {
		t.Fatalf("group 2 was measured worse; must stay: %+v", d)
	}
}

// A long-context step that restates only input and output keeps the base
// cache-to-input ratio instead of billing cache reads as full input.
func TestOverlayScalesMissingCachePrices(t *testing.T) {
	m := haiku()
	m.Pricing.Intervals = []priceInterval{{MinTokens: 200000, tokenPrice: tokenPrice{Input: f(2e-6), Output: f(10e-6)}}}
	p, err := priceFor(group(1, 1, m), m, "x", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Tiers) != 1 {
		t.Fatalf("tiers = %+v", p.Tiers)
	}
	near(t, "long cache read", *p.Tiers[0].CacheRead, 0.2)
	near(t, "long cache write", *p.Tiers[0].CacheWrite, 2.5)
	// A model priced only through a zero-threshold interval is still billable.
	only := plazaModel{Name: "m", Pricing: modelPricing{BillingMode: "token", Intervals: []priceInterval{{MinTokens: 0, tokenPrice: tokenPrice{Input: f(1e-6), Output: f(2e-6)}}}}}
	if !billable(group(1, 0.5, only), only) {
		t.Fatal("interval-only model must be billable")
	}
	if billable(group(1, 0, haiku()), haiku()) {
		t.Fatal("a zero multiplier is not a price")
	}
	sub := group(1, 0.5, haiku())
	sub.SubscriptionType = "subscription"
	if billable(sub, haiku()) {
		t.Fatal("subscription groups are not billed per token")
	}
}

func TestFingerprintChangesWithFX(t *testing.T) {
	a, _ := priceFor(group(10, 0.05), haiku(), "kd-10/m", 7.1)
	b, _ := priceFor(group(10, 0.05), haiku(), "kd-10/m", 7.0)
	c, _ := priceFor(group(10, 0.05), haiku(), "kd-10/m", 7.1)
	if a.Fingerprint == b.Fingerprint || a.Fingerprint != c.Fingerprint {
		t.Fatalf("fingerprints %s %s %s", a.Fingerprint, b.Fingerprint, c.Fingerprint)
	}
}

func TestDecideIgnoresStaleHistory(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	cfg := defaults()
	cat := catalog{
		Groups: map[int64]plazaGroup{1: group(1, 0.1, haiku()), 2: group(2, 0.1, haiku())},
		Health: map[int64]groupHealth{1: health("healthy", 0.9), 2: health("healthy", 0.9)},
	}
	lane := credential{Model: "claude-haiku-4-5-20251001", GroupID: 1, BoundAt: now.Add(-3 * time.Hour)}
	stale := map[int64]observation{2: {Requests: 30, HitRate: 0.05, At: now.Add(-2 * historyTTL)}}
	if d := decide(lane, cat, observation{Requests: 30, HitRate: 0.1}, stale, cfg, now); !d.Move || d.Best != 2 {
		t.Fatalf("a day-old verdict must not pin the lane: %+v", d)
	}
}

func TestStartRewriterSkipsPingsAndKeepsCRLF(t *testing.T) {
	start := `{"type":"message_start","message":{"usage":{"cache_creation_input_tokens":3194,"input_tokens":933,"output_tokens":1}}}`
	stream := ": keep-alive\r\n\r\nevent: ping\r\ndata: {\"type\":\"ping\"}\r\n\r\nevent: message_start\r\ndata: " + start + "\r\n\r\nevent: message_stop\r\ndata: {}\r\n\r\n"
	r := &startRewriter{}
	out := string(r.push([]byte(stream))) + string(r.flush())
	if strings.Contains(out, "3194") || strings.Contains(out, "933") {
		t.Fatalf("message_start after pings was not rewritten: %q", out)
	}
	if strings.Count(out, "\r\n\r\n") != 4 || strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n") {
		t.Fatalf("line endings changed: %q", out)
	}
}

func TestWithHostFieldsKeepsOperatorFields(t *testing.T) {
	dir := t.TempDir()
	setAuthDir(dir)
	defer func() { registry.Lock(); registry.authDir = ""; registry.Unlock() }()
	c := credential{Type: provider, Kind: "lane", Model: "m", KeyID: 1, GroupID: 2}
	c.Secret = "sk-" + "test"
	if err := os.WriteFile(filepath.Join(dir, c.fileName()), []byte(`{"type":"kedaya","kind":"lane","model":"m","group_id":9,"priority":5,"note":"mine"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c)
	var got map[string]any
	_ = json.Unmarshal(withHostFields(raw, c.fileName()), &got)
	if got["priority"] != 5.0 || got["note"] != "mine" || got["group_id"] != 2.0 {
		t.Fatalf("merged = %v", got)
	}
}

func TestLongContextBoundaryBelongsToLowerStep(t *testing.T) {
	m := haiku()
	hundredK := int64(100000)
	m.Pricing.Intervals = []priceInterval{
		{MinTokens: 0, MaxTokens: &hundredK, tokenPrice: tokenPrice{Input: f(1e-7), Output: f(5e-7)}},
		{MinTokens: 100000, tokenPrice: tokenPrice{Input: f(5e-7), Output: f(2.5e-6)}},
	}
	p, err := priceFor(group(10, 1, m), m, "x", 1)
	if err != nil || len(p.Tiers) != 1 {
		t.Fatalf("p=%+v err=%v", p, err)
	}
	if p.Tiers[0].MinPromptTokens != 100001 {
		t.Fatalf("a 100000-token prompt is <=100K on Kedaya; OMC tier starts at %d", p.Tiers[0].MinPromptTokens)
	}
	near(t, "base prompt", p.Prompt, 0.1)
}

func TestRankingUsesPeakRate(t *testing.T) {
	cheapOffPeak := group(1, 0.1, haiku())
	cheapOffPeak.PeakEnabled, cheapOffPeak.PeakStart, cheapOffPeak.PeakEnd, cheapOffPeak.PeakRateMultiplier = true, "09:00", "18:00", 10
	flat := group(2, 0.5, haiku())
	cat := catalog{Groups: map[int64]plazaGroup{1: cheapOffPeak, 2: flat}, Health: map[int64]groupHealth{1: health("healthy", 0.9), 2: health("healthy", 0.9)}}
	loc, _ := time.LoadLocation(kedayaZone)
	cat.ReadAt = time.Date(2026, 12, 14, 12, 0, 0, 0, loc)
	if got := cat.candidates("claude-haiku-4-5-20251001"); got[0].Group.ID != 2 {
		t.Fatalf("at noon Shanghai group 1 costs 1.0x: %v", ids(got))
	}
	cat.ReadAt = time.Date(2026, 12, 14, 22, 0, 0, 0, loc)
	if got := cat.candidates("claude-haiku-4-5-20251001"); got[0].Group.ID != 1 {
		t.Fatalf("off peak group 1 costs 0.1x: %v", ids(got))
	}
}

func TestMeasuredZeroCacheIsNotUnknown(t *testing.T) {
	h := health("healthy", 0)
	h.Health.Cache = "critical"
	cat := catalog{Health: map[int64]groupHealth{1: h}}
	if r := cat.cacheRate(1); r != 0 {
		t.Fatalf("measured 0%% read as %v", r)
	}
	if r := cat.cacheRate(2); r != 0.5 {
		t.Fatalf("unmonitored group = %v", r)
	}
}

func TestMovePriceGap(t *testing.T) {
	cfg := defaults()
	cat := catalog{Groups: map[int64]plazaGroup{10: group(10, 0.05, haiku()), 53: group(53, 0.8, haiku())}}
	lane := credential{Model: "claude-haiku-4-5-20251001", GroupID: 10}
	st := pluginState{PricedModels: map[string]string{}}
	if why := movePriceGap(cat, lane, 53, cfg, st); why == "" {
		t.Fatal("an unsynced destination must hold the move")
	}
	p, _ := priceFor(cat.Groups[53], haiku(), groupModel(53, lane.Model), cfg.FXCNYPerUSD)
	st.PricedModels[p.Model] = p.Fingerprint
	if why := movePriceGap(cat, lane, 53, cfg, st); why != "" {
		t.Fatalf("synced destination: %s", why)
	}
	cat.Groups[53] = group(53, 0.9, haiku()) // multiplier changed since the sync
	if why := movePriceGap(cat, lane, 53, cfg, st); why == "" {
		t.Fatal("a changed multiplier must hold the move")
	}
}

func TestDecideLeavesUnusableGroupEvenIfDearer(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	cat := catalog{
		Groups: map[int64]plazaGroup{10: group(10, 0.05, haiku()), 53: group(53, 0.8, haiku())},
		Health: map[int64]groupHealth{10: health("critical", 0.9), 53: health("healthy", 0.9)},
	}
	d := decide(credential{Model: "claude-haiku-4-5-20251001", GroupID: 10, BoundAt: now}, cat, observation{}, nil, defaults(), now)
	if !d.Move || d.Usable || d.Best != 53 {
		t.Fatalf("%+v", d)
	}
}

func TestReAddAfterRemoveIsNotDisabled(t *testing.T) {
	dir := t.TempDir()
	setAuthDir(dir)
	defer func() { registry.Lock(); registry.authDir = ""; registry.Unlock() }()
	c := credential{Type: provider, Kind: "lane", Model: "m", KeyID: 2, GroupID: 2}
	if err := os.WriteFile(filepath.Join(dir, c.fileName()), []byte(`{"type":"kedaya","kind":"removed","disabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c)
	if strings.Contains(string(withHostFields(raw, c.fileName())), "disabled") {
		t.Fatal("tombstone disabled flag leaked into the new lane")
	}
}

func TestMovesApplyOnlyInRoutedNamingWithAutoMove(t *testing.T) {
	cfg := defaults()
	if !movesApply(true, cfg) || movesApply(false, cfg) {
		t.Fatal("routed + auto_move must apply requested moves only")
	}
	cfg.Naming = namingStable
	if movesApply(true, cfg) {
		t.Fatal("stable naming must never apply monitor moves")
	}
	cfg.Naming, cfg.AutoMove = namingRouted, false
	if movesApply(true, cfg) {
		t.Fatal("auto_move off must not apply")
	}
}
