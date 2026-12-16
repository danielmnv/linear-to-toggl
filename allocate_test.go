package main

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	c := &Config{HoursPerDay: 8, DayStart: "09:00", FallbackProject: "General Backlog",
		EstimateHours: map[string]float64{"none": 1, "1": 1, "2": 4, "3": 16, "5": 40}}
	if err := c.prepare(); err != nil {
		t.Fatal(err)
	}
	return c
}

// ticket builds a ticket open between two dates. Empty dates are left unset.
func ticket(id string, estimate float64, started, completed string) Ticket {
	at := func(day string) *time.Time {
		if day == "" {
			return nil
		}
		d, err := time.Parse(dateLayout, day)
		if err != nil {
			panic(err)
		}
		d = d.Add(18 * time.Hour) // midday in Chicago
		return &d
	}
	return Ticket{Identifier: id, Title: "Title " + id, Estimate: estimate, StartedAt: at(started), CompletedAt: at(completed)}
}

func mustPlan(t *testing.T, cfg *Config, days []string, loc *time.Location, tickets []Ticket, existing []Entry) *Result {
	t.Helper()
	r, err := plan(cfg, days, loc, tickets, existing)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// asEntries turns a plan into what Toggl would return after writing it.
func asEntries(planned []Planned) []Entry {
	var out []Entry
	for _, p := range planned {
		out = append(out, Entry{
			Description: p.Ticket.Identifier + " " + p.Ticket.Title,
			Start:       p.Start.UTC(),
			Stop:        p.Start.Add(time.Duration(p.Minutes) * time.Minute).UTC(),
			Tags:        []string{autoTag},
		})
	}
	return out
}

func totals(entries []Entry, loc *time.Location) (byDay, byTicket map[string]int) {
	byDay, byTicket = map[string]int{}, map[string]int{}
	for _, e := range entries {
		m := int(e.Stop.Sub(e.Start) / time.Minute)
		byDay[e.Start.In(loc).Format(dateLayout)] += m
		byTicket[e.identifier()] += m
	}
	return
}

func checkNoOverlap(t *testing.T, entries []Entry) {
	t.Helper()
	s := slices.Clone(entries)
	slices.SortFunc(s, func(a, b Entry) int { return a.Start.Compare(b.Start) })
	for i := 1; i < len(s); i++ {
		if s[i].Start.Before(s[i-1].Stop) {
			t.Errorf("overlap: %q %s starts before %q stops %s", s[i].Description, s[i].Start, s[i-1].Description, s[i-1].Stop)
		}
	}
}

func TestWorkdays(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, loc)
	end := time.Date(2026, 12, 14, 0, 0, 0, 0, loc)
	days := workdays(start.UTC(), end.UTC(), loc, map[string]bool{"2026-12-08": true})
	want := []string{"2026-11-30", "2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04",
		"2026-12-07", "2026-12-09", "2026-12-10", "2026-12-11"}
	if !slices.Equal(days, want) {
		t.Errorf("got %v, want %v", days, want)
	}
}

func TestWorkdaysAcrossDaylightSaving(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	days := workdays(time.Date(2027, 3, 8, 0, 0, 0, 0, loc), time.Date(2027, 3, 22, 0, 0, 0, 0, loc), loc, nil)
	if len(days) != 10 || days[0] != "2027-03-08" || days[9] != "2027-03-19" {
		t.Errorf("got %v", days)
	}
}

var week = []string{"2026-12-07", "2026-12-08", "2026-12-09", "2026-12-10", "2026-12-11"}

func TestTicketsGetTheirMaximumAndGapsAreReported(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	tickets := []Ticket{
		ticket("E-1", 2, "2026-12-07", "2026-12-07"),
		ticket("E-2", 3, "2026-12-08", "2026-12-08"), // 16h allowed, but open for one day only
		ticket("E-3", 0, "", "2026-12-07"),           // no start date and no estimate
		ticket("E-4", 1, "2026-12-11", ""),
	}
	r := mustPlan(t, testConfig(t), week, loc, tickets, nil)
	entries := asEntries(r.Planned)
	checkNoOverlap(t, entries)
	byDay, byTicket := totals(entries, loc)
	if byTicket["E-1"] != 240 || byTicket["E-2"] != 480 || byTicket["E-3"] != 60 || byTicket["E-4"] != 60 {
		t.Errorf("minutes per ticket: %v", byTicket)
	}
	if byDay["2026-12-07"] != 300 || byDay["2026-12-08"] != 480 || byDay["2026-12-11"] != 60 {
		t.Errorf("minutes per day: %v", byDay)
	}
	if !slices.Equal(r.Missing, []int{180, 0, 480, 480, 420}) {
		t.Errorf("missing: %v", r.Missing)
	}
}

