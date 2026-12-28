package main

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

// A missing list follows the whole catalog, including future groups. A saved
// selection is closed even when every selected group disappears.
type groupList []int64

func (ids groupList) allows(id int64) bool {
	return ids == nil || slices.Contains(ids, id)
}

func (ids groupList) validate(cat catalog, model string, previous groupList) error {
	if ids != nil && len(ids) == 0 {
		return errors.New("select at least one group")
	}
	for i, id := range ids {
		if id <= 0 || slices.Contains(ids[:i], id) {
			return fmt.Errorf("invalid or duplicate group %d", id)
		}
		g, m, ok := cat.model(id, model)
		if (!ok || !billable(g, m)) && !slices.Contains(previous, id) {
			return fmt.Errorf("group %d is unavailable for %s", id, model)
		}
	}
	return nil
}

func (ids groupList) best(cat catalog, model string) (plazaGroup, error) {
	for _, c := range cat.candidates(model) {
		if ids.allows(c.Group.ID) {
			return c.Group, nil
		}
	}
	return plazaGroup{}, fmt.Errorf("no usable allowed group serves %s", model)
}

type groupChange struct {
	Model   string    `json:"model"`
	All     bool      `json:"all"`
	Allowed groupList `json:"allowed_groups"`
	From    int64     `json:"from_group"`
	To      int64     `json:"to_group"`
}

func setGroups(change groupChange) (credential, bool, error) {
	model, ids := change.Model, change.Allowed
	laneMu.Lock()
	defer laneMu.Unlock()
	lane, ok := laneFor(model)
	if !ok {
		return credential{}, false, fmt.Errorf("no lane for %s", model)
	}
	if change.From != lane.GroupID {
		return credential{}, false, errors.New("current group changed; reload the page and review the selection")
	}
	a, _, ok := currentAccount()
	if !ok {
		return credential{}, false, errors.New("not signed in")
	}
	cat, err := readCatalog(a, false)
	if err != nil {
		return credential{}, false, err
	}
	if err := ids.validate(cat, model, lane.AllowedGroups); err != nil {
		return credential{}, false, err
	}
	target := lane.GroupID
	if !ids.allows(target) {
		best, err := ids.best(cat, model)
		if err != nil {
			return credential{}, false, err
		}
		target = best.ID
	}
	if change.To != target {
		return credential{}, false, errors.New("destination changed; reopen the group picker to review it")
	}
	oldAllowed := lane.AllowedGroups
	lane.AllowedGroups = ids
	if target == lane.GroupID {
		return lane, false, saveCredential(lane)
	}
	moved, err := rebindLocked(a, cat, lane, target, "changed allowed groups", false)
	if _, needsSync := err.(priceSyncRequired); needsSync && !oldAllowed.allows(target) {
		return credential{}, false, fmt.Errorf("group %d is not published in OMC yet; keep group %d checked while adding group %d, click Sync prices to OMC, then remove group %d", target, lane.GroupID, target, lane.GroupID)
	}
	return moved, err == nil, err
}

type groupOption struct {
	*Forecast
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Rate        float64 `json:"rate"`
	Cache       float64 `json:"cache_rate"`
	Cost        float64 `json:"cost_per_typical_request"`
	Health      string  `json:"health"`
	Usable      bool    `json:"usable"`
}

func (cat catalog) groupOptions(model string) []groupOption {
	out := []groupOption{}
	for _, id := range cat.billableGroups(model) {
		g, m, _ := cat.model(id, model)
		hit := cat.cacheRate(id)
		out = append(out, groupOption{ID: id, Name: g.Name, Description: g.Description,
			Rate: g.RateMultiplier, Cache: hit, Cost: expectedCostAt(g, m, hit, cat.at()),
			Health: cat.Health[id].Health.Overall, Usable: cat.usable(g, m)})
	}
	slices.SortStableFunc(out, func(a, b groupOption) int {
		if a.Usable == b.Usable {
			return cmp.Compare(a.Cost, b.Cost)
		}
		if a.Usable {
			return -1
		}
		return 1
	})
	return out
}
