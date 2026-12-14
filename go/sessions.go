package main

import (
	"crypto/sha256"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Pins are local to one CPA process. Only the digest is retained.
type sessionID [32]byte

func sessionIdentity(r pluginapi.ModelRouteRequest) (sessionID, bool) {
	caller, _ := r.Metadata["caller_scope"].(string)
	id, _ := r.Metadata["execution_session_id"].(string)
	for _, h := range []string{"X-Claude-Code-Session-Id", "Session-Id", "Session_id", "X-Http-Session-Id", "X-Session-ID", "X-Session-Affinity", "X-Slot-Session-Id"} {
		if v := strings.TrimSpace(r.Headers.Get(h)); v != "" {
			id = v
			break
		}
	}
	if id == "" && len(r.Body) > 0 {
		var data struct {
			Session      string `json:"session_id"`
			Conversation string `json:"conversation_id"`
			Chat         string `json:"chat_id"`
			Cache        string `json:"prompt_cache_key"`
			Metadata     struct {
				User string `json:"user_id"`
			} `json:"metadata"`
		}
		if json.Unmarshal(r.Body, &data) == nil {
			var user struct {
				Session string `json:"session_id"`
			}
			_ = json.Unmarshal([]byte(data.Metadata.User), &user)
			if _, suffix, ok := strings.Cut(data.Metadata.User, "_session_"); ok {
				user.Session = suffix
			}
			for _, v := range []string{data.Session, data.Conversation, data.Chat, user.Session, data.Cache} {
				if v != "" {
					id = v
					break
				}
			}
		}
	}
	return sha256.Sum256([]byte(caller + "\x00" + id)), id != ""
}

type pin struct {
	group  int64
	last   time.Time
	turns  int
	prompt int
}
type routeSnapshot struct {
	cat     catalog
	ready   map[int64]int64
	problem string
	fx      float64
}
type modelSessions struct {
	routeSnapshot
	pins    map[sessionID]pin
	stats   map[int64]*cacheStats
	profile workload
	retry   map[int64]time.Time
}

var routing = struct {
	sync.Mutex
	models map[string]*modelSessions
}{models: map[string]*modelSessions{}}

func forgetSessions(model string) { routing.Lock(); delete(routing.models, model); routing.Unlock() }
func publishRoutes(l credential, cat catalog, cfg config, st pluginState, invalid map[int64]bool, problem string) {
	snap := routeSnapshot{cat: cat, ready: map[int64]int64{}, problem: problem, fx: cfg.FXCNYPerUSD}
	for _, c := range cat.candidates(l.Model) {
		id := c.Group.ID
		b := l.keyFor(id)
		if b.ID > 0 && !invalid[id] && l.AllowedGroups.allows(id) && movePriceGap(cat, l, id, cfg, st) == "" {
			snap.ready[id] = b.ID
		}
	}
	routing.Lock()
	defer routing.Unlock()
	s := routing.models[l.Model]
	if s == nil {
		s = &modelSessions{pins: map[sessionID]pin{}, stats: map[int64]*cacheStats{}, retry: map[int64]time.Time{}}
		routing.models[l.Model] = s
	}
	s.routeSnapshot = snap
	for id, p := range s.pins {
		if snap.ready[p.group] == 0 {
			delete(s.pins, id)
		}
	}
}
func (s *modelSessions) eligible(l credential, id int64, now time.Time) bool {
	return l.AllowedGroups.allows(id) && s.ready[id] != 0 && s.ready[id] == l.keyFor(id).ID && !now.Before(s.retry[id])
}
func (s *modelSessions) expire(now time.Time, cfg config) {
	for id, p := range s.pins {
		if now.Sub(p.last) >= time.Duration(cfg.SessionMinutes)*time.Minute {
			if id != (sessionID{}) {
				s.profile.finish(p.turns)
			}
			delete(s.pins, id)
		}
	}
}
func (s *modelSessions) rank(l credential, now time.Time, cfg config, profile workload) int64 {
	best := int64(0)
	cost := math.Inf(1)
	for id := range s.ready {
		if !s.eligible(l, id, now) {
			continue
		}
		g, m, ok := s.cat.model(id, l.Model)
		if !ok {
			continue
		}
		q := forecast(g, m, s.cat.cacheRate(id), s.stats[id], profile, cfg, now)
		if q.SessionCost < cost || (q.SessionCost == cost && id < best) {
			best, cost = id, q.SessionCost
		}
	}
	return best
}

func chooseSession(l credential, req pluginapi.ModelRouteRequest, now time.Time) int64 {
	cfg := getConfig()
	if !autoMoveEffective(cfg) {
		return l.GroupID
	}
	id, identified := sessionIdentity(req)
	if !identified {
		id = sessionID{}
	}
	prompt := len(req.Body) / 4
	routing.Lock()
	defer routing.Unlock()
	s := routing.models[l.Model]
	if s == nil {
		return l.GroupID
	}
	if s.fx != cfg.FXCNYPerUSD {
		return 0
	}
	s.expire(now, cfg)
	p, exists := s.pins[id]
	if !exists || !s.eligible(l, p.group, now) {
		profile := s.profile
		if prompt > 0 {
			profile.prompt = float64(prompt)
		}
		group := s.rank(l, now, cfg, profile)
		if group == 0 {
			return 0
		}
		p = pin{group: group}
	}
	if identified && p.turns > 0 && prompt > p.prompt && p.prompt > 0 {
		s.profile.growth = blend(s.profile.growth, float64(prompt-p.prompt))
	}
	p.last, p.prompt, p.turns = now, prompt, p.turns+1
	if len(s.pins) < 8192 || exists {
		s.pins[id] = p
	}
	return p.group
}

func sessionKey(l credential, id int64, now time.Time) (binding, bool) {
	cfg := getConfig()
	if !l.AllowedGroups.allows(id) {
		return binding{}, false
	}
	routing.Lock()
	defer routing.Unlock()
	s := routing.models[l.Model]
	if !autoMoveEffective(cfg) || s == nil {
		return l.keyFor(id), id == l.GroupID
	}
	if s.fx != cfg.FXCNYPerUSD {
		return binding{}, false
	}
	return l.keyFor(id), s.eligible(l, id, now)
}
func coolDown(l credential) {
	routing.Lock()
	defer routing.Unlock()
	if s := routing.models[l.Model]; s != nil && s.ready[l.GroupID] == l.KeyID {
		s.retry[l.GroupID] = time.Now().Add(time.Minute)
	}
}

func routingDetails(l credential, options []groupOption, now time.Time) (bool, int, int64, string) {
	cfg := getConfig()
	routing.Lock()
	defer routing.Unlock()
	s := routing.models[l.Model]
	if s == nil || !autoMoveEffective(cfg) || s.fx != cfg.FXCNYPerUSD {
		return false, 0, 0, ""
	}
	s.expire(now, cfg)
	counts := map[int64]int{}
	for _, p := range s.pins {
		if s.eligible(l, p.group, now) {
			counts[p.group]++
		}
	}
	best := s.rank(l, now, cfg, s.profile)
	for i := range options {
		o := &options[i]
		g, m, ok := s.cat.model(o.ID, l.Model)
		if !ok {
			continue
		}
		q := forecast(g, m, s.cat.cacheRate(o.ID), s.stats[o.ID], s.profile, cfg, now)
		q.Sessions = counts[o.ID]
		q.Ready = s.eligible(l, o.ID, now)
		q.Recommended = o.ID == best
		switch {
		case !l.AllowedGroups.allows(o.ID):
			q.Reason = "Excluded by model policy"
		case !o.Usable:
			q.Reason = "Group unavailable"
		case now.Before(s.retry[o.ID]):
			q.Reason = "Retrying after an upstream failure"
		case !q.Ready:
			q.Reason = "Needs a current price and verified key"
		}
		o.Forecast = &q
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	return best != 0, total, best, s.problem
}