func TestTicketsShareTimeWhenThereIsNotEnough(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	tickets := []Ticket{ticket("E-1", 3, "2026-12-07", ""), ticket("E-2", 3, "2026-12-07", "")}
	_, byTicket := totals(asEntries(mustPlan(t, testConfig(t), week[:2], loc, tickets, nil).Planned), loc)
	if byTicket["E-1"] != 480 || byTicket["E-2"] != 480 {
		t.Errorf("want an even share, got %v", byTicket)
	}
}

func TestLargeTicketDoesNotPushOutSmallOne(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	// Two crowded days followed by three with nothing open. The large ticket
	// closes first, so it is placed first.
	tickets := []Ticket{
		ticket("E-1", 3, "2026-12-07", "2026-12-08"),
		ticket("E-2", 0, "2026-12-07", "2026-12-08"),
		ticket("E-3", 2, "2026-12-07", "2026-12-08"),
	}
	r := mustPlan(t, testConfig(t), week, loc, tickets, nil)
	_, byTicket := totals(asEntries(r.Planned), loc)
	if byTicket["E-2"] < 45 || byTicket["E-3"] < 180 || byTicket["E-1"] < 705 {
		t.Errorf("want about 76%% of each maximum, got %v", byTicket)
	}
	if !slices.Equal(r.Missing, []int{0, 0, 480, 480, 480}) {
		t.Errorf("missing: %v", r.Missing)
	}
}

func TestHandLoggedTimeOnlyUsesUpTheDay(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, loc) }
	existing := []Entry{
		{Description: "E-1 Title E-1", Start: at(7, 9, 0), Stop: at(7, 14, 15)}, // more than its maximum
		{Description: "Standup", Start: at(8, 10, 0), Stop: at(8, 10, 37)},
		{Description: "Late deploy", Start: at(8, 23, 0), Stop: at(9, 1, 0)},
		{Description: "Day off", Start: at(10, 9, 0), Stop: at(10, 17, 0)},
	}
	tickets := []Ticket{ticket("E-1", 2, "2026-12-07", "2026-12-08"), ticket("E-2", 5, "2026-12-07", "")}
	r := mustPlan(t, testConfig(t), week, loc, tickets, existing)
	added := asEntries(r.Planned)
	checkNoOverlap(t, append(slices.Clone(added), existing...))
	byDay, byTicket := totals(added, loc)
	// The same hours logged on something else must give the same result.
	existing[0].Description = "Other work"
	_, unrelated := totals(asEntries(mustPlan(t, testConfig(t), week, loc, tickets, existing).Planned), loc)
	if byTicket["E-1"] == 0 || !maps.Equal(byTicket, unrelated) {
		t.Errorf("hand-logged time on E-1 changed its share: %v, want %v", byTicket, unrelated)
	}
	if byDay["2026-12-07"] != 165 || byDay["2026-12-08"] != 383 || byDay["2026-12-09"] != 420 || byDay["2026-12-10"] != 0 || byDay["2026-12-11"] != 480 {
		t.Errorf("new minutes per day: %v", byDay)
	}
}

func TestDaylightSavingKeepsWallClock(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	r := mustPlan(t, testConfig(t), []string{"2027-03-12", "2027-03-15"}, loc, []Ticket{ticket("E-1", 3, "2027-03-12", "")}, nil)
	p := r.Planned
	if len(p) != 2 || p[0].Start.UTC().Hour() != 15 || p[1].Start.UTC().Hour() != 14 {
		t.Errorf("want 09:00 local on both days, got %v", p)
	}
}

func TestCarriedOverTicketKeepsOneMaximum(t *testing.T) {
	cfg, loc := testConfig(t), mustLoc(t, "America/Chicago")
	tickets := []Ticket{ticket("E-1", 3, "2026-12-03", "")}
	before := asEntries(mustPlan(t, cfg, []string{"2026-12-03", "2026-12-04"}, loc, tickets, nil).Planned)[:1]
	r := mustPlan(t, cfg, week, loc, tickets, before)
	_, byTicket := totals(asEntries(r.Planned), loc)
	if byTicket["E-1"] != 480 || r.Limits[0] != 480 {
		t.Errorf("8h of 16h were used before, so 8h are left. Got %v, limit %v", byTicket, r.Limits)
	}
}

