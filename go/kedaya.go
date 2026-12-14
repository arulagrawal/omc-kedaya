package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// kedayaBase is the one origin the plugin talks to, for both the account API
// (/api/v1, personal uak_ key) and inference (/v1, per-lane sk- keys).
var kedayaBase = "https://kedaya.ai"

var apiClient = &http.Client{Timeout: 30 * time.Second}

// account is the Kedaya account API, authenticated with the personal key.
type account struct{ key string }

type apiEnvelope struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Reason  string          `json:"reason"`
	Data    json.RawMessage `json:"data"`
}

func (a account) do(method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, kedayaBase+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := apiClient.Do(req)
	if err != nil {
		return fmt.Errorf("kedaya %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	var env apiEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return fmt.Errorf("kedaya %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if resp.StatusCode >= 300 || (string(env.Code) != "0" && len(env.Code) > 0) {
		msg := env.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &apiError{Status: resp.StatusCode, Code: strings.Trim(string(env.Code), `"`), Message: msg}
	}
	if out != nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("kedaya HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

func isForbidden(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.Status == http.StatusForbidden
}

type me struct {
	ID       int64   `json:"id"`
	Email    string  `json:"email"`
	Balance  float64 `json:"balance"`
	Frozen   float64 `json:"frozen_balance"`
	Status   string  `json:"status"`
	Username string  `json:"username"`
}

func (a account) me() (me, error) {
	var m me
	return m, a.do("GET", "/api/v1/auth/me", nil, &m)
}

// tokenPrice is Kedaya's price per token in Kedaya dollars. A nil field is a
// price Kedaya does not publish.
type tokenPrice struct {
	Input      *float64 `json:"input_price"`
	Output     *float64 `json:"output_price"`
	CacheWrite *float64 `json:"cache_write_price"`
	CacheRead  *float64 `json:"cache_read_price"`
}

type priceInterval struct {
	tokenPrice
	MinTokens int64  `json:"min_tokens"`
	MaxTokens *int64 `json:"max_tokens"`
	Label     string `json:"tier_label"`
}

type modelPricing struct {
	tokenPrice
	BillingMode string          `json:"billing_mode"`
	Intervals   []priceInterval `json:"intervals"`
}

type plazaModel struct {
	Name            string       `json:"name"`
	Platform        string       `json:"platform"`
	Pricing         modelPricing `json:"pricing"`
	ContextWindow   int64        `json:"context_window"`
	MaxOutputTokens int64        `json:"max_output_tokens"`
	Description     string       `json:"description"`
}

type plazaGroup struct {
	ID                 int64        `json:"id"`
	Name               string       `json:"name"`
	Description        string       `json:"description"`
	Platform           string       `json:"platform"`
	RateMultiplier     float64      `json:"rate_multiplier"`
	SubscriptionType   string       `json:"subscription_type"`
	PeakEnabled        bool         `json:"peak_rate_enabled"`
	PeakStart          string       `json:"peak_start"`
	PeakEnd            string       `json:"peak_end"`
	PeakRateMultiplier float64      `json:"peak_rate_multiplier"`
	IsExclusive        bool         `json:"is_exclusive"`
	Models             []plazaModel `json:"models"`
}

// plaza is the live catalog: every group the account can see with its models,
// per-token prices and the group multiplier, personal overrides applied.
func (a account) plaza() ([]plazaGroup, error) {
	var out struct {
		Groups []plazaGroup `json:"groups"`
	}
	return out.Groups, a.do("GET", "/api/v1/model-plaza", nil, &out)
}

// groupRates are personal multiplier overrides keyed by group id.
func (a account) groupRates() (map[string]float64, error) {
	out := map[string]float64{}
	return out, a.do("GET", "/api/v1/groups/rates", nil, &out)
}

type groupHealth struct {
	GroupID int64  `json:"group_id"`
	Name    string `json:"group_name"`
	Health  struct {
		Overall string  `json:"overall"`
		Cache   string  `json:"cache"`
		Score   float64 `json:"score"`
	} `json:"health"`
	Metrics struct {
		RequestCount int64   `json:"request_count"`
		SuccessRate  float64 `json:"success_rate"`
		CacheRate    float64 `json:"cache_rate"`
		TTFT         struct {
			P50 float64 `json:"p50_ms"`
		} `json:"ttft"`
	} `json:"metrics"`
}

// health is Kedaya's channel monitor per group over a window ("90m", "24h").
func (a account) health(window string) (map[int64]groupHealth, error) {
	var out struct {
		Items []groupHealth `json:"items"`
	}
	if err := a.do("GET", "/api/v1/channel-monitor-v2/matrix?group_by=platform_group&range="+url.QueryEscape(window), nil, &out); err != nil {
		return nil, err
	}
	byGroup := make(map[int64]groupHealth, len(out.Items))
	for _, item := range out.Items {
		byGroup[item.GroupID] = item
	}
	return byGroup, nil
}

type apiKey struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Key       string  `json:"key"`
	KeyMasked string  `json:"key_masked"`
	GroupID   int64   `json:"group_id"`
	Status    string  `json:"status"`
	Quota     float64 `json:"quota"`
	QuotaUsed float64 `json:"quota_used"`
	Usage1d   float64 `json:"usage_1d"`
}

// createKey makes an inference key bound to one group. The plaintext is in the
// answer exactly once.
func (a account) createKey(name string, groupID int64) (apiKey, error) {
	var k apiKey
	err := a.do("POST", "/api/v1/keys", map[string]any{"name": name, "group_id": groupID}, &k)
	if err == nil && !strings.HasPrefix(k.Key, "sk-") {
		err = errors.New("kedaya created a key but returned no plaintext")
	}
	return k, err
}

// moveKey rebinds an existing key to another group. The sk- value is unchanged,
// so the credential CPA holds keeps working.
func (a account) moveKey(id, groupID int64) (apiKey, error) {
	var k apiKey
	return k, a.do("PUT", "/api/v1/keys/"+strconv.FormatInt(id, 10), map[string]any{"group_id": groupID}, &k)
}

func (a account) getKey(id int64) (apiKey, error) {
	var k apiKey
	return k, a.do("GET", "/api/v1/keys/"+strconv.FormatInt(id, 10), nil, &k)
}

func (a account) deleteKey(id int64) error {
	return a.do("DELETE", "/api/v1/keys/"+strconv.FormatInt(id, 10), nil, nil)
}

// usageStats is Kedaya's billed usage for one key over an inclusive date range.
type usageStats struct {
	TotalActualCost float64 `json:"total_actual_cost"`
}

// spentOn is what one key actually billed on the Kedaya calendar day holding
// now. Kedaya leaves usage_1d at 0 on the key even after billed requests, so
// read the daily bill from usage stats.
func (a account) spentOn(keyID int64, now time.Time) (float64, error) {
	loc, err := time.LoadLocation(kedayaZone)
	if err != nil {
		return 0, err
	}
	day := now.In(loc).Format("2006-01-02")
	q := url.Values{
		"api_key_id": {strconv.FormatInt(keyID, 10)},
		"start_date": {day},
		"end_date":   {day},
	}
	var s usageStats
	if err := a.do("GET", "/api/v1/usage/stats?"+q.Encode(), nil, &s); err != nil {
		return 0, err
	}
	return s.TotalActualCost, nil
}

// usageRow is one request as Kedaya billed it.
type usageRow struct {
	ID                  int64     `json:"id"`
	APIKeyID            int64     `json:"api_key_id"`
	GroupID             int64     `json:"group_id"`
	Model               string    `json:"model"`
	InboundEndpoint     string    `json:"inbound_endpoint"`
	InputTokens         int64     `json:"input_tokens"`
	OutputTokens        int64     `json:"output_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	TotalCost           float64   `json:"total_cost"`
	ActualCost          float64   `json:"actual_cost"`
	RateMultiplier      float64   `json:"rate_multiplier"`
	CreatedAt           time.Time `json:"created_at"`
}

// usage lists recent billed requests for one key, newest first.
func (a account) usage(keyID int64, pageSize int) ([]usageRow, error) {
	var out struct {
		Items []usageRow `json:"items"`
	}
	path := fmt.Sprintf("/api/v1/usage?page=1&page_size=%d&api_key_id=%d", pageSize, keyID)
	return out.Items, a.do("GET", path, nil, &out)
}
