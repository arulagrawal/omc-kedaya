package main

import (
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// quotaFetch shows the wallet on the account card and the group a lane is on,
// with what it spent today, on each lane card. Kedaya dollars are CNY.
func quotaFetch(req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, pluginabi.NewError("invalid_auth", "invalid Kedaya credential", 401)
	}
	a, _, ok := currentAccount()
	if c.Kind == "account" {
		a, ok = account{key: c.PersonalKey}, true
	}
	if !ok {
		return pluginapi.QuotaFetchResponse{}, pluginabi.NewError("not_signed_in", "Kedaya account is not signed in", 401)
	}
	fx := getConfig().FXCNYPerUSD
	if c.Kind == "account" {
		m, err := a.me()
		if err != nil {
			return pluginapi.QuotaFetchResponse{}, pluginabi.NewError("upstream_error", err.Error(), 502)
		}
		return pluginapi.QuotaFetchResponse{
			Subscription: &pluginapi.QuotaSubscription{Plan: "Kedaya wallet"},
			Summary: []pluginapi.QuotaMetric{
				{Key: "balance_cny", Label: "Balance", Value: m.Balance, Format: "currency", Currency: "CNY"},
				{Key: "balance_usd", Label: "Balance (USD)", Value: m.Balance / fx, Format: "currency", Currency: "USD"},
			},
			Groups: []pluginapi.QuotaGroup{},
		}, nil
	}
	k, err := a.getKey(c.KeyID)
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, pluginabi.NewError("upstream_error", err.Error(), 502)
	}
	spent, err := a.spentOn(c.KeyID, time.Now())
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, pluginabi.NewError("upstream_error", err.Error(), 502)
	}
	rate := 0.0
	if cat, err := readCatalog(a, false); err == nil {
		rate = cat.Groups[k.GroupID].RateMultiplier
	}
	return pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{Plan: fmt.Sprintf("group %s (%gx)", c.GroupName, rate)},
		Summary: []pluginapi.QuotaMetric{
			{Key: "spent_today_cny", Label: "Spent today", Value: spent, Format: "currency", Currency: "CNY"},
			{Key: "rate_multiplier", Label: "Group rate", Value: rate, Unit: "x"},
		},
		Groups: []pluginapi.QuotaGroup{},
	}, nil
}
