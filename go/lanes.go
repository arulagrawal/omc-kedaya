package main

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"
)

// signIn checks a personal key against Kedaya and saves the account.
func signIn(key string) (credential, error) {
	laneMu.Lock()
	defer laneMu.Unlock()
	a := account{key: key}
	m, err := a.me()
	if err != nil {
		return credential{}, err
	}
	c := credential{Type: provider, Kind: "account", PersonalKey: key, AccountEmail: m.Email, UpdatedAt: time.Now().UTC()}
	if _, old, ok := currentAccount(); ok {
		if old.AccountEmail != "" && old.AccountEmail != m.Email && len(allLanes()) > 0 {
			return credential{}, fmt.Errorf("lanes belong to %s; remove them before signing in as %s", old.AccountEmail, m.Email)
		}
		c.Models = old.Models
	}
	return c, saveCredential(c)
}

var laneMu sync.Mutex // one writer for lanes and the account's model list

// syncAccountModels rewrites the account's list of lane models so CPA re-reads
// which stable names it publishes.
func syncAccountModels() error {
	_, acct, ok := currentAccount()
	if !ok {
		return errors.New("not signed in")
	}
	var models []string
	for _, l := range allLanes() {
		models = append(models, l.Model)
	}
	sort.Strings(models)
	acct.Models, acct.UpdatedAt = models, time.Now().UTC()
	return saveCredential(acct)
}

// addLane creates a key for a model on its cheapest usable group and saves the
// lane. An existing lane for the model is left alone.
func addLane(model string, allowed groupList) (credential, error) {
	laneMu.Lock()
	defer laneMu.Unlock()
	if l, ok := laneFor(model); ok {
		if allowed != nil {
			return credential{}, errors.New("model already active; edit its allowed groups in Active models")
		}
		return l, nil
	}
	a, _, ok := currentAccount()
	if !ok {
		return credential{}, errors.New("not signed in")
	}
	cat, err := readCatalog(a, false)
	if err != nil {
		return credential{}, err
	}
	if err := allowed.validate(cat, model, nil); err != nil {
		return credential{}, err
	}
	best, err := allowed.best(cat, model)
	if err != nil {
		return credential{}, err
	}
	k, err := a.createKey("omc "+model, best.ID)
	if err != nil {
		if isForbidden(err) {
			return credential{}, errors.New("the personal key cannot create inference keys; enable key write on https://kedaya.ai/profile")
		}
		return credential{}, err
	}
	lane := credential{Type: provider, Kind: "lane", Model: model, Secret: k.Key, KeyID: k.ID,
		GroupID: best.ID, GroupName: best.Name, Platform: best.Platform, AllowedGroups: allowed, BoundAt: time.Now().UTC()}
	if err := saveCredential(lane); err != nil {
		// The key exists at Kedaya but CPA could not keep it; do not leak it.
		_ = a.deleteKey(k.ID)
		return credential{}, err
	}
	return lane, syncAccountModels()
}

// removeLane deletes the lane's key at Kedaya and stops publishing it. The auth
// file is disabled rather than deleted, since a plugin cannot delete files.
func removeLane(model string) error {
	laneMu.Lock()
	defer laneMu.Unlock()
	lane, ok := laneFor(model)
	if !ok {
		return nil
	}
	a, _, ok := currentAccount()
	if !ok {
		return errors.New("not signed in")
	}
	for _, b := range lane.Bindings {
		if err := deleteBinding(a, b.ID); err != nil {
			return err
		}
	}
	if err := a.deleteKey(lane.KeyID); err != nil {
		var e *apiError
		if !errors.As(err, &e) || e.Status != 404 {
			return err
		}
	}
	forgetLane(model)
	if err := writeAuth(lane.fileName(), []byte(`{"type":"kedaya","kind":"removed","disabled":true}`)); err != nil {
		return err
	}
	return syncAccountModels()
}

// moveLane rebinds a lane's key to another group. The sk- value stays, so CPA
// keeps the same credential; only the group, and in routed naming the model
// id, change.
func moveLane(model string, to int64, reason string, automatic bool) (credential, error) {
	laneMu.Lock()
	defer laneMu.Unlock()
	lane, ok := laneFor(model)
	if !ok {
		return credential{}, fmt.Errorf("no lane for %s", model)
	}
	a, _, ok := currentAccount()
	if !ok {
		return credential{}, errors.New("not signed in")
	}
	cat, err := readCatalog(a, false)
	if err != nil {
		return credential{}, err
	}
	return rebindLocked(a, cat, lane, to, reason, automatic)
}

type priceSyncRequired struct{ reason string }

func (e priceSyncRequired) Error() string { return e.reason }

