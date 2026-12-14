package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const pluginID = "omc-kedaya"

var pluginVersion = "0.1.0-dev"

func unmarshal(raw []byte, out any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return pluginabi.NewError("invalid_request", "invalid request payload", http.StatusBadRequest)
	}
	return nil
}

func registration() any {
	return map[string]any{
		"schema_version": pluginabi.SchemaVersion,
		"metadata": pluginapi.Metadata{
			Name:             "OMC Kedaya",
			Version:          pluginVersion,
			Author:           "arulagrawal",
			GitHubRepository: "https://github.com/arulagrawal/omc-kedaya",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "naming", Type: pluginapi.ConfigFieldTypeString, Default: namingRouted, EnumValues: []string{namingRouted, namingStable}, Description: "routed: clients use kedaya/<model>, usage and prices are per group (kd-<group>/<model>). stable: usage and prices are under kedaya/<model>, so a group move needs a price sync."},
				{Name: "fx_cny_per_usd", Type: pluginapi.ConfigFieldTypeNumber, Default: 7.1, Description: "CNY per USD. Kedaya sells one Kedaya dollar for one CNY, so prices are divided by this to reach real USD."},
				{Name: "auto_move", Type: pluginapi.ConfigFieldTypeBoolean, Default: true, Description: "Route new sessions to the lowest estimated cost allowed group after price sync. Creates separate group keys in routed mode."},
				{Name: "session_idle_minutes", Type: pluginapi.ConfigFieldTypeInteger, Default: 30, Description: "Minutes without a turn before a session can choose a new group."},
				{Name: "session_turns", Type: pluginapi.ConfigFieldTypeInteger, Default: 10, Description: "Initial number of turns to forecast until completed sessions supply an estimate."},
				{Name: "monitor_interval_minutes", Type: pluginapi.ConfigFieldTypeInteger, Default: 10, Description: "How often the monitor reads cache rates and group health."},
				{Name: "min_dwell_minutes", Type: pluginapi.ConfigFieldTypeInteger, Default: 120, Description: "Minimum time on a group before a cost move; a move starts the prompt cache cold. An unusable group is left at once."},
				{Name: "move_margin", Type: pluginapi.ConfigFieldTypeNumber, Default: 0.25, Description: "Expected saving a cost move needs, as a fraction of the current group's expected cost."},
				{Name: "min_samples", Type: pluginapi.ConfigFieldTypeInteger, Default: 20, Description: "Own requests needed before the lane's observed cache rate replaces Kedaya's group-wide figure."},
			},
		},
		"capabilities": map[string]any{
			"auth_provider":           true,
			"model_provider":          true,
			"executor":                true,
			"executor_model_scope":    "oauth",
			"executor_input_formats":  executorFormats,
			"executor_output_formats": executorFormats,
			"model_router":            true,
			"quota_provider":          true,
			"management_api":          true,
		},
	}
}

type rpcExecution struct {
	pluginapi.ExecutorRequest
	CallbackID string `json:"host_callback_id"`
	StreamID   string `json:"stream_id"`
}

