package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type accountTransport func(*http.Request) (*http.Response, error)

func (f accountTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBindingLifecycle(t *testing.T) {
	l, cat, st := sessionFixture(t)
	oldDir, oldAccount, oldCat := registry.authDir, registry.account, catalogCache.value
	client, writer := apiClient, writeAuth
	t.Cleanup(func() {
		registry.authDir, registry.account, catalogCache.value = oldDir, oldAccount, oldCat
		apiClient, writeAuth = client, writer
	})
	setAuthDir(t.TempDir())
	remember(credential{Type: provider, Kind: "account", PersonalKey: "uak_demo"})
	catalogCache.value = cat
	l.Bindings = nil
	remember(l)
	forgetSessions(l.Model)
	if err := updateState(func(s *pluginState) { *s = st }); err != nil {
		t.Fatal(err)
	}
	fail := true
	var saved json.RawMessage
	writeAuth = func(name string, raw json.RawMessage) error {
		if fail {
			return errors.New("disk full")
		}
		if name == l.fileName() {
			saved = raw
		}
		return nil
	}
	keys := map[string]int64{"/api/v1/keys/1": 10}
	creates := 0
	apiClient = &http.Client{Transport: accountTransport(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		body := "{}"
		switch r.Method {
		case "GET":
			if keys[path] == 0 {
				t.Fatalf("unexpected GET %s", path)
			}
			body = fmt.Sprintf(`{"data":{"group_id":%d}}`, keys[path])
		case "POST":
			var newKey apiKey
			if err := json.NewDecoder(r.Body).Decode(&newKey); err != nil || newKey.GroupID != 53 {
				t.Fatalf("unexpected creation: %v", err)
			}
			creates++
			keys["/api/v1/keys/2"] = 53
			body = `{"data":{"id":2,"key":"sk-new","group_id":53}}`
		case "DELETE":
			delete(keys, path)
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if err := provision(l.Model, cat); err == nil || len(keys) != 1 {
		t.Fatalf("rollback: %v, %d keys", err, len(keys))
	}
	fail = false
	for range 2 {
		if err := provision(l.Model, cat); err != nil {
			t.Fatal(err)
		}
	}
	active, err := readCredential(saved)
	if err != nil || active.keyFor(53).ID != 2 || creates != 2 {
		t.Fatalf("retry: %v, %d creates", err, creates)
	}
	if _, ready := sessionKey(active, 53, time.Now()); !ready {
		t.Fatal("new binding unavailable")
	}
	updated, moved, err := setGroups(groupChange{Model: l.Model, From: 10, To: 53, Allowed: groupList{53}})
	if err != nil || !moved || updated.KeyID != 2 || creates != 2 {
		t.Fatalf("promotion: %v", err)
	}
	if err := provision(l.Model, cat); err != nil || len(keys) != 1 || keys["/api/v1/keys/2"] != 53 {
		t.Fatalf("exclusion cleanup: %v", err)
	}
	if err := removeLane(l.Model); err != nil || len(keys) != 0 {
		t.Fatalf("remove: %v, %d keys left", err, len(keys))
	}
}
