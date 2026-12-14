package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const mgmtPrefix = "/v0/management/kedaya"
const resourcePrefix = "/v0/resource/plugins/" + pluginID

//go:embed page.html
var pageHTML []byte

func managementRoutes() map[string]any {
	routes := []map[string]string{}
	for _, r := range []struct{ method, path string }{
		{"GET", "/state"}, {"GET", "/catalog"}, {"GET", "/prices"},
		{"GET", "/groups"}, {"POST", "/groups"},
		{"POST", "/signin"}, {"POST", "/lanes"}, {"POST", "/move"}, {"POST", "/monitor"}, {"POST", "/prices/synced"},
	} {
		routes = append(routes, map[string]string{"method": r.method, "path": mgmtPrefix + r.path})
	}
	return map[string]any{
		"routes":    routes,
		"resources": []map[string]string{{"path": "/page", "menu": "Kedaya", "description": "Kedaya account, lanes, group moves and OMC price sync."}},
	}
}

func jsonResponse(status int, v any) pluginapi.ManagementResponse {
	raw, _ := json.Marshal(v)
	return pluginapi.ManagementResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}, Body: raw}
}

func fail(status int, err error) pluginapi.ManagementResponse {
	return jsonResponse(status, map[string]string{"error": err.Error()})
}

