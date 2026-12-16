package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Toggl struct {
	URL   string
	Token string
	HTTP  *http.Client
	Sleep func(time.Duration)
}

type Profile struct {
	DefaultWorkspaceID int64  `json:"default_workspace_id"`
	Timezone           string `json:"timezone"`
}

type Project struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
	// Billable is copied to entries: some workspaces reject non-billable entries
	// in billable projects.
	Billable bool `json:"billable"`
}

const maxAttempts = 4

// do sends one request. It retries only when Toggl refused the request because
// of a limit. Other failures are returned, because repeating a create whose
// outcome is unknown could log the same time twice.
func (t *Toggl) do(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, t.URL+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.SetBasicAuth(t.Token, "api_token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := t.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("toggl: %w", err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("toggl: %w", err)
		}
		if resp.StatusCode < 300 {
			if out == nil {
				return nil
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("toggl: bad response from %s: %w", path, err)
			}
			return nil
		}
		wait, retry := limitWait(resp)
		if !retry || attempt == maxAttempts {
			return fmt.Errorf("toggl: %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		fmt.Printf("Toggl limit reached, waiting %s\n", wait)
		t.Sleep(wait)
	}
}

// limitWait says how long to wait after a limit response. A 402 without the
// quota header is a paid-feature error, so waiting would not help.
func limitWait(resp *http.Response) (time.Duration, bool) {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return time.Minute, true
	case http.StatusPaymentRequired:
		secs, err := strconv.Atoi(resp.Header.Get("X-Toggl-Quota-Resets-In"))
		if err == nil && resp.Header.Get("X-Toggl-Quota-Remaining") == "0" {
			return time.Duration(secs+5) * time.Second, true
		}
	}
	return 0, false
}

func (t *Toggl) profile(ctx context.Context) (*Profile, error) {
	var p Profile
	return &p, t.do(ctx, http.MethodGet, "/me", nil, &p)
}

func (t *Toggl) projects(ctx context.Context, workspace int64) ([]Project, error) {
	const perPage = 200
	var all []Project
	for page := 1; ; page++ {
		var batch []Project
		path := fmt.Sprintf("/workspaces/%d/projects?active=true&per_page=%d&page=%d", workspace, perPage, page)
		if err := t.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < perPage {
			return all, nil
		}
	}
}

// entries lists the user's time entries that start between from and to.
func (t *Toggl) entries(ctx context.Context, from, to, now time.Time) ([]Entry, error) {
	q := url.Values{
		"start_date": {from.UTC().Format(time.RFC3339)},
		"end_date":   {to.UTC().Format(time.RFC3339)},
	}
	var raw []struct {
		Description *string    `json:"description"`
		Start       time.Time  `json:"start"`
		Stop        *time.Time `json:"stop"`
		Duration    int64      `json:"duration"`
		Tags        []string   `json:"tags"`
	}
	if err := t.do(ctx, http.MethodGet, "/me/time_entries?"+q.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	var out []Entry
	for _, r := range raw {
		e := Entry{Start: r.Start, Tags: r.Tags}
		if r.Description != nil {
			e.Description = *r.Description
		}
		switch {
		case r.Stop != nil:
			e.Stop = *r.Stop
		case r.Duration < 0: // still running
			e.Stop = now
		default:
			e.Stop = r.Start.Add(time.Duration(r.Duration) * time.Second)
		}
		out = append(out, e)
	}
	return out, nil
}

func (t *Toggl) create(ctx context.Context, workspace int64, project Project, p Planned) error {
	return t.do(ctx, http.MethodPost, fmt.Sprintf("/workspaces/%d/time_entries", workspace), map[string]any{
		"workspace_id": workspace,
		"project_id":   project.ID,
		"billable":     project.Billable,
		"description":  p.Ticket.Identifier + " " + p.Ticket.Title,
		"start":        p.Start.UTC().Format(time.RFC3339),
		"duration":     p.Minutes * 60,
		"tags":         []string{autoTag},
		"created_with": autoTag,
	}, nil)
}

// resolveProjects finds the Toggl project for every ticket, keyed by ticket
// identifier. It reports all problems at once.
func resolveProjects(cfg *Config, tickets []Ticket, projects []Project) (map[string]Project, error) {
	out := map[string]Project{}
	var problems []string
	for _, t := range tickets {
		want := cfg.FallbackProject
		if t.Project != "" {
			want = t.Project
			if mapped, ok := cfg.ProjectMap[t.Project]; ok {
				want = mapped
			}
		}
		var found []Project
		for _, p := range projects {
			if strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(want)) || strconv.FormatInt(p.ID, 10) == want {
				found = append(found, p)
			}
		}
		if len(found) == 1 {
			out[t.Identifier] = found[0]
			continue
		}
		problem := fmt.Sprintf("no active Toggl project %q", want)
		if len(found) > 1 {
			problem = fmt.Sprintf("%d Toggl projects are named %q, use the project ID in projectMap", len(found), want)
		}
		if !slices.Contains(problems, problem) {
			problems = append(problems, problem)
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("cannot match projects, nothing was written:\n  - %s\nCreate the project in Toggl or add it to projectMap in config.json", strings.Join(problems, "\n  - "))
	}
	return out, nil
}
