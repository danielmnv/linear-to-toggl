package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Linear struct {
	URL  string
	Key  string
	HTTP *http.Client
}

type Team struct {
	ID       string `json:"id"`
	Key      string `json:"key"`
	Name     string `json:"name"`
	Timezone string `json:"timezone"`
}

type Cycle struct {
	ID          string     `json:"id"`
	Number      float64    `json:"number"`
	StartsAt    time.Time  `json:"startsAt"`
	EndsAt      time.Time  `json:"endsAt"`
	CompletedAt *time.Time `json:"completedAt"`
}

type issueNode struct {
	Identifier  string     `json:"identifier"`
	Title       string     `json:"title"`
	Estimate    *float64   `json:"estimate"`
	StartedAt   *time.Time `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt"`
	State       struct {
		Type string `json:"type"`
	} `json:"state"`
	Project *struct {
		Name string `json:"name"`
	} `json:"project"`
}

func (l *Linear) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": q, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", l.Key)
	resp, err := l.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("linear: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("linear: %w", err)
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	jsonErr := json.Unmarshal(raw, &env)
	if jsonErr == nil && len(env.Errors) > 0 {
		return fmt.Errorf("linear: HTTP %d: %s", resp.StatusCode, env.Errors[0].Message)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("linear: HTTP %d", resp.StatusCode)
	}
	if jsonErr != nil {
		return fmt.Errorf("linear: bad response: %w", jsonErr)
	}
	return json.Unmarshal(env.Data, out)
}

// team returns the configured team, or the only team if none is configured.
func (l *Linear) team(ctx context.Context, key string) (*Team, error) {
	var r struct {
		Viewer struct {
			Teams struct {
				Nodes []Team `json:"nodes"`
			} `json:"teams"`
		} `json:"viewer"`
	}
	if err := l.query(ctx, `query { viewer { teams(first: 100) { nodes { id key name timezone } } } }`, nil, &r); err != nil {
		return nil, err
	}
	teams := r.Viewer.Teams.Nodes
	if key == "" && len(teams) == 1 {
		return &teams[0], nil
	}
	var names []string
	for i, t := range teams {
		if key != "" && strings.EqualFold(t.Key, key) {
			return &teams[i], nil
		}
		names = append(names, fmt.Sprintf("%s (%s)", t.Key, t.Name))
	}
	if key == "" {
		return nil, fmt.Errorf("set teamKey in config.json. Your Linear teams: %s", strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("you are not in Linear team %q. Your teams: %s", key, strings.Join(names, ", "))
}

// pastCycle returns cycle number, or the latest ended one when number is 0.
// It returns nil if no cycle ended in the last 60 days.
func (l *Linear) pastCycle(ctx context.Context, teamID string, number int, now time.Time) (*Cycle, error) {
	filter := map[string]any{"team": map[string]any{"id": map[string]any{"eq": teamID}}}
	if number > 0 {
		filter["number"] = map[string]any{"eq": number}
	} else {
		filter["endsAt"] = map[string]any{
			"gte": now.AddDate(0, 0, -60).UTC().Format(time.RFC3339),
			"lte": now.UTC().Format(time.RFC3339),
		}
	}
	var r struct {
		Cycles struct {
			Nodes []Cycle `json:"nodes"`
		} `json:"cycles"`
	}
	err := l.query(ctx, `query($filter: CycleFilter) {
		cycles(filter: $filter, first: 100, includeArchived: true) {
			nodes { id number startsAt endsAt completedAt }
		}
	}`, map[string]any{"filter": filter}, &r)
	if err != nil {
		return nil, err
	}
	var latest *Cycle
	for i, c := range r.Cycles.Nodes {
		if latest == nil || c.EndsAt.After(latest.EndsAt) {
			latest = &r.Cycles.Nodes[i]
		}
	}
	if latest == nil {
		if number > 0 {
			return nil, fmt.Errorf("cycle %d not found", number)
		}
		return nil, nil
	}
	if latest.EndsAt.After(now) {
		return nil, fmt.Errorf("cycle %d has not ended yet (ends %s)", number, latest.EndsAt.Format(dateLayout))
	}
	return latest, nil
}

// tickets returns the user's tickets worked on in the cycle: the completed
// ones, plus those unfinished at close that had been started by then. Linear
// moves unfinished tickets to the next cycle, so they need their own list.
func (l *Linear) tickets(ctx context.Context, c *Cycle) ([]Ticket, error) {
	if c.CompletedAt == nil {
		return nil, errors.New("Linear has not closed this cycle yet, so unfinished tickets are unknown. Try again later")
	}
	done, err := l.issues(ctx, c.ID, "issues")
	if err != nil {
		return nil, err
	}
	open, err := l.issues(ctx, c.ID, "uncompletedIssuesUponClose")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []Ticket
	add := func(n issueNode) {
		if seen[n.Identifier] {
			return
		}
		seen[n.Identifier] = true
		t := Ticket{Identifier: n.Identifier, Title: n.Title, StartedAt: n.StartedAt, CompletedAt: n.CompletedAt}
		if n.Estimate != nil {
			t.Estimate = *n.Estimate
		}
		if n.Project != nil {
			t.Project = n.Project.Name
		}
		out = append(out, t)
	}
	for _, n := range done {
		if n.State.Type == "completed" {
			add(n)
		}
	}
	for _, n := range open {
		dropped := n.State.Type == "canceled" || n.State.Type == "duplicate"
		if !dropped && n.StartedAt != nil && n.StartedAt.Before(c.EndsAt) {
			add(n)
		}
	}
	return out, nil
}

// issues reads every page of one issue connection on the cycle.
func (l *Linear) issues(ctx context.Context, cycleID, connection string) ([]issueNode, error) {
	q := fmt.Sprintf(`query($id: String!, $after: String) {
		cycle(id: $id) {
			list: %s(first: 100, after: $after, includeArchived: true, filter: { assignee: { isMe: { eq: true } } }) {
				nodes { identifier title estimate startedAt completedAt state { type } project { name } }
				pageInfo { hasNextPage endCursor }
			}
		}
	}`, connection)
	var all []issueNode
	vars := map[string]any{"id": cycleID}
	for {
		var r struct {
			Cycle struct {
				List struct {
					Nodes    []issueNode `json:"nodes"`
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"list"`
			} `json:"cycle"`
		}
		if err := l.query(ctx, q, vars, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Cycle.List.Nodes...)
		if !r.Cycle.List.PageInfo.HasNextPage {
			return all, nil
		}
		vars["after"] = r.Cycle.List.PageInfo.EndCursor
	}
}
