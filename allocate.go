package main

import (
	"math"
	"slices"
	"strings"
	"time"
)

const (
	autoTag = "linear-auto"
	// quantum is the rounding step, in minutes.
	quantum = 15
)

type Ticket struct {
	Identifier  string
	Title       string
	Estimate    float64
	Project     string // Linear project name, empty if none
	StartedAt   *time.Time
	CompletedAt *time.Time
}

// weight treats a missing or zero estimate as 1 point.
func (t Ticket) weight() float64 {
	if t.Estimate <= 0 {
		return 1
	}
	return t.Estimate
}

// Entry is a time entry, either already in Toggl or planned.
type Entry struct {
	Description string
	Start, Stop time.Time
	Tags        []string
}

func (e Entry) identifier() string {
	id, _, _ := strings.Cut(e.Description, " ")
	return id
}

type Planned struct {
	Ticket  Ticket
	Start   time.Time
	Minutes int
}

// workdays lists Mon-Fri dates in [start, end), read in loc, without skipped dates.
func workdays(start, end time.Time, loc *time.Location, skip map[string]bool) []string {
	first := start.In(loc)
	last := end.Add(-time.Second).In(loc).Format(dateLayout)
	var days []string
	for d := time.Date(first.Year(), first.Month(), first.Day(), 12, 0, 0, 0, time.UTC); ; d = d.AddDate(0, 0, 1) {
		key := d.Format(dateLayout)
		if key > last {
			return days
		}
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday || skip[key] {
			continue
		}
		days = append(days, key)
	}
}

// split divides total minutes by ticket weight in quantum steps. The result
// always adds up to total: leftover steps go to the largest remainders, and
// minutes below one step go to the heaviest ticket.
func split(total int, tickets []Ticket) []int {
	out := make([]int, len(tickets))
	if len(tickets) == 0 || total <= 0 {
		return out
	}
	sum, heaviest := 0.0, 0
	for i, t := range tickets {
		sum += t.weight()
		if t.weight() > tickets[heaviest].weight() {
			heaviest = i
		}
	}
	steps := total / quantum
	left := steps
	remainders := make([]float64, len(tickets))
	order := make([]int, len(tickets))
	for i, t := range tickets {
		share := float64(steps) * t.weight() / sum
		whole := math.Floor(share + 1e-9)
		out[i] = int(whole) * quantum
		remainders[i] = share - whole
		left -= int(whole)
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case remainders[a] > remainders[b]+1e-9:
			return -1
		case remainders[b] > remainders[a]+1e-9:
			return 1
		}
		return 0
	})
	for i := 0; i < left; i++ {
		out[order[i%len(order)]] += quantum
	}
	out[heaviest] += total % quantum
	return out
}

type span struct{ from, to int } // minutes after local midnight

// dayState holds what is already logged on one workday.
type dayState struct {
	date  time.Time // local midnight
	busy  []span
	other int // minutes not created by this tool for the current tickets
	auto  int // minutes this tool already logged for the current tickets
}

// clip returns the part of e inside the day as wall-clock minutes, plus its duration.
func (d dayState) clip(e Entry) (span, int, bool) {
	next := d.date.AddDate(0, 0, 1)
	start, stop := e.Start.In(d.date.Location()), e.Stop.In(d.date.Location())
	if start.Before(d.date) {
		start = d.date
	}
	if stop.After(next) {
		stop = next
	}
	if !stop.After(start) {
		return span{}, 0, false
	}
	s := span{start.Hour()*60 + start.Minute(), 24 * 60}
	if stop.Before(next) {
		s.to = stop.Hour()*60 + stop.Minute()
		if stop.Second() > 0 {
			s.to++
		}
	}
	return s, int(stop.Sub(start).Round(time.Minute) / time.Minute), true
}

// gaps lists free time from startMinutes until midnight.
func (d dayState) gaps(startMinutes int) []span {
	busy := slices.Clone(d.busy)
	slices.SortFunc(busy, func(a, b span) int { return a.from - b.from })
	var out []span
	at := startMinutes
	for _, b := range busy {
		if b.from-at >= quantum {
			out = append(out, span{at, b.from})
		}
		at = max(at, b.to)
	}
	if 24*60-at >= quantum {
		out = append(out, span{at, 24 * 60})
	}
	return out
}

// plan works out which entries are missing so every workday reaches the daily
// target. Time already logged is kept: entries this tool made for the same
// tickets count toward each ticket's share, and everything else reduces the
// time available to share out.
func plan(cfg *Config, days []string, loc *time.Location, tickets []Ticket, existing []Entry) []Planned {
	tickets = slices.Clone(tickets)
	slices.SortStableFunc(tickets, compareTickets)
	index := map[string]int{}
	for i, t := range tickets {
		index[t.Identifier] = i
	}

	logged := make([]int, len(tickets))
	states := make([]dayState, 0, len(days))
	total := 0
	for _, key := range days {
		date, _ := time.ParseInLocation(dateLayout, key, loc)
		d := dayState{date: date}
		for _, e := range existing {
			s, minutes, ok := d.clip(e)
			if !ok {
				continue
			}
			d.busy = append(d.busy, s)
			if i, mine := index[e.identifier()]; mine && slices.Contains(e.Tags, autoTag) {
				d.auto += minutes
				logged[i] += minutes
			} else {
				d.other += minutes
			}
		}
		total += max(0, cfg.dayMinutes-d.other)
		states = append(states, d)
	}

	remaining := split(total, tickets)
	for i := range remaining {
		remaining[i] = max(0, remaining[i]-logged[i])
	}

	var out []Planned
	cur := 0
	for _, d := range states {
		free := cfg.dayMinutes - d.other - d.auto
		for _, g := range d.gaps(cfg.startMinutes) {
			for free > 0 && g.from < g.to {
				for cur < len(tickets) && remaining[cur] == 0 {
					cur++
				}
				if cur == len(tickets) {
					return out
				}
				n := min(free, g.to-g.from, remaining[cur])
				y, m, day := d.date.Date()
				out = append(out, Planned{tickets[cur], time.Date(y, m, day, 0, g.from, 0, 0, loc), n})
				g.from += n
				free -= n
				remaining[cur] -= n
			}
		}
	}
	return out
}

// compareTickets sorts by start date, then completion date, then identifier.
func compareTickets(a, b Ticket) int {
	when := func(t Ticket) time.Time {
		if t.StartedAt != nil {
			return *t.StartedAt
		}
		if t.CompletedAt != nil {
			return *t.CompletedAt
		}
		return time.Time{}
	}
	if c := when(a).Compare(when(b)); c != 0 {
		return c
	}
	return strings.Compare(a.Identifier, b.Identifier)
}
