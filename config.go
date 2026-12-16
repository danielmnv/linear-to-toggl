package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"
)

const dateLayout = "2006-01-02"

type Config struct {
	// TeamKeys limits the run to these Linear teams (e.g. "ENG"). Empty means all your teams.
	TeamKeys []string `json:"teamKeys"`
	// WorkspaceID is the Toggl workspace. 0 means the user's default workspace.
	WorkspaceID int64   `json:"workspaceId"`
	HoursPerDay float64 `json:"hoursPerDay"`
	DayStart    string  `json:"dayStart"`
	// EstimateHours is the most time a ticket can get, by Linear estimate.
	// "none" covers tickets with no estimate or an estimate of 0.
	EstimateHours map[string]float64 `json:"estimateHours"`
	// SkipDates are holidays and days off, as YYYY-MM-DD.
	SkipDates       []string `json:"skipDates"`
	FallbackProject string   `json:"fallbackProject"`
	// ProjectMap maps a Linear project name to a Toggl project name or numeric ID.
	// Projects that have the same name in both tools need no entry.
	ProjectMap map[string]string `json:"projectMap"`

	dayMinutes   int
	startMinutes int
	skip         map[string]bool
}

func loadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var c Config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.prepare(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// prepare validates the config and fills the derived fields.
func (c *Config) prepare() error {
	start, err := time.Parse("15:04", c.DayStart)
	if err != nil {
		return fmt.Errorf("dayStart must look like 09:00, got %q", c.DayStart)
	}
	c.startMinutes = start.Hour()*60 + start.Minute()
	c.dayMinutes = int(c.HoursPerDay * 60)
	if c.dayMinutes <= 0 {
		return errors.New("hoursPerDay must be greater than 0")
	}
	if c.startMinutes+c.dayMinutes > 24*60 {
		return errors.New("dayStart plus hoursPerDay goes past midnight")
	}
	if c.FallbackProject == "" {
		return errors.New("fallbackProject is required")
	}
	if _, ok := c.EstimateHours["none"]; !ok {
		return errors.New(`estimateHours needs a "none" value for tickets with no estimate`)
	}
	for key, h := range c.EstimateHours {
		if h < 0 {
			return fmt.Errorf("estimateHours %q can't be negative", key)
		}
		if n, err := strconv.ParseFloat(key, 64); key != "none" && (err != nil || n <= 0 || estimateKey(n) != key) {
			return fmt.Errorf("estimateHours keys must be \"none\" or a number above 0, got %q", key)
		}
	}
	c.skip = map[string]bool{}
	for _, d := range c.SkipDates {
		if _, err := time.Parse(dateLayout, d); err != nil {
			return fmt.Errorf("skipDates must look like 2026-12-25, got %q", d)
		}
		c.skip[d] = true
	}
	return nil
}

func estimateKey(estimate float64) string {
	if estimate <= 0 {
		return "none"
	}
	return strconv.FormatFloat(estimate, 'f', -1, 64)
}

// maxMinutes returns the most time the ticket can get. It is false when the
// estimate is not listed in estimateHours.
func (c *Config) maxMinutes(t Ticket) (int, bool) {
	h, ok := c.EstimateHours[estimateKey(t.Estimate)]
	return int(math.Round(h * 60)), ok
}
