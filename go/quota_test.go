package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestQuotaFetchSpentTodayUsesUsageStats(t *testing.T) {
	oldAccount, oldCat, oldClient := registry.account, catalogCache.value, apiClient
	t.Cleanup(func() {
		registry.account, catalogCache.value, apiClient = oldAccount, oldCat, oldClient
	})
	remember(credential{Type: provider, Kind: "account", PersonalKey: "uak_demo"})
	catalogCache.Lock()
	catalogCache.value = catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{
		99: {ID: 99, Name: "DeepSeek 官key", RateMultiplier: 0.3},
	}}
	catalogCache.Unlock()

	loc, _ := time.LoadLocation(kedayaZone)
	today := time.Now().In(loc).Format("2006-01-02")
	statsCalled := false
	apiClient = &http.Client{Transport: accountTransport(func(r *http.Request) (*http.Response, error) {
		body := "{}"
		switch r.URL.Path {
		case "/api/v1/keys/79483":
			body = `{"code":0,"data":{"id":79483,"group_id":99,"usage_1d":0}}`
		case "/api/v1/usage/stats":
			statsCalled = true
			q := r.URL.Query()
			if q.Get("api_key_id") != "79483" || q.Get("start_date") != today || q.Get("end_date") != today {
				t.Fatalf("usage stats query = %s", r.URL.RawQuery)
			}
			body = `{"code":0,"data":{"total_cost":0.93140572,"total_actual_cost":0.27942169}}`
		default:
			t.Fatalf("unexpected GET %s", r.URL.String())
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	raw, _ := json.Marshal(credential{
		Type: provider, Kind: "lane", Secret: "sk-" + "test", Model: "deepseek-v4.1-flash-1214",
		GroupID: 99, KeyID: 79483, GroupName: "DeepSeek 官key",
	})
	res, err := quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: raw})
	if err != nil {
		t.Fatal(err)
	}
	if !statsCalled {
		t.Fatal("quota fetch never asked Kedaya usage stats")
	}
	metrics := map[string]pluginapi.QuotaMetric{}
	for _, m := range res.Summary {
		metrics[m.Key] = m
	}
	if got := metrics["spent_today_cny"].Value; got != 0.27942169 {
		t.Fatalf("spent today = %v, want 0.27942169 (actual cost, not total)", got)
	}
	if got := metrics["rate_multiplier"].Value; got != 0.3 {
		t.Fatalf("group rate = %v, want 0.3", got)
	}
	if res.Subscription == nil || res.Subscription.Plan != "group DeepSeek 官key (0.3x)" {
		t.Fatalf("subscription = %+v", res.Subscription)
	}
}

func TestSpentOnUsesKedayaCalendarDay(t *testing.T) {
	oldClient := apiClient
	t.Cleanup(func() { apiClient = oldClient })
	var gotQuery string
	apiClient = &http.Client{Transport: accountTransport(func(r *http.Request) (*http.Response, error) {
		gotQuery = r.URL.RawQuery
		if r.URL.Path != "/api/v1/usage/stats" {
			t.Fatalf("unexpected GET %s", r.URL.String())
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"total_actual_cost":1.25}}`))}, nil
	})}
	// 17:30 UTC on Dec 14 is 01:30 on Dec 15 in Shanghai.
	spent, err := (account{key: "uak_demo"}).spentOn(79483, time.Date(2026, 12, 14, 17, 30, 0, 0, time.UTC))
	if err != nil || spent != 1.25 {
		t.Fatalf("spent = %v, err = %v", spent, err)
	}
	if want := "api_key_id=79483&end_date=2026-12-15&start_date=2026-12-15"; gotQuery != want {
		t.Fatalf("query = %q, want %q", gotQuery, want)
	}
}