// The destination and the policy are saved together under laneMu.
func rebindLocked(a account, cat catalog, lane credential, to int64, reason string, automatic bool) (credential, error) {
	model := lane.Model
	if !lane.AllowedGroups.allows(to) {
		return credential{}, fmt.Errorf("group %d is not allowed for %s", to, model)
	}
	if lane.GroupID == to {
		return lane, nil
	}
	g, m, ok := cat.model(to, model)
	if !ok || !cat.usable(g, m) {
		return credential{}, fmt.Errorf("group %d is unavailable for %s", to, model)
	}
	if cfg := getConfig(); cfg.Naming == namingRouted {
		if why := movePriceGap(cat, lane, to, cfg, loadState()); why != "" {
			return credential{}, priceSyncRequired{why}
		}
	}
	if autoMoveEffective(getConfig()) || len(lane.Bindings) > 0 {
		moved, err := promote(a, lane, g)
		if err != nil {
			return credential{}, err
		}
		_ = updateState(func(s *pluginState) {
			s.Moves = append(s.Moves, moveRecord{At: time.Now().UTC(), Model: model, KeyID: moved.KeyID, FromGroup: lane.GroupID, ToGroup: to, Reason: reason, Automatic: automatic})
		})
		return moved, nil
	}
	if _, err := a.moveKey(lane.KeyID, to); err != nil {
		return credential{}, err
	}
	from := lane.GroupID
	moved := lane
	moved.GroupID, moved.GroupName, moved.Platform, moved.BoundAt = g.ID, g.Name, g.Platform, time.Now().UTC()
	if err := saveCredential(moved); err != nil {
		// Kedaya now bills the new group while CPA still routes and prices the
		// old one. Put the key back; if that fails too, the next monitor run
		// adopts whatever group Kedaya reports.
		if _, back := a.moveKey(lane.KeyID, from); back != nil {
			log.Printf("kedaya: %s: key moved to group %d but could not be saved (%v) or moved back (%v); the monitor will reconcile", model, to, err, back)
		}
		return credential{}, err
	}
	lane = moved
	_ = updateState(func(s *pluginState) {
		s.Moves = append(s.Moves, moveRecord{At: time.Now().UTC(), Model: model, KeyID: lane.KeyID, FromGroup: from, ToGroup: to, Reason: reason, Automatic: automatic})
	})
	log.Printf("kedaya: moved %s from group %d to %d: %s", model, from, to, reason)
	return lane, nil
}

// reconcile makes the lane's saved group match the group Kedaya bills its key
// on, after a move whose save failed or a change made on kedaya.ai.
func reconcile(a account, cat catalog, lane credential) credential {
	k, err := a.getKey(lane.KeyID)
	laneMu.Lock()
	defer laneMu.Unlock()
	current, ok := laneFor(lane.Model)
	if !ok {
		return credential{}
	}
	// Discard a remote read that overlapped a move or key replacement.
	if err != nil || k.GroupID == 0 || current.KeyID != lane.KeyID || !current.BoundAt.Equal(lane.BoundAt) {
		return current
	}
	if current.GroupID == k.GroupID {
		if current.pendingSave {
			current.pendingSave = false
			if err := saveCredential(current); err != nil {
				current.pendingSave = true
				log.Printf("kedaya: retry saving %s: %v", current.Model, err)
			}
		}
		return current
	}
	if len(current.Bindings) > 0 {
		// Restore the original binding instead of overwriting another group's key.
		if _, err := a.moveKey(current.KeyID, current.GroupID); err != nil {
			log.Printf("kedaya: could not restore default group for %s: %v", current.Model, err)
		}
		return current
	}
	g := cat.Groups[k.GroupID]
	from := current.GroupID
	current.pendingSave = false
	current.GroupID, current.GroupName, current.Platform, current.BoundAt = k.GroupID, g.Name, g.Platform, time.Now().UTC()
	if err := saveCredential(current); err != nil {
		log.Printf("kedaya: %s: Kedaya bills group %d, local says %d, and saving the correction failed: %v", lane.Model, k.GroupID, from, err)
		current.pendingSave = true
		remember(current)
		return current
	}
	_ = updateState(func(s *pluginState) {
		s.Moves = append(s.Moves, moveRecord{At: time.Now().UTC(), Model: current.Model, KeyID: current.KeyID, FromGroup: from, ToGroup: k.GroupID, Reason: "adopted the group Kedaya reports for the key", Automatic: true})
	})
	log.Printf("kedaya: %s: adopted group %d that Kedaya reports for key %d (was %d)", lane.Model, k.GroupID, lane.KeyID, from)
	return current
}

