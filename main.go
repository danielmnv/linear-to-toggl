// Command toggl-track-automation fills Toggl Track with time entries for the
// Linear tickets assigned to you in the cycle that just ended.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	_ "time/tzdata"
)

// recent is how long after its end a cycle is still picked up automatically.
// The job runs weekly, so each cycle is picked up once.
const recent = 7 * 24 * time.Hour

func main() {
	dryRun := flag.Bool("dry-run", false, "show the entries without writing them")
	day := flag.String("date", "", "any day inside the cycle, as YYYY-MM-DD (default: the cycle that ended in the last 7 days)")
	configPath := flag.String("config", "config.json", "config file")
	flag.Parse()

	app := &App{
		Linear: &Linear{URL: "https://api.linear.app/graphql", Key: os.Getenv("LINEAR_API_KEY"), HTTP: &http.Client{Timeout: 30 * time.Second}},
		Toggl:  &Toggl{URL: "https://api.track.toggl.com/api/v9", Token: os.Getenv("TOGGL_API_TOKEN"), HTTP: &http.Client{Timeout: 30 * time.Second}, Sleep: time.Sleep},
		Out:    os.Stdout,
		Now:    time.Now(),
	}
	err := func() error {
		if app.Linear.Key == "" || app.Toggl.Token == "" {
			return errors.New("LINEAR_API_KEY and TOGGL_API_TOKEN must be set")
		}
		cfg, err := loadConfig(*configPath)
		if err != nil {
			return err
		}
		app.Config = cfg
		var date *time.Time
		if *day != "" {
			d, err := time.Parse(dateLayout, *day)
			if err != nil {
				return fmt.Errorf("--date must look like 2026-12-01, got %q", *day)
			}
			d = d.Add(12 * time.Hour) // midday, so time zones can't shift it to another day
			date = &d
		}
		return app.run(context.Background(), date, *dryRun)
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type App struct {
	Config *Config
	Linear *Linear
	Toggl  *Toggl
	Out    io.Writer
	Now    time.Time
}

func (a *App) run(ctx context.Context, date *time.Time, dryRun bool) error {
	teams, err := a.Linear.teams(ctx, a.Config.TeamKeys)
	if err != nil {
		return err
	}
	cycles, others, err := a.Linear.pastCycles(ctx, teams, date, a.Now)
	if err != nil {
		return err
	}
	if len(cycles) == 0 && date != nil {
		return fmt.Errorf("no cycle contains %s", date.Format(dateLayout))
	}
	if len(cycles) == 0 || (date == nil && a.Now.Sub(cycles[0].EndsAt) >= recent) {
		fmt.Fprintln(a.Out, "No cycle ended in the last 7 days. Nothing to do.")
		return nil
	}
	main := cycles[0]
	teamLoc, err := time.LoadLocation(main.Team.Timezone)
	if err != nil {
		return fmt.Errorf("linear team timezone: %w", err)
	}
	days := workdays(main.StartsAt, main.EndsAt, teamLoc, a.Config.skip)
	fmt.Fprintf(a.Out, "Cycle %s to %s, %d workdays\n", main.StartsAt.In(teamLoc).Format(dateLayout),
		main.EndsAt.Add(-time.Second).In(teamLoc).Format(dateLayout), len(days))
	for _, c := range others {
		fmt.Fprintf(a.Out, "Warning: skipped %s cycle %.0f, it ended on a different date (%s)\n", c.Team.Key, c.Number, c.EndsAt.Format(dateLayout))
	}
	if len(days) == 0 {
		fmt.Fprintln(a.Out, "Every workday is in skipDates. Nothing to do.")
		return nil
	}

	var tickets []Ticket
	for _, c := range cycles {
		found, err := a.Linear.tickets(ctx, &c)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.Out, "  %s cycle %.0f: %d tickets\n", c.Team.Key, c.Number, len(found))
		for _, t := range found {
			if !slices.ContainsFunc(tickets, func(x Ticket) bool { return x.Identifier == t.Identifier }) {
				tickets = append(tickets, t)
			}
		}
	}
	if len(tickets) == 0 {
		return errors.New("no completed or started tickets assigned to you in this cycle")
	}

	me, err := a.Toggl.profile(ctx)
	if err != nil {
		return err
	}
	workspace := a.Config.WorkspaceID
	if workspace == 0 {
		workspace = me.DefaultWorkspaceID
	}
	if me.Timezone == "" {
		return errors.New("your Toggl profile has no timezone")
	}
	loc, err := time.LoadLocation(me.Timezone)
	if err != nil {
		return fmt.Errorf("toggl timezone: %w", err)
	}
	projects, err := a.Toggl.projects(ctx, workspace)
	if err != nil {
		return err
	}
	target, err := resolveProjects(a.Config, tickets, projects)
	if err != nil {
		return err
	}
	first, _ := time.ParseInLocation(dateLayout, days[0], loc)
	last, _ := time.ParseInLocation(dateLayout, days[len(days)-1], loc)
	// Start a day early to catch entries that run past midnight, and go back up
	// to 60 days to see what carried-over tickets got in earlier cycles.
	from := first.AddDate(0, 0, -1)
	for _, t := range tickets {
		if t.StartedAt != nil && t.StartedAt.Before(from) {
			from = *t.StartedAt
		}
	}
	if oldest := a.Now.AddDate(0, 0, -60); from.Before(oldest) {
		from = oldest
	}
	if needed := first.AddDate(0, 0, -1); from.After(needed) {
		from = needed
	}
	existing, err := a.Toggl.entries(ctx, from, last.AddDate(0, 0, 1), a.Now)
	if err != nil {
		return err
	}

	result, err := plan(a.Config, days, loc, tickets, existing)
	if err != nil {
		return err
	}
	planned := result.Planned
	a.report(days, tickets, result, target)
	if len(planned) == 0 {
		fmt.Fprintln(a.Out, "Nothing to add. 0 new entries.")
		return nil
	}
	if dryRun {
		fmt.Fprintln(a.Out, "Dry run: nothing was written.")
		return nil
	}
	for i, p := range planned {
		if i > 0 {
			a.Toggl.Sleep(time.Second) // Toggl asks for about 1 request per second
		}
		if err := a.Toggl.create(ctx, workspace, target[p.Ticket.Identifier].ID, p); err != nil {
			return fmt.Errorf("wrote %d of %d entries, run again to add the rest: %w", i, len(planned), err)
		}
	}
	fmt.Fprintf(a.Out, "Wrote %d entries.\n", len(planned))
	return nil
}

func (a *App) report(days []string, tickets []Ticket, result *Result, target map[string]Project) {
	minutes := map[string]int{}
	perDay := map[string]int{}
	total := 0
	for _, p := range result.Planned {
		minutes[p.Ticket.Identifier] += p.Minutes
		perDay[p.Start.Format(dateLayout)] += p.Minutes
		total += p.Minutes
	}
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "\nTICKET\tPOINTS\tMAX\tNEW HOURS\tTOGGL PROJECT\tTITLE")
	for i, t := range tickets {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", t.Identifier, estimateKey(t.Estimate), hours(result.Limits[i]),
			hours(minutes[t.Identifier]), target[t.Identifier].Name, t.Title)
	}
	fmt.Fprintln(w, "\nDAY\tSTART\tHOURS\tTICKET\tDAY TOTAL (NEW)")
	day := ""
	for _, p := range result.Planned {
		key, sum := p.Start.Format(dateLayout), ""
		if key != day {
			day, sum = key, hours(perDay[key])
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.Start.Format("Mon 2006-01-02"), p.Start.Format("15:04"), hours(p.Minutes), p.Ticket.Identifier, sum)
	}
	w.Flush()
	fmt.Fprintf(a.Out, "\nTotal new: %s in %d entries\n", hours(total), len(result.Planned))

	missing := 0
	for i, m := range result.Missing {
		if m == 0 {
			continue
		}
		if missing == 0 {
			fmt.Fprintln(a.Out, "\nStill missing, add these yourself:")
		}
		missing += m
		d, _ := time.Parse(dateLayout, days[i])
		fmt.Fprintf(a.Out, "  %s  %s\n", d.Format("Mon 2006-01-02"), hours(m))
	}
	if missing > 0 {
		fmt.Fprintf(a.Out, "  Total           %s\n", hours(missing))
	}

	var noHours []string
	for i, t := range tickets {
		if limit, _ := a.Config.maxMinutes(t); limit >= 5*a.Config.dayMinutes {
			fmt.Fprintf(a.Out, "Warning: %s is estimated at a full week or more, consider breaking it up\n", t.Identifier)
		}
		if minutes[t.Identifier] == 0 && result.Limits[i] > 0 {
			noHours = append(noHours, t.Identifier)
		}
	}
	if len(noHours) > 0 {
		fmt.Fprintf(a.Out, "\nNo new hours, because the days they were open are already full or logged:\n  %s\n", strings.Join(noHours, ", "))
	}
	fmt.Fprintln(a.Out)
}

func hours(minutes int) string {
	return fmt.Sprintf("%d:%02d", minutes/60, minutes%60)
}
