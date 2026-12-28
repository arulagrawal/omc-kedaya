package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// provider is the CPA provider key of every credential this plugin writes, and
// the channel OMC records Kedaya traffic under.
const provider = "kedaya"

// stablePrefix names a model the way a client asks for it. Lane models in
// routed naming carry their group instead: kd-<group>/<model>.
const stablePrefix = "kedaya/"

const accountFile = "kedaya-account.json"

// credential is one Kedaya auth file. Kind "account" holds the personal key and
// serves no inference of its own; kind "lane" is one selected model bound to
// one inference key, which is bound to exactly one group at a time.
type credential struct {
	Type string `json:"type"`
	Kind string `json:"kind"`

	// account
	PersonalKey string `json:"personal_key,omitempty"`
	// AccountEmail is not "email": CPA writes its own label metadata under
	// that key back into the file.
	AccountEmail string `json:"account_email,omitempty"`
	// Models are the lanes' Kedaya model names. The account file carries them
	// so it can list the stable names without depending on load order.
	Models    []string  `json:"models,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`

	// lane
	pendingSave   bool              `json:"-"`
	Model         string            `json:"model,omitempty"`
	Secret        string            `json:"secret,omitempty"`
	KeyID         int64             `json:"key_id,omitempty"`
	GroupID       int64             `json:"group_id,omitempty"`
	AllowedGroups groupList         `json:"allowed_groups,omitempty"`
	Bindings      map[int64]binding `json:"group_keys,omitempty"`
	GroupName     string            `json:"group_name,omitempty"`
	Platform      string            `json:"platform,omitempty"`
	BoundAt       time.Time         `json:"bound_at,omitempty"`
}

