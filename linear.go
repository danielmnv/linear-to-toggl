package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	Team        Team       `json:"team"`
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

// teams returns the user's teams, limited to keys when any are given.
func (l *Linear) teams(ctx context.Context, keys []string) ([]Team, error) {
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
	mine := r.Viewer.Teams.Nodes
	if len(keys) == 0 {
		return mine, nil
	}
	var names []string
	for _, t := range mine {
		names = append(names, fmt.Sprintf("%s (%s)", t.Key, t.Name))
	}
	var out []Team
	for _, key := range keys {
		i := slices.IndexFunc(mine, func(t Team) bool { return strings.EqualFold(t.Key, key) })
		if i < 0 {
			return nil, fmt.Errorf("you are not in Linear team %q. Your teams: %s", key, strings.Join(names, ", "))
		}
		out = append(out, mine[i])
	}
	return out, nil
}

// pastCycles returns one ended cycle per team: the ones containing date, or the
// latest ones when date is nil. The first result is the one that ended last.
// Teams whose cycle ended more than a day earlier are on another schedule and
// are returned separately.
func (l *Linear) pastCycles(ctx context.Context, teams []Team, date *time.Time, now time.Time) (cycles, others []Cycle, err error) {
	ids := make([]string, len(teams))
	byID := map[string]Team{}
	for i, t := range teams {
		ids[i] = t.ID
		byID[t.ID] = t
	}
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	filter := map[string]any{"team": map[string]any{"id": map[string]any{"in": ids}}}
	if date != nil {
		filter["startsAt"] = map[string]any{"lte": stamp(*date)}
		filter["endsAt"] = map[string]any{"gt": stamp(*date)}
	} else {
		filter["endsAt"] = map[string]any{"gte": stamp(now.AddDate(0, 0, -30)), "lte": stamp(now)}
	}
	var r struct {
		Cycles struct {
			Nodes []Cycle `json:"nodes"`
		} `json:"cycles"`
	}
	err = l.query(ctx, `query($filter: CycleFilter) {
		cycles(filter: $filter, first: 250, includeArchived: true) {
			nodes { id number startsAt endsAt completedAt team { id } }
		}
	}`, map[string]any{"filter": filter}, &r)
	if err != nil {
		return nil, nil, err
	}
	nodes := r.Cycles.Nodes
	slices.SortStableFunc(nodes, func(a, b Cycle) int { return b.EndsAt.Compare(a.EndsAt) })
	seen := map[string]bool{}
	for _, c := range nodes {
		if seen[c.Team.ID] {
			continue
		}
		seen[c.Team.ID] = true
		c.Team = byID[c.Team.ID]
		if c.EndsAt.After(now) {
			return nil, nil, fmt.Errorf("%s cycle %.0f has not ended yet (ends %s)", c.Team.Key, c.Number, c.EndsAt.Format(dateLayout))
		}
		if len(cycles) > 0 && cycles[0].EndsAt.Sub(c.EndsAt) > 24*time.Hour {
			others = append(others, c)
			continue
		}
		cycles = append(cycles, c)
	}
	return cycles, others, nil
}

// tickets returns the user's tickets worked on in the cycle: the completed
// ones, plus those unfinished at close that had been started by then. Linear
// moves unfinished tickets to the next cycle, so they need their own list.
func (l *Linear) tickets(ctx context.Context, c *Cycle) ([]Ticket, error) {
	if c.CompletedAt == nil {
		return nil, fmt.Errorf("Linear has not closed %s cycle %.0f yet, so unfinished tickets are unknown. Try again later", c.Team.Key, c.Number)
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
