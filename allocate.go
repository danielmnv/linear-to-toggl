package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	autoTag = "linear-auto"
	// quantum is the rounding step for shares and the shortest usable gap, in minutes.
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

// openDays returns the first and last date the ticket was open, read in loc.
// A missing date means there is no limit on that side.
func (t Ticket) openDays(loc *time.Location) (first, last string) {
	first, last = "0000-00-00", "9999-99-99"
	if t.StartedAt != nil {
		first = t.StartedAt.In(loc).Format(dateLayout)
	}
	if t.CompletedAt != nil {
		last = t.CompletedAt.In(loc).Format(dateLayout)
	}
	return first, last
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

// assign decides how many minutes each ticket gets on each day. It returns a
// table indexed by day, then ticket. Tickets must be sorted by last open day. No
// ticket gets more than its limit or any time outside its open days.
//
// When days are too crowded for every maximum, all tickets grow together as a
// percentage of their maximum. A ticket stops growing when its open days have no
// room left, so a large ticket can't push a small one out.
func assign(days []string, free, limits []int, tickets []Ticket, loc *time.Location) [][]int {
	// fill places the targets day by day, tickets that close first going first.
	// If any placement fits all the targets, this one does.
	fill := func(targets []int) (table [][]int, fits bool) {
		left := slices.Clone(targets)
		for d, day := range days {
			row, room := make([]int, len(tickets)), free[d]
			for i, t := range tickets {
				if first, last := t.openDays(loc); day >= first && day <= last {
					row[i] = min(room, left[i])
					left[i] -= row[i]
					room -= row[i]
				}
			}
			table = append(table, row)
		}
		return table, !slices.ContainsFunc(left, func(n int) bool { return n > 0 })
	}

	targets := make([]int, len(tickets))
	stopped := make([]bool, len(tickets))
	for percent := 1; percent <= 100; percent++ {
		for i, limit := range limits {
			if stopped[i] {
				continue
			}
			before := targets[i]
			// Round up, so every ticket gets at least one step if there is room.
			steps := (limit*percent + 100*quantum - 1) / (100 * quantum)
			targets[i] = min(limit, steps*quantum)
			if targets[i] == before {
				continue
			}
			if _, fits := fill(targets); !fits {
				targets[i] = before
				stopped[i] = true
			}
		}
	}
	// Use up minutes smaller than one step, left by entries of odd length.
	for i, limit := range limits {
		for targets[i] < limit {
			targets[i]++
			if _, fits := fill(targets); !fits {
				targets[i]--
				break
			}
		}
	}
	table, _ := fill(targets)
	return table
}

type span struct{ from, to int } // minutes after local midnight

// dayState holds what is already logged on one workday.
type dayState struct {
	date time.Time // local midnight
	busy []span
	auto []int // minutes this tool already logged, per ticket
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

// Result is what plan decided.
type Result struct {
	Planned []Planned
	// Missing is the time each workday still lacks after Planned, in minutes.
	Missing []int
	// Limits is the most time each ticket could get in this cycle, in minutes,
	// in the order the tickets were given.
	Limits []int
}

// plan works out which entries to add. The full result is calculated as if this
// tool had never run on the cycle, then what it already logged is subtracted.
// That way an interrupted run can be repeated and ends up the same. Entries made
// by hand use up the day's time, but not the ticket's maximum.
func plan(cfg *Config, days []string, loc *time.Location, given []Ticket, existing []Entry) (*Result, error) {
	tickets := slices.Clone(given)
	slices.SortStableFunc(tickets, func(a, b Ticket) int { return compareTickets(a, b, loc) })
	index := map[string]int{}
	limits := make([]int, len(tickets))
	var unknown []string
	for i, t := range tickets {
		index[t.Identifier] = i
		limit, ok := cfg.maxMinutes(t)
		if !ok {
			unknown = append(unknown, fmt.Sprintf("%s (%s)", t.Identifier, estimateKey(t.Estimate)))
		}
		limits[i] = limit
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("these tickets have an estimate that is not in estimateHours, nothing was written: %s", strings.Join(unknown, ", "))
	}

	// A ticket carried over from another cycle has already used part of its maximum.
	outside := make([]int, len(tickets))
	for _, e := range existing {
		if i, mine := index[e.identifier()]; mine && slices.Contains(e.Tags, autoTag) && !slices.Contains(days, e.Start.In(loc).Format(dateLayout)) {
			outside[i] += int(e.Stop.Sub(e.Start).Round(time.Minute) / time.Minute)
		}
	}
	for i := range limits {
		limits[i] = max(0, limits[i]-outside[i])
	}

	states := make([]dayState, len(days))
	free := make([]int, len(days))
	left := slices.Clone(limits)
	for n, key := range days {
		date, err := time.ParseInLocation(dateLayout, key, loc)
		if err != nil {
			return nil, err
		}
		d := dayState{date: date, auto: make([]int, len(tickets))}
		free[n] = cfg.dayMinutes
		for _, e := range existing {
			s, minutes, ok := d.clip(e)
			if !ok {
				continue
			}
			d.busy = append(d.busy, s)
			if i, mine := index[e.identifier()]; mine && slices.Contains(e.Tags, autoTag) {
				d.auto[i] += minutes
				left[i] -= minutes
			} else {
				free[n] -= minutes
			}
		}
		free[n] = max(0, free[n])
		states[n] = d
	}

	res := &Result{Missing: make([]int, len(days)), Limits: make([]int, len(given))}
	for i, t := range given {
		res.Limits[i] = limits[index[t.Identifier]]
	}
	want := assign(days, free, limits, tickets, loc)
	for n, d := range states {
		room := free[n]
		for _, m := range d.auto {
			room -= m
		}
		room = max(0, room)
		gaps := d.gaps(cfg.startMinutes)
		for i := range tickets {
			need := max(0, min(want[n][i]-d.auto[i], left[i], room))
			for need > 0 && len(gaps) > 0 {
				g := &gaps[0]
				m := min(need, g.to-g.from)
				y, mon, day := d.date.Date()
				res.Planned = append(res.Planned, Planned{tickets[i], time.Date(y, mon, day, 0, g.from, 0, 0, loc), m})
				g.from += m
				need -= m
				left[i] -= m
				room -= m
				if g.from == g.to {
					gaps = gaps[1:]
				}
			}
		}
		res.Missing[n] = room
	}
	return res, nil
}

// compareTickets puts the ticket that closed first at the front, then the one
// that started first.
func compareTickets(a, b Ticket, loc *time.Location) int {
	aFirst, aLast := a.openDays(loc)
	bFirst, bLast := b.openDays(loc)
	return cmp.Or(cmp.Compare(aLast, bLast), cmp.Compare(aFirst, bFirst), cmp.Compare(a.Identifier, b.Identifier))
}