// observation is the lane's own recent traffic on its current group.
type observation struct {
	Requests int       `json:"requests"`
	HitRate  float64   `json:"hit_rate"`
	At       time.Time `json:"at,omitempty"`
}

// historyTTL is how long a lane's measurement on a group it left stays
// trusted. Groups change upstream accounts; an old verdict should not pin a
// lane away forever.
const historyTTL = 24 * time.Hour

// observe reads the lane's billed requests since it joined its group.
func observe(rows []usageRow, lane credential, since time.Time) observation {
	var o observation
	var read, prompt int64
	for _, r := range rows {
		if r.GroupID != lane.GroupID || r.CreatedAt.Before(since) || r.CreatedAt.Before(lane.BoundAt) {
			continue
		}
		o.Requests++
		read += r.CacheReadTokens
		prompt += r.InputTokens + r.CacheReadTokens + r.CacheCreationTokens
	}
	if prompt > 0 {
		o.HitRate = float64(read) / float64(prompt)
	}
	return o
}

// decision is what the monitor concluded for one lane.
type decision struct {
	Model       string      `json:"model"`
	Group       int64       `json:"group"`
	HitRate     float64     `json:"hit_rate"`
	HitSource   string      `json:"hit_source"`
	CurrentCost float64     `json:"current_cost"`
	Best        int64       `json:"best_group"`
	BestCost    float64     `json:"best_cost"`
	Usable      bool        `json:"usable"`
	Pending     bool        `json:"pending,omitempty"`
	Move        bool        `json:"move"`
	Reason      string      `json:"reason"`
	Seen        observation `json:"observed"`
}

// decide compares the lane's current group with every usable alternative,
// each at the cache rate the lane itself measured there when it has enough
// samples, else at the rate Kedaya's monitor reports for the group. A cost
// move must save move_margin and wait min_dwell; an unusable group is left at
// once.
func decide(lane credential, cat catalog, seen observation, history map[int64]observation, cfg config, now time.Time) decision {
	d := decision{Model: lane.Model, Group: lane.GroupID, Seen: seen}
	g, m, served := cat.model(lane.GroupID, lane.Model)
	usable := lane.AllowedGroups.allows(lane.GroupID) && served && cat.usable(g, m)
	d.HitRate, d.HitSource = cat.cacheRate(lane.GroupID), "group monitor"
	if seen.Requests >= cfg.MinSamples {
		d.HitRate, d.HitSource = seen.HitRate, fmt.Sprintf("own %d requests", seen.Requests)
	}
	d.Usable = usable
	if served {
		d.CurrentCost = expectedCostAt(g, m, d.HitRate, now)
	}
	var best *candidate
	bestSource := ""
	for _, c := range cat.candidates(lane.Model) {
		if c.Group.ID == lane.GroupID || !lane.AllowedGroups.allows(c.Group.ID) {
			continue
		}
		source := "group monitor"
		if h, ok := history[c.Group.ID]; ok && h.Requests >= cfg.MinSamples && now.Sub(h.At) < historyTTL {
			c.CacheRate, source = h.HitRate, fmt.Sprintf("own %d requests earlier", h.Requests)
			c.Cost = expectedCostAt(c.Group, c.Model, c.CacheRate, now)
		}
		if best == nil || c.Cost < best.Cost {
			c := c
			best, bestSource = &c, source
		}
	}
	if best == nil {
		d.Reason = "no other allowed group is usable for this model"
		return d
	}
	d.Best, d.BestCost = best.Group.ID, best.Cost
	switch {
	case !lane.AllowedGroups.allows(lane.GroupID):
		d.Move, d.Reason = true, fmt.Sprintf("group %d is outside the allowed groups", lane.GroupID)
	case !usable:
		d.Move, d.Reason = true, fmt.Sprintf("group %d is no longer usable (%s)", lane.GroupID, cat.Health[lane.GroupID].Health.Overall)
	case best.Cost >= d.CurrentCost*(1-cfg.MoveMargin):
		d.Reason = fmt.Sprintf("best alternative %d saves under %.0f%%", best.Group.ID, cfg.MoveMargin*100)
	case now.Sub(lane.BoundAt) < time.Duration(cfg.MinDwellMinutes)*time.Minute:
		d.Reason = fmt.Sprintf("group %d would save %.0f%% but the lane joined its group %s ago", best.Group.ID, 100*(1-best.Cost/d.CurrentCost), now.Sub(lane.BoundAt).Round(time.Minute))
	default:
		d.Move = true
		d.Reason = fmt.Sprintf("cache hit %.0f%% (%s) makes group %d cost %.5f per typical request; group %d at %.0f%% hit (%s) costs %.5f", 100*d.HitRate, d.HitSource, lane.GroupID, d.CurrentCost, best.Group.ID, 100*best.CacheRate, bestSource, best.Cost)
	}
	return d
}

