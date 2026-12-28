package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestAllowedGroups(t *testing.T) {
	m := haiku()
	cat := catalog{Groups: map[int64]plazaGroup{10: group(10, .05, m), 53: group(53, .8, m), 73: group(73, 1, m)}, Health: map[int64]groupHealth{}}
	ids := groupList{53, 73}
	best, err := ids.best(cat, m.Name)
	if err != nil || best.ID != 53 {
		t.Fatalf("initial choice %d: %v", best.ID, err)
	}
	for _, bad := range []groupList{{}, {10, 10}, {-1}, {999}} {
		if bad.validate(cat, m.Name, nil) == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	lane := credential{Type: provider, Kind: "lane", Model: m.Name, Secret: "sk-test", GroupID: 53, AllowedGroups: ids}
	raw, err := json.Marshal(lane)
	if err != nil {
		t.Fatal(err)
	}
	lane, err = readCredential(raw)
	if err != nil {
		t.Fatal(err)
	}
	decisionFor := func() decision { return decide(lane, cat, observation{}, nil, defaults(), time.Now()) }
	cat.Groups[99] = group(99, .01, m)
	if d := decisionFor(); d.Move || d.Best != 73 {
		t.Fatalf("excluded groups entered ranking: %+v", d)
	}
	cat.Health[53] = health("critical", .9)
	if d := decisionFor(); !d.Move || d.Best != 73 {
		t.Fatalf("evacuation: %+v", d)
	}
	lane.AllowedGroups = groupList{53}
	if d := decisionFor(); d.Move || d.Best != 0 || d.Usable {
		t.Fatalf("pin failed: %+v", d)
	}
	if _, err := lane.AllowedGroups.best(cat, m.Name); err == nil {
		t.Fatal("fell back outside the pin")
	}
	if _, err := rebindLocked(account{}, cat, lane, 10, "manual", false); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("explicit move: %v", err)
	}
	delete(cat.Health, 53)
	lane.GroupID = 10
	if d := decisionFor(); !d.Move || d.Best != 53 || d.Usable {
		t.Fatalf("external move: %+v", d)
	}
	lane.AllowedGroups = nil
	if d := decisionFor(); d.Best != 99 {
		t.Fatalf("reset did not restore new groups: %+v", d)
	}
}

func TestGroupChangeRejectsStalePreview(t *testing.T) {
	m := haiku()
	oldCatalog, oldAccount := catalogCache.value, registry.account
	t.Cleanup(func() {
		catalogCache.value, registry.account = oldCatalog, oldAccount
		forgetLane(m.Name)
	})
	catalogCache.value = catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{
		10: group(10, .05, m), 53: group(53, .8, m), 73: group(73, .6, m),
	}}
	remember(credential{Kind: "account"})
	remember(credential{Kind: "lane", Model: m.Name, GroupID: 10})
	for _, tc := range []struct {
		from, to int64
		reason   string
	}{
		{53, 73, "current group changed"},
		{10, 53, "destination changed"},
	} {
		_, moved, err := setGroups(groupChange{Model: m.Name, From: tc.from, To: tc.to, Allowed: groupList{53, 73}})
		if moved || err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("stale preview: %v", err)
		}
		if l, _ := laneFor(m.Name); l.GroupID != 10 || l.AllowedGroups != nil {
			t.Fatal("stale edit changed the lane")
		}
	}
}

func TestExcludedBindingStopsExecution(t *testing.T) {
	lane := credential{Type: provider, Kind: "lane", Model: "demo", Secret: "sk-test", GroupID: 10, KeyID: 7}
	stale, _ := json.Marshal(lane)
	lane.AllowedGroups = groupList{53}
	remember(lane)
	defer forgetLane(lane.Model)
	if route := routeModel(pluginapi.ModelRouteRequest{RequestedModel: "kedaya/demo"}); route.Handled {
		t.Fatalf("routed to excluded group: %+v", route)
	}
	for _, model := range []string{"kedaya/demo", "kd-10/demo"} {
		_, err := prepare(context.Background(), pluginapi.ExecutorRequest{Model: model, StorageJSON: stale})
		if err == nil || !strings.Contains(err.Error(), "outside its allowed groups") {
			t.Fatalf("%s: %v", model, err)
		}
	}
}

