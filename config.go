package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	c.skip = map[string]bool{}
	for _, d := range c.SkipDates {
		if _, err := time.Parse(dateLayout, d); err != nil {
			return fmt.Errorf("skipDates must look like 2026-12-25, got %q", d)
		}
		c.skip[d] = true
	}
	return nil
}
