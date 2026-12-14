package main

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"strings"
	"time"
)

// Each lane owns one CPA auth file. Extra keys never become independent CPA
// auth records, so CPA can't load-balance a request onto the wrong group.
type binding struct {
	ID     int64  `json:"key_id"`
	Secret string `json:"secret"`
}

func (l credential) keyFor(id int64) binding {
	if id == l.GroupID {
		return binding{l.KeyID, l.Secret}
	}
	return l.Bindings[id]
}

func (l credential) cloneBindings() map[int64]binding {
	b := maps.Clone(l.Bindings)
	if b == nil {
		b = make(map[int64]binding)
	}
	return b
}

func createBinding(a account, model string, id int64) (binding, error) {
	k, err := a.createKey("omc "+model+" g"+itoa(id), id)
	if err != nil {
		return binding{}, err
	}
	if k.ID <= 0 || (k.GroupID != 0 && k.GroupID != id) {
		if k.ID > 0 {
			_ = a.deleteKey(k.ID)
		}
		return binding{}, fmt.Errorf("Kedaya did not confirm key for group %d", id)
	}
	return binding{k.ID, k.Key}, nil
}

func deleteBinding(a account, id int64) error {
	err := a.deleteKey(id)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.Status == 404 {
		return nil
	}
	return err
}

// A manual change promotes a binding instead of rebinding a key underneath
// running sessions. The previous default stays available for warm sessions.
func promote(a account, l credential, g plazaGroup) (credential, error) {
	next := l.keyFor(g.ID)
	created := next.ID == 0
	if created {
		var err error
		next, err = createBinding(a, l.Model, g.ID)
		if err != nil {
			return credential{}, err
		}
	}
	l.Bindings = l.cloneBindings()
	l.Bindings[l.GroupID] = binding{l.KeyID, l.Secret}
	delete(l.Bindings, g.ID)
	l.KeyID, l.Secret, l.GroupID, l.GroupName, l.Platform, l.BoundAt = next.ID, next.Secret, g.ID, g.Name, g.Platform, time.Now().UTC()
	if err := saveCredential(l); err != nil {
		if created {
			err = errors.Join(err, deleteBinding(a, next.ID))
		}
		return credential{}, err
	}
	return l, nil
}

// Called only from management and monitor paths. Publish each new key to CPA
// before creating another, so a partial failure can be retried independently.
func provision(model string, cat catalog) error {
	laneMu.Lock()
	defer laneMu.Unlock()
	l, ok := laneFor(model)
	if !ok {
		return nil
	}
	a, _, ok := currentAccount()
	if !ok {
		return errors.New("not signed in")
	}
	cfg := getConfig()
	st := loadState()
	var problems []string
	invalid := map[int64]bool{}
	if autoMoveEffective(cfg) {
		k, err := a.getKey(l.KeyID)
		if err != nil || k.GroupID != l.GroupID || k.Status == "disabled" {
			invalid[l.GroupID] = true
			problems = append(problems, "cannot verify default group "+itoa(l.GroupID))
		}
	}
	for id, b := range l.Bindings {
		if !l.AllowedGroups.allows(id) {
			if err := deleteBinding(a, b.ID); err != nil {
				problems = append(problems, "cannot retire group "+itoa(id))
				continue
			}
			l.Bindings = l.cloneBindings()
			delete(l.Bindings, id)
			if err := saveCredential(l); err != nil {
				return err
			}
			continue
		}
		if !autoMoveEffective(cfg) {
			continue
		}
		k, err := a.getKey(b.ID)
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Status == 404 {
			l.Bindings = l.cloneBindings()
			delete(l.Bindings, id)
			if err := saveCredential(l); err != nil {
				return err
			}
			continue
		}
		if err != nil || k.GroupID != id || k.Status == "disabled" {
			invalid[id] = true
			problems = append(problems, "cannot verify binding for group "+itoa(id))
		}
	}
	if autoMoveEffective(cfg) {
		defer func() { publishRoutes(l, cat, cfg, st, invalid, strings.Join(problems, ", ")) }()
		for _, c := range cat.candidates(model) {
			id := c.Group.ID
			if !l.AllowedGroups.allows(id) || l.keyFor(id).ID != 0 || movePriceGap(cat, l, id, cfg, st) != "" {
				continue
			}
			key, err := createBinding(a, model, id)
			if err != nil {
				problems = append(problems, "cannot provision group "+itoa(id))
				continue
			}
			l.Bindings = l.cloneBindings()
			l.Bindings[id] = key
			if err := saveCredential(l); err != nil {
				delete(l.Bindings, id)
				problems = append(problems, "cannot save group "+itoa(id))
				return errors.Join(err, deleteBinding(a, key.ID))
			}
		}
	}
	return nil
}

// During CPA model discovery, restore saved routes without creating keys or
// saving auth from inside a host callback. Either auth file can load first.
func restoreRoutes(l credential) {
	cfg := getConfig()
	if !autoMoveEffective(cfg) {
		return
	}
	routing.Lock()
	exists := routing.models[l.Model] != nil
	routing.Unlock()
	if exists {
		return
	}
	a, _, ok := currentAccount()
	if !ok {
		return
	}
	st := loadState()
	if len(st.PricedModels) == 0 {
		return
	}
	cat, err := readCatalog(a, false)
	if err != nil {
		return
	}
	publishRoutes(l, cat, cfg, st, nil, "")
}

func refreshModelBindings(model string) {
	a, _, ok := currentAccount()
	if !ok {
		return
	}
	cat, err := readCatalog(a, false)
	if err == nil {
		err = provision(model, cat)
	}
	if err != nil {
		log.Printf("kedaya: refresh %s: %v", model, err)
	}
}

func refreshBindings(cat catalog) error {
	var errs []error
	for _, l := range allLanes() {
		if err := provision(l.Model, cat); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", l.Model, err))
		}
	}
	return errors.Join(errs...)
}