func TestEstimateHoursComeFromConfig(t *testing.T) {
	cfg, loc := testConfig(t), mustLoc(t, "America/Chicago")
	cfg.EstimateHours["2"] = 6
	_, byTicket := totals(asEntries(mustPlan(t, cfg, week, loc, []Ticket{ticket("E-1", 2, "2026-12-07", "")}, nil).Planned), loc)
	if byTicket["E-1"] != 360 {
		t.Errorf("got %v", byTicket)
	}
	_, err := plan(cfg, week, loc, []Ticket{ticket("E-8", 8, "2026-12-07", "")}, nil)
	if err == nil || !strings.Contains(err.Error(), "E-8 (8)") {
		t.Errorf("want an error naming the ticket, got %v", err)
	}
}

func TestConfigRejectsBadEstimates(t *testing.T) {
	for _, m := range []map[string]float64{nil, {"1": 1}, {"none": -1}, {"none": 1, "0": 1}, {"none": 1, "big": 8}, {"none": 1, "2.0": 4}} {
		c := testConfig(t)
		c.EstimateHours = m
		if c.prepare() == nil {
			t.Errorf("accepted %v", m)
		}
	}
}

// TestRules checks the rules on many random cycles, including a run that is
// interrupted after every possible number of entries.
func TestRules(t *testing.T) {
	cfg, loc := testConfig(t), mustLoc(t, "America/Chicago")
	rng := rand.New(rand.NewPCG(1, 2))
	estimates := []float64{0, 1, 2, 3, 5}
	for round := range 300 {
		var tickets []Ticket
		for i := range 1 + rng.IntN(12) {
			from := 5 + rng.IntN(8)
			started, completed := fmt.Sprintf("2026-12-%02d", from), fmt.Sprintf("2026-12-%02d", from+rng.IntN(5))
			if rng.IntN(5) == 0 {
				started = ""
			}
			if rng.IntN(5) == 0 {
				completed = ""
			}
			tickets = append(tickets, ticket(fmt.Sprintf("E-%d", i), estimates[rng.IntN(len(estimates))], started, completed))
		}
		var manual []Entry
		for day := 7; day <= 11; day++ {
			if rng.IntN(2) == 0 {
				start := time.Date(2026, 12, day, 8+rng.IntN(8), rng.IntN(60), 0, 0, loc)
				manual = append(manual, Entry{Description: "Meeting", Start: start, Stop: start.Add(time.Duration(1+rng.IntN(200)) * time.Minute)})
			}
		}
		full := mustPlan(t, cfg, week, loc, tickets, manual)
		auto := asEntries(full.Planned)
		checkNoOverlap(t, append(slices.Clone(auto), manual...))
		wantDay, wantTicket := totals(auto, loc)
		manualDay, _ := totals(manual, loc)
		for i, day := range week {
			if sum := wantDay[day] + manualDay[day] + full.Missing[i]; sum != 480 {
				t.Errorf("round %d: %s adds up to %d", round, day, sum)
			}
		}
		for _, tk := range tickets {
			if limit, _ := cfg.maxMinutes(tk); wantTicket[tk.Identifier] > limit {
				t.Errorf("round %d: %s got %d of %d", round, tk.Identifier, wantTicket[tk.Identifier], limit)
			}
		}
		for _, p := range full.Planned {
			first, last := p.Ticket.openDays(loc)
			if day := p.Start.Format(dateLayout); day < first || day > last {
				t.Errorf("round %d: %s got time on %s, open %s to %s", round, p.Ticket.Identifier, day, first, last)
			}
		}
		for n := 0; n <= len(auto); n++ {
			done := append(slices.Clone(auto[:n]), manual...)
			rest := asEntries(mustPlan(t, cfg, week, loc, tickets, done).Planned)
			if n == len(auto) && len(rest) > 0 {
				t.Errorf("round %d: second full run added %d entries", round, len(rest))
			}
			checkNoOverlap(t, append(slices.Clone(rest), done...))
			gotDay, gotTicket := totals(append(slices.Clone(auto[:n]), rest...), loc)
			if !maps.Equal(gotDay, wantDay) || !maps.Equal(gotTicket, wantTicket) {
				t.Errorf("round %d: rerun after %d entries gave %v %v, want %v %v", round, n, gotDay, gotTicket, wantDay, wantTicket)
			}
		}
	}
}

func TestConfigFileIsValid(t *testing.T) {
	if _, err := loadConfig("config.json"); err != nil {
		t.Error(err)
	}
}