func handleManagement(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if req.Path == resourcePrefix+"/page" {
		// Resource routes are not management-authenticated: the page carries no
		// data, it only calls the authenticated routes below.
		return pluginapi.ManagementResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/html; charset=utf-8"}, "Cache-Control": {"no-store"}}, Body: pageHTML}
	}
	route := strings.TrimPrefix(req.Path, mgmtPrefix)
	switch req.Method + " " + route {
	case "GET /state":
		return jsonResponse(200, stateView())
	case "GET /catalog":
		return catalogView()
	case "GET /prices":
		return pricesView()
	case "GET /groups":
		model := req.Query.Get("model")
		if model == "" {
			return jsonResponse(400, map[string]string{"error": "model is required"})
		}
		a, _, ok := currentAccount()
		if !ok {
			return jsonResponse(401, map[string]string{"error": "not signed in"})
		}
		cat, err := readCatalog(a, false)
		if err != nil {
			return fail(502, err)
		}
		options := cat.groupOptions(model)
		if l, ok := laneFor(model); ok {
			routingDetails(l, options, time.Now())
		}
		return jsonResponse(200, options)
	case "POST /groups":
		var body groupChange
		if json.Unmarshal(req.Body, &body) != nil || body.Model == "" || body.All == (body.Allowed != nil) {
			return jsonResponse(400, map[string]string{"error": "specify a model and either all or allowed_groups"})
		}
		lane, moved, err := setGroups(body)
		if _, needsSync := err.(priceSyncRequired); needsSync {
			return jsonResponse(409, map[string]any{"error": err.Error(), "needs_sync": true})
		}
		if err != nil {
			return fail(409, err)
		}
		refreshModelBindings(lane.Model)
		return jsonResponse(200, map[string]any{"group_id": lane.GroupID, "moved": moved})
	case "POST /signin":
		var body struct {
			PersonalKey string `json:"personal_key"`
		}
		if json.Unmarshal(req.Body, &body) != nil || !strings.HasPrefix(strings.TrimSpace(body.PersonalKey), "uak_") {
			return jsonResponse(400, map[string]string{"error": "paste a uak_ personal key from https://kedaya.ai/profile"})
		}
		c, err := signIn(strings.TrimSpace(body.PersonalKey))
		if err != nil {
			return fail(400, err)
		}
		return jsonResponse(200, map[string]string{"email": c.AccountEmail})
	case "POST /lanes":
		var body struct {
			Add     []string             `json:"add"`
			Remove  []string             `json:"remove"`
			Allowed map[string]groupList `json:"allowed_groups"`
		}
		if json.Unmarshal(req.Body, &body) != nil {
			return jsonResponse(400, map[string]string{"error": "want {add:[], remove:[]}"})
		}
		results := map[string]string{}
		for _, m := range body.Remove {
			if err := removeLane(m); err != nil {
				results[m] = err.Error()
			} else {
				results[m] = "removed"
			}
		}
		for _, m := range body.Add {
			if l, err := addLane(m, body.Allowed[m]); err != nil {
				results[m] = err.Error()
			} else {
				results[m] = "on group " + itoa(l.GroupID) + " " + l.GroupName
			}
		}
		return jsonResponse(200, results)
	case "POST /move":
		var body struct {
			Model string `json:"model"`
			Group int64  `json:"group_id"`
		}
		if json.Unmarshal(req.Body, &body) != nil || body.Model == "" {
			return jsonResponse(400, map[string]string{"error": "want {model, group_id}"})
		}
		if body.Group == 0 {
			// "Move to best": the cheapest usable group at the cache rates
			// measured so far, which may be where the lane already is.
			ds, err := runMonitor(false)
			if err != nil {
				return fail(502, err)
			}
			for _, d := range ds {
				if d.Model != body.Model {
					continue
				}
				if !d.Usable && d.Best == 0 {
					return jsonResponse(409, map[string]string{"error": d.Reason})
				}
				if d.Best == 0 || (d.Usable && d.CurrentCost > 0 && d.BestCost >= d.CurrentCost) {
					return jsonResponse(200, map[string]any{"model": d.Model, "group_id": d.Group, "moved": false, "reason": "already on the cheapest usable group"})
				}
				body.Group = d.Best
			}
			if body.Group == 0 {
				return jsonResponse(404, map[string]string{"error": "no lane for " + body.Model})
			}
		}
		lane, err := moveLane(body.Model, body.Group, "moved from the Kedaya page", false)
		if _, needsSync := err.(priceSyncRequired); needsSync {
			return fail(409, err)
		}
		if err != nil {
			return fail(400, err)
		}
		refreshModelBindings(lane.Model)
		return jsonResponse(200, map[string]any{"model": lane.Model, "group_id": lane.GroupID, "moved": true, "published": laneModel(lane, getConfig().Naming)})
	case "POST /monitor":
		var body struct {
			Apply bool `json:"apply"`
		}
		_ = json.Unmarshal(req.Body, &body)
		ds, err := runMonitor(body.Apply)
		if err != nil {
			return fail(502, err)
		}
		return jsonResponse(200, ds)
	case "POST /prices/synced":
		var body struct {
			Models map[string]string `json:"models"`
		}
		if json.Unmarshal(req.Body, &body) != nil {
			return jsonResponse(400, map[string]string{"error": "want {models:{id:fingerprint}}"})
		}
		err := updateState(func(s *pluginState) {
			s.PricesSynced = time.Now().UTC()
			for k, v := range body.Models {
				s.PricedModels[k] = v
			}
		})
		if err != nil {
			return fail(500, err)
		}
		if a, _, ok := currentAccount(); ok && autoMoveEffective(getConfig()) {
			cat, err := readCatalog(a, false)
			if err != nil {
				return fail(502, err)
			}
			if err := refreshBindings(cat); err != nil {
				return fail(502, err)
			}
		}
		return jsonResponse(200, map[string]bool{"ok": true})
	}
	return jsonResponse(404, map[string]string{"error": "not found"})
}

type laneView struct {
	SessionRouting   bool      `json:"session_routing"`
	Sessions         int       `json:"sessions"`
	RecommendedGroup int64     `json:"recommended_group"`
	RoutingError     string    `json:"routing_error,omitempty"`
	Model            string    `json:"model"`
	Published        string    `json:"published"`
	KeyID            int64     `json:"key_id"`
	GroupID          int64     `json:"group_id"`
	AllowedGroups    groupList `json:"allowed_groups,omitempty"`
	GroupName        string    `json:"group_name"`
	Rate             float64   `json:"rate"`
	Health           string    `json:"health"`
	GroupCache       float64   `json:"group_cache_rate"`
	BoundAt          string    `json:"bound_at"`
	PriceSynced      bool      `json:"price_synced"`
}

