package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestKedayaCapabilityRegistration(t *testing.T) {
	m := haiku()
	m.Name = "deepseek-v4.1-flash-1214"
	m.ContextWindow, m.MaxOutputTokens = 1_000_000, 384_000
	small := m
	small.ContextWindow, small.MaxOutputTokens = 128_000, 16_384
	cat := catalog{ReadAt: time.Now(), Groups: map[int64]plazaGroup{99: group(99, 1, m), 42: group(42, 1, small)}, Health: map[int64]groupHealth{42: health("down", 0)}}
	oldCat, oldAccount := catalogCache.value, registry.account
	t.Cleanup(func() {
		forgetLane(m.Name)
		catalogCache.value, registry.account = oldCat, oldAccount
	})
	catalogCache.value = cat
	acct := credential{Type: provider, Kind: "account", PersonalKey: "uak_test", Models: []string{m.Name}}
	lane := credential{Type: provider, Kind: "lane", Secret: "sk-test", GroupID: 99, Model: m.Name}
	remember(acct)
	remember(lane)
	check := func(c credential, id string, context, output int64) {
		t.Helper()
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		res, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: raw})
		if err != nil {
			t.Fatal(err)
		}
		for _, info := range res.Models {
			if info.ID != id {
				continue
			}
			if info.ContextLength != context || info.InputTokenLimit != context || info.MaxCompletionTokens != output || info.OutputTokenLimit != output {
				t.Fatalf("%s: %+v", id, info)
			}
			return
		}
		t.Fatalf("missing %s", id)
	}
	check(lane, "kd-99/"+m.Name, 1_000_000, 384_000)
	check(lane, "kd-42/"+m.Name, 128_000, 16_384)
	check(acct, stablePrefix+m.Name, 128_000, 16_384)
	lane.AllowedGroups = groupList{99}
	remember(lane)
	check(acct, stablePrefix+m.Name, 1_000_000, 384_000)
	rawLane, err := json.Marshal(lane)
	if err != nil {
		t.Fatal(err)
	}
	res, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: rawLane})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Models) != 1 || res.Models[0].ID != "kd-99/"+m.Name {
		t.Fatalf("restricted lane published %+v, want only kd-99", res.Models)
	}
	m.MaxOutputTokens = 0
	cat.Groups[99] = group(99, 1, m)
	check(acct, stablePrefix+m.Name, 1_000_000, 0)
}
