package main

import (
	"fmt"
	"strconv"
	"sync"

	"gopkg.in/yaml.v3"
)

const (
	namingRouted = "routed"
	namingStable = "stable"
)

type config struct {
	// Naming picks how lanes publish models. routed: each lane serves
	// kd-<group>/<model> and the router sends kedaya/<model> to the current
	// group. stable: each lane serves kedaya/<model> directly.
	Naming string `yaml:"naming"`
	// FXCNYPerUSD converts Kedaya dollars (1 CNY buys 1) into real USD.
	FXCNYPerUSD    float64 `yaml:"fx_cny_per_usd"`
	SessionMinutes int     `yaml:"session_idle_minutes"`
	SessionTurns   int     `yaml:"session_turns"`
	AutoMove       bool    `yaml:"auto_move"`
	// MonitorMinutes is how often the monitor reads cache and health.
	MonitorMinutes int `yaml:"monitor_interval_minutes"`
	// MinDwellMinutes keeps a lane on a group at least this long, since a move
	// starts the prompt cache cold.
	MinDwellMinutes int `yaml:"min_dwell_minutes"`
	// MoveMargin is the expected saving a move needs, as a fraction of the
	// current group's expected cost.
	MoveMargin float64 `yaml:"move_margin"`
	// MinSamples is how many of the lane's own requests make its observed cache
	// rate trusted over the group-wide monitor figure.
	MinSamples int `yaml:"min_samples"`
}

func defaults() config {
	return config{
		Naming: namingRouted, FXCNYPerUSD: 7.1, AutoMove: true, MonitorMinutes: 10,
		SessionMinutes: 30, SessionTurns: 10, MinDwellMinutes: 120, MoveMargin: 0.25, MinSamples: 20,
	}
}

var configMu sync.RWMutex
var current = defaults()

func getConfig() config { configMu.RLock(); defer configMu.RUnlock(); return current }

func configure(raw []byte) error {
	c := defaults()
	if len(raw) > 0 {
		if err := yaml.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("invalid kedaya plugin configuration")
		}
	}
	switch {
	case c.Naming != namingRouted && c.Naming != namingStable:
		return fmt.Errorf("naming must be routed or stable")
	case c.FXCNYPerUSD < 1 || c.FXCNYPerUSD > 20:
		return fmt.Errorf("fx_cny_per_usd must be between 1 and 20")
	case c.MonitorMinutes < 1 || c.MinDwellMinutes < 0 || c.MinSamples < 1:
		return fmt.Errorf("monitor_interval_minutes, min_dwell_minutes and min_samples must be positive")
	case c.SessionMinutes < 1 || c.SessionMinutes > 1440 || c.SessionTurns < 1 || c.SessionTurns > 100:
		return fmt.Errorf("session_idle_minutes must be 1–1440 and session_turns 1–100")
	case c.MoveMargin < 0 || c.MoveMargin >= 1:
		return fmt.Errorf("move_margin must be in [0, 1)")
	}
	configMu.Lock()
	current = c
	configMu.Unlock()
	return nil
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