func handleMethod(method string, raw []byte) (any, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var r struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		if err := configure(r.ConfigYAML); err != nil {
			return nil, pluginabi.NewError("invalid_config", err.Error(), http.StatusBadRequest)
		}
		startMonitor()
		return registration(), nil
	case "plugin.quiesce", "plugin.shutdown":
		stopMonitor()
		return map[string]any{}, nil
	case "auth.identifier":
		return map[string]any{
			"identifier":           provider,
			"identifiers":          []string{provider},
			"credential_providers": []string{provider},
			"entries":              []pluginapi.AuthProviderEntry{{Identifier: provider, Name: "Kedaya"}},
		}, nil
	case "executor.identifier", "quota.identifier":
		return map[string]string{"identifier": provider}, nil
	case "auth.parse":
		var r pluginapi.AuthParseRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		return parseAuth(r), nil
	case "auth.login.start", "auth.login.poll":
		return nil, pluginabi.NewError("not_supported", "sign in to Kedaya from the Kedaya plugin page in OMC (Plugins → Kedaya)", http.StatusNotImplemented)
	case "auth.refresh":
		var r pluginapi.AuthRefreshRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return refreshAuth(r)
	case "model.static":
		return pluginapi.ModelResponse{Provider: provider}, nil
	case "model.for_auth":
		var r pluginapi.AuthModelRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		return modelsForAuth(r)
	case "model.route":
		var r pluginapi.ModelRouteRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return routeModel(r), nil
	case "quota.describe":
		return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{provider}, DisplayName: "Kedaya"}, nil
	case "quota.fetch":
		var r pluginapi.QuotaFetchRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		return quotaFetch(r)
	case "quota.reset":
		return nil, pluginabi.NewError("not_supported", "Kedaya balance has no reset", http.StatusNotImplemented)
	case "management.register":
		return managementRoutes(), nil
	case "management.handle":
		var r pluginapi.ManagementRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return handleManagement(r), nil
	case "executor.execute":
		var r rpcExecution
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return execute(r.ExecutorRequest, r.CallbackID)
	case "executor.execute_stream":
		var r rpcExecution
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return executeStream(r.ExecutorRequest, r.CallbackID, r.StreamID)
	case "executor.count_tokens":
		return nil, pluginabi.NewError("not_supported", "Kedaya has no token-count endpoint", http.StatusNotImplemented)
	case "executor.http_request":
		return nil, pluginabi.NewError("not_supported", "unsupported executor HTTP request", http.StatusNotImplemented)
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown plugin method", http.StatusNotImplemented)
	}
}

// authFor is the runtime auth record CPA keeps for one credential file.
func authFor(c credential, raw []byte) pluginapi.AuthData {
	label := "Kedaya account"
	if c.Kind == "account" && c.AccountEmail != "" {
		label = "Kedaya " + c.AccountEmail
	}
	if c.Kind == "lane" {
		label = "Kedaya " + c.Model + " @ " + c.GroupName
	}
	metadata := map[string]any{}
	_ = json.Unmarshal(raw, &metadata)
	// Host-managed fields (priority, note, prefix, ...) survive a reload; the
	// plugin's own fields and secrets do not go into metadata.
	for _, own := range credentialKeys {
		delete(metadata, own)
	}
	metadata["type"] = provider
	metadata["email"] = label
	return pluginapi.AuthData{
		Provider:         provider,
		ID:               c.fileName(),
		FileName:         c.fileName(),
		Label:            label,
		StorageJSON:      append([]byte(nil), raw...),
		Metadata:         metadata,
		NextRefreshAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
	}
}

func parseAuth(req pluginapi.AuthParseRequest) pluginapi.AuthParseResponse {
	c, err := readCredential(req.RawJSON)
	if err != nil {
		return pluginapi.AuthParseResponse{}
	}
	var host struct {
		Disabled bool `json:"disabled"`
	}
	_ = json.Unmarshal(req.RawJSON, &host)
	a := authFor(c, req.RawJSON)
	if host.Disabled {
		// A lane the operator disabled in CPA is not routed to, monitored or
		// moved, and a move must not quietly turn it back on.
		if c.Kind == "lane" {
			forgetLane(c.Model)
		}
		a.Disabled = true
		return pluginapi.AuthParseResponse{Handled: true, Auth: a}
	}
	remember(c)
	return pluginapi.AuthParseResponse{Handled: true, Auth: a}
}

// refreshAuth has nothing to renew: Kedaya keys do not expire.
func refreshAuth(req pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, pluginabi.NewError("reauth_required", "invalid Kedaya credential", http.StatusUnauthorized)
	}
	a := authFor(c, req.StorageJSON)
	a.ID, a.FileName = req.AuthID, req.AuthID
	return pluginapi.AuthRefreshResponse{Auth: a, NextRefreshAfter: a.NextRefreshAfter}, nil
}