func (c credential) fileName() string {
	if c.Kind == "account" {
		return accountFile
	}
	return "kedaya-lane-" + slug(c.Model) + ".json"
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9._-]+`)

// credentialKeys are the JSON fields the plugin owns in an auth file.
var credentialKeys = func() []string {
	var out []string
	t := reflect.TypeOf(credential{})
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}()

func slug(s string) string {
	return strings.Trim(slugUnsafe.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func readCredential(raw []byte) (credential, error) {
	var c credential
	if json.Unmarshal(raw, &c) != nil || c.Type != provider {
		return c, errors.New("not a kedaya credential")
	}
	switch c.Kind {
	case "account":
		if !strings.HasPrefix(c.PersonalKey, "uak_") {
			return c, errors.New("kedaya account credential has no personal key")
		}
	case "lane":
		if !strings.HasPrefix(c.Secret, "sk-") || c.Model == "" || c.GroupID == 0 || (c.AllowedGroups != nil && len(c.AllowedGroups) == 0) {
			return c, errors.New("kedaya lane credential is incomplete")
		}
	default:
		return c, errors.New("unknown kedaya credential kind")
	}
	return c, nil
}

// laneModel is the id CPA routes and OMC prices a lane under.
func laneModel(c credential, naming string) string {
	if naming == namingStable {
		return stablePrefix + c.Model
	}
	return groupModel(c.GroupID, c.Model)
}

func groupModel(groupID int64, model string) string {
	return "kd-" + itoa(groupID) + "/" + model
}

// publishedModels are the ids a lane registers with CPA. In routed naming
// that is the group model of every allowed group that can bill the lane's
// model, healthy or not today: OMC prices only models in CPA's catalog, so a
// move to any of them, including one that recovers later, lands on a name the
// last price sync already priced.
func (cat catalog) publishedModels(c credential, naming string) []string {
	if naming == namingStable {
		return []string{stablePrefix + c.Model}
	}
	var out []string
	if c.AllowedGroups.allows(c.GroupID) {
		out = append(out, groupModel(c.GroupID, c.Model))
	}
	for _, id := range cat.billableGroups(c.Model) {
		if id != c.GroupID && c.AllowedGroups.allows(id) {
			out = append(out, groupModel(id, c.Model))
		}
	}
	return out
}

// registry is what the plugin knows about its credentials. CPA owns the files;
// every parse and every save the plugin makes updates this view, so the router
// and the monitor never read the auth directory themselves.
var registry = struct {
	sync.RWMutex
	authDir string
	account *credential
	lanes   map[string]credential // by Kedaya model name
}{lanes: map[string]credential{}}

func remember(c credential) {
	registry.Lock()
	defer registry.Unlock()
	switch c.Kind {
	case "account":
		copy := c
		registry.account = &copy
	case "lane":
		registry.lanes[c.Model] = c
	}
}

func forgetLane(model string) {
	registry.Lock()
	delete(registry.lanes, model)
	registry.Unlock()
	forgetSessions(model)
}

func setAuthDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	registry.Lock()
	registry.authDir = dir
	registry.Unlock()
}

func currentAccount() (account, credential, bool) {
	registry.RLock()
	defer registry.RUnlock()
	if registry.account == nil {
		return account{}, credential{}, false
	}
	return account{key: registry.account.PersonalKey}, *registry.account, true
}

func laneFor(model string) (credential, bool) {
	registry.RLock()
	defer registry.RUnlock()
	c, ok := registry.lanes[model]
	return c, ok
}

func allLanes() []credential {
	registry.RLock()
	defer registry.RUnlock()
	out := make([]credential, 0, len(registry.lanes))
	for _, c := range registry.lanes {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

var writeAuth = func(name string, raw json.RawMessage) error {
	return hostRPC("host.auth.save", map[string]any{"name": name, "json": raw}, nil)
}

// saveCredential writes the auth file through CPA, which re-parses it and
// re-registers its models, then updates the local view.
func saveCredential(c credential) error {
	c.pendingSave = false
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	raw = withHostFields(raw, c.fileName())
	if err := writeAuth(c.fileName(), raw); err != nil {
		return err
	}
	remember(c)
	return nil
}

// withHostFields keeps the fields CPA and the operator manage in an auth file
// (priority, note, prefix, disabled, ...) when the plugin rewrites it.
func withHostFields(raw []byte, name string) []byte {
	registry.RLock()
	dir := registry.authDir
	registry.RUnlock()
	if dir == "" {
		return raw
	}
	old, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return raw
	}
	var existing, next map[string]json.RawMessage
	if json.Unmarshal(old, &existing) != nil || json.Unmarshal(raw, &next) != nil {
		return raw
	}
	// A file the plugin itself retired carries nothing of the operator's; its
	// disabled flag must not disable the lane that replaces it.
	if string(existing["kind"]) == `"removed"` {
		return raw
	}
	owned := map[string]bool{}
	for _, k := range credentialKeys {
		owned[k] = true
	}
	for k, v := range existing {
		if _, set := next[k]; !set && !owned[k] {
			next[k] = v
		}
	}
	out, err := json.Marshal(next)
	if err != nil {
		return raw
	}
	return out
}

// moveRecord is one group change the plugin made, kept for the page and the
// audit trail. It never holds a secret.
type moveRecord struct {
	At        time.Time `json:"at"`
	Model     string    `json:"model"`
	KeyID     int64     `json:"key_id"`
	FromGroup int64     `json:"from_group"`
	ToGroup   int64     `json:"to_group"`
	Reason    string    `json:"reason"`
	Automatic bool      `json:"automatic"`
}

// stateFile does not end in .json, so CPA does not list it as a credential.
const stateFile = ".kedaya-plugin-state"

type pluginState struct {
	Moves        []moveRecord `json:"moves"`
	PricesSynced time.Time    `json:"prices_synced"`
	// PricedModels are the model ids the last sync wrote into OMC with the
	// group each was priced for, so the page can say which lanes are stale.
	PricedModels map[string]string `json:"priced_models"`
	// Observed is the lane's own cache hit rate on each group it has been on,
	// by model then group. A group the lane has tried is compared on what the
	// lane got there, not on Kedaya's group-wide figure, so the monitor does not
	// flip between two groups that each look better from the other.
	Observed map[string]map[int64]observation `json:"observed"`
}

var stateMu sync.Mutex

func statePath() string {
	registry.RLock()
	defer registry.RUnlock()
	if registry.authDir == "" {
		return ""
	}
	return filepath.Join(registry.authDir, stateFile)
}

func loadState() pluginState {
	s := pluginState{PricedModels: map[string]string{}}
	if path := statePath(); path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(raw, &s)
		}
	}
	if s.PricedModels == nil {
		s.PricedModels = map[string]string{}
	}
	return s
}

func updateState(apply func(*pluginState)) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	s := loadState()
	apply(&s)
	if len(s.Moves) > 200 {
		s.Moves = s.Moves[len(s.Moves)-200:]
	}
	path := statePath()
	if path == "" {
		return errors.New("auth directory unknown")
	}
	raw, _ := json.MarshalIndent(s, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
