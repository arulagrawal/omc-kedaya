package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// catalog is one consistent read of Kedaya: groups with their models and
// prices, personal multiplier overrides, and the channel monitor.
type catalog struct {
	ReadAt time.Time
	Groups map[int64]plazaGroup
	Health map[int64]groupHealth
}

var catalogCache struct {
	sync.Mutex
	value catalog
}

const catalogTTL = 5 * time.Minute

func readCatalog(a account, fresh bool) (catalog, error) {
	catalogCache.Lock()
	defer catalogCache.Unlock()
	if !fresh && time.Since(catalogCache.value.ReadAt) < catalogTTL && catalogCache.value.Groups != nil {
		return catalogCache.value, nil
	}
	groups, err := a.plaza()
	if err != nil {
		return catalog{}, err
	}
	rates, err := a.groupRates()
	if err != nil {
		rates = nil // overrides are optional; the plaza rate stands
	}
	health, err := a.health("24h")
	if err != nil {
		health = map[int64]groupHealth{}
	}
	c := catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{}, Health: health}
	for _, g := range groups {
		if r, ok := rates[itoa(g.ID)]; ok && r > 0 {
			g.RateMultiplier = r
		}
		c.Groups[g.ID] = g
	}
	catalogCache.value = c
	return c, nil
}

// at is the instant group costs are compared for: when the catalog was read.
func (c catalog) at() time.Time {
	if c.ReadAt.IsZero() {
		return time.Now()
	}
	return c.ReadAt
}

func (c catalog) model(groupID int64, name string) (plazaGroup, plazaModel, bool) {
	g, ok := c.Groups[groupID]
	if !ok {
		return g, plazaModel{}, false
	}
	for _, m := range g.Models {
		if m.Name == name {
			return g, m, true
		}
	}
	return g, plazaModel{}, false
}

// basePrice is the price for prompts below the first long-context step: the
// model's top-level price with any fields a zero-threshold interval sets laid
// over it.
func basePrice(m plazaModel) tokenPrice {
	base := m.Pricing.tokenPrice
	for _, iv := range m.Pricing.Intervals {
		if iv.MinTokens == 0 {
			base = overlay(base, iv.tokenPrice)
		}
	}
	return base
}

// overlay lays the prices top sets over base. A cache price top leaves out
// keeps base's ratio to the input price, so a long-context step that only
// restates input and output does not bill cache reads as full input.
func overlay(base, top tokenPrice) tokenPrice {
	out := base
	if top.Input != nil {
		out.Input = top.Input
	}
	if top.Output != nil {
		out.Output = top.Output
	}
	scaled := func(p *float64) *float64 {
		if p == nil || base.Input == nil || *base.Input == 0 || out.Input == nil {
			return p
		}
		v := *p * *out.Input / *base.Input
		return &v
	}
	out.CacheRead, out.CacheWrite = scaled(base.CacheRead), scaled(base.CacheWrite)
	if top.CacheRead != nil {
		out.CacheRead = top.CacheRead
	}
	if top.CacheWrite != nil {
		out.CacheWrite = top.CacheWrite
	}
	return out
}

// billable reports a group and model the plugin can price per token.
func billable(g plazaGroup, m plazaModel) bool {
	if m.Pricing.BillingMode != "" && m.Pricing.BillingMode != "token" {
		return false
	}
	if g.RateMultiplier <= 0 || (g.SubscriptionType != "" && g.SubscriptionType != "standard") {
		return false
	}
	b := basePrice(m)
	return b.Input != nil && b.Output != nil
}

// usable reports a group that may carry traffic now: billable, and not rated
// critical by Kedaya's own monitor.
func (c catalog) usable(g plazaGroup, m plazaModel) bool {
	if !billable(g, m) {
		return false
	}
	h, seen := c.Health[g.ID]
	if !seen {
		return true
	}
	switch h.Health.Overall {
	case "critical", "unhealthy", "down":
		return false
	}
	return true
}

// cacheRate is the group-wide share of prompt tokens served from cache that
// Kedaya's monitor saw. Unknown reads as 0.5, a neutral guess.
func (c catalog) cacheRate(groupID int64) float64 {
	if h, ok := c.Health[groupID]; ok && (h.Health.Cache != "" || h.Metrics.CacheRate > 0) {
		return h.Metrics.CacheRate
	}
	return 0.5
}

// Typical agent request used to compare groups: a long prompt that is mostly
// a cached prefix, and a short answer.
const (
	profilePrompt = 60000
	profileOutput = 1500
)

func priceOr(p *float64, fallback float64) float64 {
	if p == nil {
		return fallback
	}
	return *p
}