// runMonitor evaluates every lane once and, when apply is set, moves the ones
// that should move.
func runMonitor(apply bool) ([]decision, error) {
	monitorRun.Lock()
	defer monitorRun.Unlock()
	a, _, ok := currentAccount()
	if !ok {
		return nil, errors.New("not signed in")
	}
	cat, err := readCatalog(a, true)
	if err != nil {
		return nil, err
	}
	cfg := getConfig()
	apply = movesApply(apply, cfg)
	now := time.Now()
	st := loadState()
	var out []decision
	for _, lane := range allLanes() {
		lane = reconcile(a, cat, lane)
		if lane.Model == "" {
			continue
		}
		if apply {
			if err := provision(lane.Model, cat); err != nil {
				return nil, err
			}
			lane, _ = laneFor(lane.Model)
			_, count, best, problem := routingDetails(lane, nil, now)
			d := decision{Model: lane.Model, Group: lane.GroupID, Best: best, Usable: best != 0}
			d.Reason = fmt.Sprintf("%d pinned sessions; new session recommendation: group %d", count, best)
			if best == 0 {
				d.Reason = "no ready group; check health and sync prices"
			}
			if problem != "" {
				d.Reason += "; " + problem
			}
			out = append(out, d)
			continue
		}
		rows, err := a.usage(lane.KeyID, 100)
		if err != nil {
			rows = nil
		}
		seen := observe(rows, lane, now.Add(-3*time.Hour))
		seen.At = now
		// Only a full sample replaces what was measured before: a quiet hour
		// must not erase a bad verdict and let the lane flap back.
		if seen.Requests >= cfg.MinSamples {
			model, group := lane.Model, lane.GroupID
			_ = updateState(func(s *pluginState) {
				if s.Observed == nil {
					s.Observed = map[string]map[int64]observation{}
				}
				if s.Observed[model] == nil {
					s.Observed[model] = map[int64]observation{}
				}
				s.Observed[model][group] = seen
			})
		}
		d := decide(lane, cat, seen, st.Observed[lane.Model], cfg, now)
		out = append(out, d)
	}
	lastMonitor.Lock()
	lastMonitor.at, lastMonitor.decisions = now, out
	lastMonitor.Unlock()
	return out, nil
}

func autoMoveEffective(cfg config) bool { return cfg.AutoMove && cfg.Naming == namingRouted }

// movesApply is whether a monitor run may move lanes. Moves apply only in
// routed naming: in stable naming a move changes the price behind a name OMC
// has already priced, so stable lanes move only by hand from the page.
func movesApply(requested bool, cfg config) bool { return requested && autoMoveEffective(cfg) }

// movePriceGap says why a move to group would be priced wrong in OMC, or ""
// when OMC holds the destination's current price. Published is not priced: a
// failed write, a new group or a changed multiplier leave OMC behind.
func movePriceGap(cat catalog, lane credential, group int64, cfg config, st pluginState) string {
	g, m, ok := cat.model(group, lane.Model)
	if !ok {
		return fmt.Sprintf("group %d does not serve %s", group, lane.Model)
	}
	id := groupModel(group, lane.Model)
	p, err := priceFor(g, m, id, cfg.FXCNYPerUSD)
	if err != nil {
		return err.Error()
	}
	if st.PricedModels[id] != p.Fingerprint {
		return id + " has no current price in OMC; click Sync prices"
	}
	return ""
}

// monitorRun keeps one evaluation at a time: the ticker, the page's check
// and "Move to best" all read and move the same lanes.
var monitorRun sync.Mutex

var lastMonitor struct {
	sync.Mutex
	at        time.Time
	decisions []decision
}

var monitorStop chan struct{}
var monitorMu sync.Mutex

// startMonitor runs the monitor on its own clock inside CPA's process.
func startMonitor() {
	monitorMu.Lock()
	defer monitorMu.Unlock()
	if monitorStop != nil {
		close(monitorStop)
	}
	stop := make(chan struct{})
	monitorStop = stop
	interval := time.Duration(getConfig().MonitorMinutes) * time.Minute
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if _, _, ok := currentAccount(); ok {
					// In stable naming a move changes the price behind a name
					// OMC has already priced, so moves wait for the page.
					if _, err := runMonitor(true); err != nil {
						log.Printf("kedaya: monitor: %v", err)
					}
				}
			}
		}
	}()
}

func stopMonitor() {
	monitorMu.Lock()
	defer monitorMu.Unlock()
	if monitorStop != nil {
		close(monitorStop)
		monitorStop = nil
	}
}
