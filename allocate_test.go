package main

import (
	"slices"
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
	c := &Config{HoursPerDay: 8, DayStart: "09:00", FallbackProject: "General Backlog"}
	if err := c.prepare(); err != nil {
		t.Fatal(err)
	}
	return c
}

func ticket(id string, estimate float64, started string) Ticket {
	s, err := time.Parse(dateLayout, started)
	if err != nil {
		panic(err)
	}
	return Ticket{Identifier: id, Title: "Title " + id, Estimate: estimate, StartedAt: &s}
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

func TestSplit(t *testing.T) {
	tickets := []Ticket{{Identifier: "A", Estimate: 3}, {Identifier: "B", Estimate: 5}, {Identifier: "C"}}
	for _, total := range []int{0, 15, 480, 4800, 4807} {
		got := split(total, tickets)
		sum := 0
		for _, m := range got {
			sum += m
		}
		if sum != total {
			t.Errorf("split(%d) = %v adds up to %d", total, got, sum)
		}
	}
	// 4800 minutes over 3+5+1 points, in 15-minute steps.
	if got := split(4800, tickets); !slices.Equal(got, []int{1605, 2670, 525}) {
		t.Errorf("got %v", got)
	}
	if got := split(960, []Ticket{{Estimate: 1}, {}}); !slices.Equal(got, []int{480, 480}) {
		t.Errorf("missing estimate should count as 1 point, got %v", got)
	}
}

func TestPlanFillsEveryDay(t *testing.T) {
	cfg := testConfig(t)
	loc := mustLoc(t, "America/Chicago")
	days := []string{"2026-12-07", "2026-12-08", "2026-12-09"}
	tickets := []Ticket{ticket("E-2", 5, "2026-12-08"), ticket("E-1", 3, "2026-12-07"), ticket("E-3", 0, "2026-12-09")}
	p := plan(cfg, days, loc, tickets, nil)
	byDay, _ := totals(asEntries(p), loc)
	for _, d := range days {
		if byDay[d] != 480 {
			t.Errorf("%s has %d minutes", d, byDay[d])
		}
	}
	if p[0].Ticket.Identifier != "E-1" || p[0].Start.Format("15:04") != "09:00" {
		t.Errorf("first entry should be the earliest ticket at 09:00, got %s at %s", p[0].Ticket.Identifier, p[0].Start)
	}
	checkNoOverlap(t, asEntries(p))
}

func TestPlanKeepsDaylightSavingWallClock(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	p := plan(testConfig(t), []string{"2027-03-12", "2027-03-15"}, loc, []Ticket{ticket("E-1", 1, "2027-03-12")}, nil)
	if len(p) != 2 || p[0].Start.UTC().Hour() != 15 || p[1].Start.UTC().Hour() != 14 {
		t.Errorf("want 09:00 local on both days, got %v", p)
	}
}

func TestPlanWorksAroundExistingEntries(t *testing.T) {
	cfg := testConfig(t)
	loc := mustLoc(t, "America/Chicago")
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, loc) }
	existing := []Entry{
		{Description: "Standup", Start: at(7, 10, 0), Stop: at(7, 10, 37)},
		{Description: "Day off", Start: at(8, 9, 0), Stop: at(8, 17, 0)},
		{Description: "Late deploy", Start: at(8, 23, 0), Stop: at(9, 1, 0)},
	}
	p := plan(cfg, []string{"2026-12-07", "2026-12-08", "2026-12-09"}, loc, []Ticket{ticket("E-1", 2, "2026-12-07"), ticket("E-2", 1, "2026-12-07")}, existing)
	all := append(asEntries(p), existing...)
	checkNoOverlap(t, all)
	byDay, _ := totals(asEntries(p), loc)
	if byDay["2026-12-07"] != 443 || byDay["2026-12-08"] != 0 || byDay["2026-12-09"] != 420 {
		t.Errorf("new minutes per day: %v", byDay)
	}
}

func TestRerunAddsOnlyWhatIsMissing(t *testing.T) {
	cfg := testConfig(t)
	loc := mustLoc(t, "America/Chicago")
	days := []string{"2026-12-07", "2026-12-08", "2026-12-09", "2026-12-10", "2026-12-11"}
	tickets := []Ticket{ticket("E-1", 3, "2026-12-07"), ticket("E-2", 5, "2026-12-08"), ticket("E-3", 0, "2026-12-09")}
	full := asEntries(plan(cfg, days, loc, tickets, nil))
	_, want := totals(full, loc)

	// Any interrupted run must be completed to the same result.
	for n := 0; n <= len(full); n++ {
		partial := slices.Clone(full[:n])
		rest := asEntries(plan(cfg, days, loc, tickets, partial))
		if n == len(full) && len(rest) != 0 {
			t.Errorf("complete cycle got %d more entries", len(rest))
		}
		all := append(partial, rest...)
		checkNoOverlap(t, all)
		byDay, byTicket := totals(all, loc)
		for _, d := range days {
			if byDay[d] != 480 {
				t.Errorf("after %d entries: %s has %d minutes", n, d, byDay[d])
			}
		}
		for id, m := range want {
			if byTicket[id] != m {
				t.Errorf("after %d entries: %s has %d minutes, want %d", n, id, byTicket[id], m)
			}
		}
	}
}

func TestEntriesForOtherTicketsAreKept(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	start := time.Date(2026, 12, 7, 9, 0, 0, 0, loc)
	existing := []Entry{{Description: "E-9 Reassigned later", Start: start, Stop: start.Add(3 * time.Hour), Tags: []string{autoTag}}}
	p := plan(testConfig(t), []string{"2026-12-07"}, loc, []Ticket{ticket("E-1", 1, "2026-12-07")}, existing)
	if len(p) != 1 || p[0].Minutes != 300 || p[0].Start.Format("15:04") != "12:00" {
		t.Errorf("got %+v", p)
	}
}

func TestConfigFileIsValid(t *testing.T) {
	if _, err := loadConfig("config.json"); err != nil {
		t.Error(err)
	}
}