// expectedCost is what one typical request costs on a group, in Kedaya
// dollars, when hit of its prompt is read from cache. A miss is billed as a
// cache write where the platform charges one (Anthropic), else as input.
// effectiveRate is the group multiplier in force at t: the peak multiplier
// applies inside the group's peak window on Kedaya's clock.
func effectiveRate(g plazaGroup, t time.Time) float64 {
	if !g.PeakEnabled || g.PeakRateMultiplier <= 0 {
		return g.RateMultiplier
	}
	start, errStart := hhmm(g.PeakStart)
	end, errEnd := hhmm(g.PeakEnd)
	loc, errLoc := time.LoadLocation(kedayaZone)
	if errStart != nil || errEnd != nil || errLoc != nil {
		return g.RateMultiplier
	}
	local := t.In(loc)
	now := local.Hour()*100 + local.Minute()
	inside := now >= start && now < end
	if end <= start { // window wraps past midnight
		inside = now >= start || now < end
	}
	if inside {
		return g.RateMultiplier * g.PeakRateMultiplier
	}
	return g.RateMultiplier
}

// expectedCost is what one typical request costs on a group at t, in Kedaya
// dollars, when hit of its prompt is read from cache. A miss is billed as a
// cache write where the platform charges one (Anthropic), else as input.
func expectedCostAt(g plazaGroup, m plazaModel, hit float64, t time.Time) float64 {
	g.RateMultiplier = effectiveRate(g, t)
	return expectedCost(g, m, hit)
}

func expectedCost(g plazaGroup, m plazaModel, hit float64) float64 {
	b := basePrice(m)
	in := priceOr(b.Input, 0)
	read := priceOr(b.CacheRead, in)
	write := in
	if g.Platform == "anthropic" {
		write = priceOr(b.CacheWrite, in)
	}
	out := priceOr(b.Output, 0)
	perRequest := hit*profilePrompt*read + (1-hit)*profilePrompt*write + profileOutput*out
	return g.RateMultiplier * perRequest
}

type candidate struct {
	Group     plazaGroup
	Model     plazaModel
	CacheRate float64
	Cost      float64
	Health    string
}

// candidates are the usable groups serving a model, cheapest first.
func (c catalog) candidates(model string) []candidate {
	var out []candidate
	for _, g := range c.Groups {
		for _, m := range g.Models {
			if m.Name != model || !c.usable(g, m) {
				continue
			}
			h := c.cacheRate(g.ID)
			out = append(out, candidate{Group: g, Model: m, CacheRate: h, Cost: expectedCostAt(g, m, h, c.at()), Health: c.Health[g.ID].Health.Overall})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost != out[j].Cost {
			return out[i].Cost < out[j].Cost
		}
		return out[i].Group.ID < out[j].Group.ID
	})
	return out
}