func (cat catalog) modelInfo(id string, allowed groupList) pluginapi.ModelInfo {
	name, group := upstreamModel(id)
	info := pluginapi.ModelInfo{ID: id, Object: "model", OwnedBy: provider, Type: provider, DisplayName: name + " (Kedaya)", Name: id}
	groups := []int64{group}
	if group == 0 {
		// Include temporarily unhealthy groups: a session may use them after recovery.
		groups = cat.billableGroups(name)
	}
	first := true
	for _, gid := range groups {
		if group == 0 && !allowed.allows(gid) {
			continue
		}
		_, model, _ := cat.model(gid, name)
		// Zero means unknown. Never infer a missing limit from a larger group.
		if first || model.ContextWindow < info.ContextLength {
			info.ContextLength = max(0, model.ContextWindow)
		}
		if first || model.MaxOutputTokens < info.MaxCompletionTokens {
			info.MaxCompletionTokens = max(0, model.MaxOutputTokens)
		}
		first = false
	}
	info.InputTokenLimit = info.ContextLength
	info.OutputTokenLimit = info.MaxCompletionTokens
	return info
}

func modelsForAuth(req pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return pluginapi.ModelResponse{}, pluginabi.NewError("invalid_auth", "invalid Kedaya credential", http.StatusUnauthorized)
	}
	out := pluginapi.ModelResponse{Provider: provider}
	cfg := getConfig()
	var cat catalog
	if c.Kind == "account" && cfg.Naming == namingRouted {
		cat, _ = readCatalog(account{key: c.PersonalKey}, false)
	} else if c.Kind == "lane" {
		if a, _, ok := currentAccount(); ok {
			cat, _ = readCatalog(a, false)
		}
	}
	switch c.Kind {
	case "lane":
		restoreRoutes(c)
		for _, id := range cat.publishedModels(c, cfg.Naming) {
			out.Models = append(out.Models, cat.modelInfo(id, c.AllowedGroups))
		}
	case "account":
		for _, lane := range allLanes() {
			restoreRoutes(lane)
		}
		// In routed naming the account lists the stable names, so clients see
		// kedaya/<model>; the router sends each to its lane's current group.
		if cfg.Naming == namingRouted {
			for _, m := range c.Models {
				lane, _ := laneFor(m)
				out.Models = append(out.Models, cat.modelInfo(stablePrefix+m, lane.AllowedGroups))
			}
		}
	}
	return out, nil
}

// routeModel sends kedaya/<model> to the lane's current group model, so usage
// is recorded, and priced, under the group that served it.
func routeModel(req pluginapi.ModelRouteRequest) pluginapi.ModelRouteResponse {
	if getConfig().Naming != namingRouted {
		return pluginapi.ModelRouteResponse{}
	}
	requested := strings.TrimSpace(req.RequestedModel)
	base, suffix := requested, ""
	if open := strings.LastIndex(requested, "("); open > 0 && strings.HasSuffix(requested, ")") {
		base, suffix = requested[:open], requested[open:]
	}
	name, ok := strings.CutPrefix(base, stablePrefix)
	if !ok {
		return pluginapi.ModelRouteResponse{}
	}
	lane, ok := laneFor(name)
	if !ok {
		return pluginapi.ModelRouteResponse{}
	}
	id := chooseSession(lane, req, time.Now())
	if id == 0 || !lane.AllowedGroups.allows(id) {
		return pluginapi.ModelRouteResponse{}
	}
	return pluginapi.ModelRouteResponse{
		Handled:     true,
		TargetKind:  pluginapi.ModelRouteTargetProvider,
		Target:      provider,
		TargetModel: groupModel(id, name) + suffix,
		Reason:      "kedaya session for " + name + " uses group " + itoa(id),
	}
}