func TestPublishedModelsRespectAllowedGroups(t *testing.T) {
	m := haiku()
	cat := catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{
		10:  group(10, .05, m),
		53:  group(53, .8, m),
		97:  group(97, .9, m),
		106: group(106, 1.0, m),
		127: group(127, 1.2, m),
		301: group(301, 1.5, m),
	}}
	oldCat, oldAccount := catalogCache.value, registry.account
	t.Cleanup(func() {
		forgetLane(m.Name)
		catalogCache.value, registry.account = oldCat, oldAccount
	})
	catalogCache.value = cat
	remember(credential{Type: provider, Kind: "account", PersonalKey: "uak_test"})

	modelIDs := func(lane credential) []string {
		t.Helper()
		raw, err := json.Marshal(lane)
		if err != nil {
			t.Fatal(err)
		}
		res, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: raw})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, info := range res.Models {
			out = append(out, info.ID)
		}
		return out
	}

	lane := credential{Type: provider, Kind: "lane", Model: m.Name, Secret: "sk-test", GroupID: 127, AllowedGroups: groupList{127}}
	remember(lane)
	if got := modelIDs(lane); len(got) != 1 || got[0] != "kd-127/"+m.Name {
		t.Fatalf("pinned lane published %v, want only kd-127", got)
	}

	lane.AllowedGroups = groupList{53, 127}
	remember(lane)
	if got := modelIDs(lane); len(got) != 2 || got[0] != "kd-127/"+m.Name || got[1] != "kd-53/"+m.Name {
		t.Fatalf("subset lane published %v, want kd-127 and kd-53", got)
	}

	lane.AllowedGroups = groupList{53}
	remember(lane)
	if got := modelIDs(lane); len(got) != 1 || got[0] != "kd-53/"+m.Name {
		t.Fatalf("excluded current group published %v, want only kd-53", got)
	}

	lane.AllowedGroups = nil
	remember(lane)
	if got := modelIDs(lane); len(got) != 6 || got[0] != "kd-127/"+m.Name {
		t.Fatalf("all-groups lane published %v, want 6 starting with kd-127", got)
	}
}

func TestSetGroupsDisjointUnpricedGuidesTwoStepSync(t *testing.T) {
	m := haiku()
	oldDir, oldCat, oldAccount := registry.authDir, catalogCache.value, registry.account
	t.Cleanup(func() {
		registry.authDir, catalogCache.value, registry.account = oldDir, oldCat, oldAccount
		forgetLane(m.Name)
	})
	setAuthDir(t.TempDir())
	catalogCache.value = catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{
		127: group(127, 1.0, m),
		53:  group(53, .8, m),
	}}
	remember(credential{Type: provider, Kind: "account", PersonalKey: "uak_test"})
	remember(credential{Type: provider, Kind: "lane", Model: m.Name, Secret: "sk-test", GroupID: 127, AllowedGroups: groupList{127}})

	_, moved, err := setGroups(groupChange{Model: m.Name, From: 127, To: 53, Allowed: groupList{53}})
	if moved || err == nil {
		t.Fatalf("expected unpriced disjoint move to fail, got moved=%v err=%v", moved, err)
	}
	if _, needsSync := err.(priceSyncRequired); needsSync {
		t.Fatalf("disjoint unpriced group cannot be synced from dialog; got priceSyncRequired: %v", err)
	}
	if !strings.Contains(err.Error(), "127") || !strings.Contains(err.Error(), "53") {
		t.Fatalf("expected actionable guidance naming both groups, got: %v", err)
	}
}