// billableGroups are the groups that can bill a model per token, sorted.
func (c catalog) billableGroups(model string) []int64 {
	var out []int64
	for _, g := range c.Groups {
		for _, m := range g.Models {
			if m.Name == model && billable(g, m) {
				out = append(out, g.ID)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// modelNames is every model any group serves, for the picker.
func (c catalog) modelNames() []string {
	seen := map[string]bool{}
	for _, g := range c.Groups {
		for _, m := range g.Models {
			seen[m.Name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// omcPrice is the body of OMC's PUT /api/v1/pricing/models/{model}, in real
// USD per million tokens.
type omcPrice struct {
	Model      string    `json:"model"`
	GroupID    int64     `json:"group_id"`
	GroupName  string    `json:"group_name"`
	Mode       string    `json:"mode"`
	Prompt     float64   `json:"prompt_price_per_1m"`
	Completion float64   `json:"completion_price_per_1m"`
	CacheRead  float64   `json:"cache_read_price_per_1m"`
	CacheWrite float64   `json:"cache_write_price_per_1m"`
	Tiers      []omcTier `json:"tiers"`
	// Fingerprint names these exact rates, so the page can tell a synced
	// price from one that changed since (FX, multiplier, Kedaya list price).
	Fingerprint string `json:"fingerprint"`
}

type omcTier struct {
	MinPromptTokens int64    `json:"min_prompt_tokens,omitempty"`
	UTCStart        *int     `json:"utc_start,omitempty"`
	UTCEnd          *int     `json:"utc_end,omitempty"`
	TimeZone        string   `json:"time_zone,omitempty"`
	Prompt          *float64 `json:"prompt_price_per_1m,omitempty"`
	Completion      *float64 `json:"completion_price_per_1m,omitempty"`
	CacheRead       *float64 `json:"cache_read_price_per_1m,omitempty"`
	CacheWrite      *float64 `json:"cache_write_price_per_1m,omitempty"`
}

// kedayaZone is the clock Kedaya's peak window is published on.
const kedayaZone = "Asia/Shanghai"

// priceFor turns Kedaya's price for a model on a group into OMC's custom
// price: Kedaya's per-token price times the group multiplier is what Kedaya
// bills (verified against actual_cost), and a Kedaya dollar costs one CNY.
func priceFor(g plazaGroup, m plazaModel, omcModel string, fx float64) (omcPrice, error) {
	if fx <= 0 {
		return omcPrice{}, errors.New("fx rate must be positive")
	}
	perM := func(perToken, rate float64) float64 {
		return round9(perToken * 1e6 * rate / fx)
	}
	rates := func(t tokenPrice, rate float64) (float64, float64, float64, float64) {
		in := priceOr(t.Input, 0)
		return perM(in, rate), perM(priceOr(t.Output, 0), rate), perM(priceOr(t.CacheRead, in), rate), perM(priceOr(t.CacheWrite, in), rate)
	}
	base := basePrice(m)
	intervals := priceSteps(m, base)
	return pricedTiers(g, omcModel, base, intervals, rates)
}

func priceSteps(m plazaModel, base tokenPrice) []priceInterval {
	inclusiveMax := map[int64]bool{}
	for _, iv := range m.Pricing.Intervals {
		if iv.MaxTokens != nil {
			inclusiveMax[*iv.MaxTokens] = true
		}
	}
	var intervals []priceInterval
	for _, iv := range m.Pricing.Intervals {
		if iv.MinTokens > 0 {
			iv.tokenPrice = overlay(base, iv.tokenPrice)
			// Kedaya publishes "<=100K" with max_tokens 100000 and ">100K"
			// with min_tokens 100000: the boundary belongs to the lower step,
			// while OMC's min_prompt_tokens means "at least".
			if inclusiveMax[iv.MinTokens] {
				iv.MinTokens++
			}
			intervals = append(intervals, iv)
		}
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i].MinTokens < intervals[j].MinTokens })
	return intervals
}

func pricedTiers(g plazaGroup, omcModel string, base tokenPrice, intervals []priceInterval, rates func(tokenPrice, float64) (float64, float64, float64, float64)) (omcPrice, error) {
	out := omcPrice{Model: omcModel, GroupID: g.ID, GroupName: g.Name, Mode: "custom", Tiers: []omcTier{}}
	out.Prompt, out.Completion, out.CacheRead, out.CacheWrite = rates(base, g.RateMultiplier)
	tier := func(t tokenPrice, rate float64, min int64, start, end *int) omcTier {
		p, c, r, w := rates(t, rate)
		ot := omcTier{MinPromptTokens: min, UTCStart: start, UTCEnd: end, Prompt: &p, Completion: &c, CacheRead: &r, CacheWrite: &w}
		if start != nil {
			ot.TimeZone = kedayaZone
		}
		return ot
	}
	for _, iv := range intervals {
		out.Tiers = append(out.Tiers, tier(iv.tokenPrice, g.RateMultiplier, iv.MinTokens, nil, nil))
	}
	if g.PeakEnabled && g.PeakRateMultiplier > 0 {
		start, errStart := hhmm(g.PeakStart)
		end, errEnd := hhmm(g.PeakEnd)
		if errStart != nil || errEnd != nil {
			return omcPrice{}, fmt.Errorf("group %d publishes an unreadable peak window %q-%q", g.ID, g.PeakStart, g.PeakEnd)
		}
		peak := g.RateMultiplier * g.PeakRateMultiplier
		// OMC tiers do not stack, so a peak tier exists for the base rate and
		// for every long-context step.
		out.Tiers = append(out.Tiers, tier(base, peak, 0, &start, &end))
		for _, iv := range intervals {
			out.Tiers = append(out.Tiers, tier(iv.tokenPrice, peak, iv.MinTokens, &start, &end))
		}
	}
	out.Fingerprint = fingerprint(out)
	return out, nil
}

func fingerprint(p omcPrice) string {
	raw, _ := json.Marshal([]any{p.Model, p.Prompt, p.Completion, p.CacheRead, p.CacheWrite, p.Tiers})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func hhmm(s string) (int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, errors.New("want HH:MM")
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 24 || mm < 0 || mm > 59 {
		return 0, errors.New("want HH:MM")
	}
	return hh*100 + mm, nil
}

func round9(v float64) float64 { return math.Round(v*1e9) / 1e9 }
