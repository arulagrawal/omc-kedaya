package main

import (
	"math"
	"time"
)

type workload struct{ prompt, output, growth, turns float64 }

func blend(old, v float64) float64 {
	if old == 0 {
		return v
	}
	return .9*old + .1*v
}
func (w *workload) finish(n int) { w.turns = blend(w.turns, float64(min(100, n))) }

type cacheStats struct {
	at                  time.Time
	read, total, weight float64
	samples             int
}

func (s cacheStats) decay(now time.Time) float64 {
	return math.Exp2(-max(0, now.Sub(s.at).Hours()) / 3)
}
func (s *cacheStats) observe(read, total int, now time.Time) {
	if total <= 0 || read < 0 || read > total {
		return
	}
	d := s.decay(now)
	if now.Sub(s.at) >= historyTTL {
		d = 0
		s.samples = 0
	}
	s.read = s.read*d + float64(read)
	s.total = s.total*d + float64(total)
	s.weight = s.weight*d + 1
	s.at = now
	s.samples++
}
func (s *cacheStats) estimate(prior float64, k int, now time.Time) (float64, int) {
	prior = min(1, max(0, prior))
	if s == nil || s.total == 0 || now.Sub(s.at) >= historyTTL {
		return prior, 0
	}
	n := s.weight * s.decay(now)
	return (n*s.read/s.total + float64(k)*prior) / (n + float64(k)), s.samples
}

type Forecast struct {
	ColdCost     float64 `json:"cold_cost"`
	WarmCost     float64 `json:"warm_cost"`
	SessionCost  float64 `json:"session_cost"`
	EstimatedHit float64 `json:"estimated_hit"`
	Samples      int     `json:"samples"`
	Sessions     int     `json:"sessions"`
	Turns        int     `json:"turns"`
	Ready        bool    `json:"ready"`
	Recommended  bool    `json:"recommended"`
	Reason       string  `json:"reason,omitempty"`
}

func forecast(g plazaGroup, m plazaModel, prior float64, stats *cacheStats, w workload, cfg config, now time.Time) Forecast {
	if w.prompt <= 0 {
		w.prompt = profilePrompt
	}
	if w.output <= 0 {
		w.output = profileOutput
	}
	if w.turns <= 0 {
		w.turns = float64(cfg.SessionTurns)
	}
	hit, n := stats.estimate(prior, cfg.MinSamples, now)
	q := Forecast{EstimatedHit: hit, Samples: n, Turns: max(1, min(100, int(math.Round(w.turns))))}
	rate := effectiveRate(g, now)
	base := basePrice(m)
	tiers := priceSteps(m, base)
	for i := 0; i < q.Turns; i++ {
		prompt := math.Round(w.prompt + float64(i)*w.growth)
		b := base
		for _, tier := range tiers {
			if prompt >= float64(tier.MinTokens) {
				b = tier.tokenPrice
			}
		}
		in := priceOr(b.Input, 0)
		read := priceOr(b.CacheRead, in)
		write := in
		if g.Platform == "anthropic" {
			write = priceOr(b.CacheWrite, in)
		}
		cost := func(h float64) float64 { return rate * (prompt*(h*read+(1-h)*write) + w.output*priceOr(b.Output, 0)) }
		if i == 0 {
			q.ColdCost = cost(0)
			q.SessionCost = q.ColdCost
			q.WarmCost = cost(hit)
		} else {
			q.SessionCost += cost(hit)
		}
	}
	if q.Turns > 1 {
		q.WarmCost = (q.SessionCost - q.ColdCost) / float64(q.Turns-1)
	}
	return q
}