func stateView() map[string]any {
	cfg := getConfig()
	out := map[string]any{"signed_in": false, "naming": cfg.Naming, "fx_cny_per_usd": cfg.FXCNYPerUSD, "auto_move": autoMoveEffective(cfg)}
	a, acct, ok := currentAccount()
	if !ok {
		return out
	}
	out["signed_in"], out["email"] = true, acct.AccountEmail
	if m, err := a.me(); err == nil {
		out["balance_cny"] = m.Balance
	}
	st := loadState()
	cat, _ := readCatalog(a, false)
	lanes := []laneView{}
	for _, l := range allLanes() {
		published := laneModel(l, cfg.Naming)
		v := laneView{Model: l.Model, AllowedGroups: l.AllowedGroups, Published: published, KeyID: l.KeyID, GroupID: l.GroupID, GroupName: l.GroupName, BoundAt: l.BoundAt.Format(time.RFC3339)}
		if g, ok := cat.Groups[l.GroupID]; ok {
			v.Rate = g.RateMultiplier
		}
		v.Health, v.GroupCache = cat.Health[l.GroupID].Health.Overall, cat.cacheRate(l.GroupID)
		if g, m, ok := cat.model(l.GroupID, l.Model); ok {
			if p, err := priceFor(g, m, published, cfg.FXCNYPerUSD); err == nil {
				v.PriceSynced = st.PricedModels[published] == p.Fingerprint
			}
		}
		v.SessionRouting, v.Sessions, v.RecommendedGroup, v.RoutingError = routingDetails(l, nil, time.Now())
		lanes = append(lanes, v)
	}
	out["lanes"], out["moves"], out["prices_synced"] = lanes, st.Moves, st.PricesSynced
	lastMonitor.Lock()
	out["monitor_at"], out["decisions"] = lastMonitor.at, lastMonitor.decisions
	lastMonitor.Unlock()
	return out
}

func catalogView() pluginapi.ManagementResponse {
	a, _, ok := currentAccount()
	if !ok {
		return jsonResponse(401, map[string]string{"error": "not signed in"})
	}
	cat, err := readCatalog(a, false)
	if err != nil {
		return fail(502, err)
	}
	type option struct {
		Model   string  `json:"model"`
		Group   int64   `json:"group_id"`
		Name    string  `json:"group_name"`
		Rate    float64 `json:"rate"`
		Cache   float64 `json:"cache_rate"`
		Cost    float64 `json:"cost_per_typical_request"`
		Groups  int     `json:"usable_groups"`
		Context int64   `json:"context_window,omitempty"`
		Output  int64   `json:"max_output_tokens,omitempty"`
	}
	var out []option
	for _, name := range cat.modelNames() {
		cands := cat.candidates(name)
		if len(cands) == 0 {
			continue
		}
		b := cands[0]
		lane, _ := laneFor(name)
		info := cat.modelInfo(stablePrefix+name, lane.AllowedGroups)
		out = append(out, option{Model: name, Context: info.ContextLength, Output: info.MaxCompletionTokens, Group: b.Group.ID, Name: b.Group.Name, Rate: b.Group.RateMultiplier, Cache: b.CacheRate, Cost: b.Cost, Groups: len(cands)})
	}
	return jsonResponse(200, out)
}

// pricesView is what the page writes into OMC: one custom price per published
// model id. Routed naming also prices every other usable group of each lane's
// model, so a later move lands on a name OMC already prices once it is known.
func pricesView() pluginapi.ManagementResponse {
	a, _, ok := currentAccount()
	if !ok {
		return jsonResponse(401, map[string]string{"error": "not signed in"})
	}
	cat, err := readCatalog(a, true)
	if err != nil {
		return fail(502, err)
	}
	cfg := getConfig()
	out := []omcPrice{}
	for _, l := range allLanes() {
		for _, id := range cat.publishedModels(l, cfg.Naming) {
			name, group := upstreamModel(id)
			if group == 0 {
				group = l.GroupID
			}
			g, m, ok := cat.model(group, name)
			if !ok {
				continue
			}
			p, err := priceFor(g, m, id, cfg.FXCNYPerUSD)
			if err != nil {
				return fail(500, err)
			}
			out = append(out, p)
		}
	}
	return jsonResponse(200, map[string]any{"fx_cny_per_usd": cfg.FXCNYPerUSD, "naming": cfg.Naming, "prices": out})
}
