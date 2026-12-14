package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func sessionFixture(t *testing.T) (credential, catalog, pluginState) {
	t.Helper()
	m := haiku()
	l := credential{Type: provider, Kind: "lane", Model: m.Name, GroupID: 10, KeyID: 1, Secret: "sk-first", Bindings: map[int64]binding{53: {2, "sk-second"}}}
	cat := catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{10: group(10, .5, m), 53: group(53, .8, m)}, Health: map[int64]groupHealth{10: health("healthy", .6), 53: health("healthy", .95)}}
	st := pluginState{PricedModels: map[string]string{}}
	for id, g := range cat.Groups {
		name := groupModel(id, m.Name)
		p, err := priceFor(g, m, name, 7.1)
		if err != nil {
			t.Fatal(err)
		}
		st.PricedModels[name] = p.Fingerprint
	}
	remember(l)
	t.Cleanup(func() { forgetLane(l.Model) })
	publishRoutes(l, cat, nil, "")
	return l, cat, st
}
func TestForecastBreakEven(t *testing.T) {
	l, c, _ := sessionFixture(t)
	for _, check := range []struct {
		turns int
		a, b  float64
	}{{1, .04125, .066}, {4, .10290, .10668}, {5, .12345, .12024}, {10, .2262, .18804}} {
		w := workload{turns: float64(check.turns)}
		cost := func(id int64) float64 {
			g, m, _ := c.model(id, l.Model)
			return forecast(g, m, c.cacheRate(id), nil, w, defaults(), time.Now()).SessionCost
		}
		a, b := cost(10), cost(53)
		near(t, "A", a, check.a)
		near(t, "B", b, check.b)
		t.Logf("%d turns: A %.5f B %.5f", check.turns, a, b)
	}
}
func TestRouteThroughExecutorAndFailover(t *testing.T) {
	l, cat, st := sessionFixture(t)
	raw, _ := json.Marshal(l)
	check := func(session string, want int64) {
		t.Helper()
		r := routeModel(pluginapi.ModelRouteRequest{RequestedModel: stablePrefix + l.Model, Metadata: map[string]any{"execution_session_id": session}})
		if r.TargetModel != groupModel(want, l.Model) {
			t.Fatalf("%s: got %s want %d", session, r.TargetModel, want)
		}
		p, e := prepare(context.Background(), pluginapi.ExecutorRequest{StorageJSON: raw, Model: r.TargetModel, Format: "claude", Payload: []byte(`{}`)})
		if e != nil || p.lane.GroupID != want || p.http.Header.Get("X-Api-Key") != l.keyFor(want).Secret {
			t.Fatalf("mismatched key on %s: %v", session, e)
		}
		t.Logf("session %s -> %s, key %d", session, r.TargetModel, p.lane.KeyID)
	}
	check("one", 53)
	cat.Health = map[int64]groupHealth{10: health("healthy", .99), 53: health("healthy", .2)}
	publishRoutes(l, cat, nil, "")
	check("two", 10)
	check("one", 53)
	cat.Health = map[int64]groupHealth{10: health("healthy", .99), 53: health("down", .2)}
	publishRoutes(l, cat, nil, "")
	check("one", 10)
	// A stale OMC price must not strand running sessions or stop new ones.
	delete(st.PricedModels, groupModel(10, l.Model))
	publishRoutes(l, cat, nil, "")
	check("one", 10)
	if _, ok := sessionKey(l, 10, time.Now()); !ok {
		t.Fatal("stale price killed a ready group")
	}
	if chooseSession(l, pluginapi.ModelRouteRequest{}, time.Now()) != 10 {
		t.Fatal("stale price stopped routing new sessions")
	}
}
func TestSessionExpiryAndConcurrency(t *testing.T) {
	l, c, _ := sessionFixture(t)
	now := time.Now()
	req := pluginapi.ModelRouteRequest{Headers: http.Header{"X-Session-Id": {"session-one"}}}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if chooseSession(l, req, now) != 53 {
				t.Error("pin diverged")
			}
		})
	}
	wg.Wait()
	if _, count, _, _ := routingDetails(l, nil, now); count != 1 {
		t.Fatalf("%d pins", count)
	}
	c.Health = map[int64]groupHealth{10: health("healthy", .98), 53: health("healthy", .1)}
	publishRoutes(l, c, nil, "")
	if chooseSession(l, req, now.Add(31*time.Minute)) != 10 {
		t.Fatal("expired pin survived")
	}
	l.AllowedGroups = groupList{53}
	if chooseSession(l, req, now.Add(32*time.Minute)) != 53 {
		t.Fatal("excluded group kept its pin")
	}
}
func TestUsageEvidence(t *testing.T) {
	var meter streamMeter
	for _, chunk := range []string{`data: {"message":{"usage":{"input_tokens":100,"cache_creation_input_tokens":100,"cache_read_input_tokens":8`, "00}}}\r\n\r\n", "data: {\"usage\":{\"output_tokens\":80}}\n\n"} {
		meter.feed([]byte(chunk))
	}
	if meter.usage != (tokenUsage{1000, 800, 80}) {
		t.Fatalf("stream usage %+v", meter.usage)
	}
	for _, raw := range []string{`{"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":800},"completion_tokens":80}}`, `{"response":{"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":800},"output_tokens":80}}}`, `{"usageMetadata":{"promptTokenCount":1000,"cachedContentTokenCount":800,"candidatesTokenCount":80}}`} {
		var u tokenUsage
		u.parse([]byte(raw))
		if u != meter.usage {
			t.Fatalf("usage %+v", u)
		}
	}
	now := time.Now()
	var stats cacheStats
	for range 20 {
		stats.observe(50, 100, now)
	}
	hit, _ := stats.estimate(.90, 20, now)
	near(t, "weighted hit", hit, .70)
	hit, _ = stats.estimate(.90, 20, now.Add(24*time.Hour))
	near(t, "expiry", hit, .90)
}
func TestRestoredSessionRoutes(t *testing.T) {
	l, cat, st := sessionFixture(t)
	forgetSessions(l.Model)
	oldDir, oldAccount, oldCat := registry.authDir, registry.account, catalogCache.value
	t.Cleanup(func() { registry.authDir, registry.account, catalogCache.value = oldDir, oldAccount, oldCat })
	setAuthDir(t.TempDir())
	remember(credential{Kind: "account", Type: provider, PersonalKey: "uak_test"})
	catalogCache.value = cat
	if err := updateState(func(s *pluginState) { *s = st }); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(l)
	parsed, err := readCredential(raw)
	if err != nil {
		t.Fatal(err)
	}
	restoreRoutes(parsed)
	if id := chooseSession(parsed, pluginapi.ModelRouteRequest{}, time.Now()); id != 53 {
		t.Fatalf("restored group %d", id)
	}
}
