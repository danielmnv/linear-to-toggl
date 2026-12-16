package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const issueFmt = `{"identifier":%q,"title":"T","estimate":%s,"startedAt":%s,"completedAt":null,"state":{"type":%q},"project":%s}`

// fakeLinear serves three teams and the cycle Nov 30 - Dec 13, 2026 (Chicago).
func fakeLinear(t *testing.T) *httptest.Server {
	t.Helper()
	page := func(next bool, cursor string, issues ...string) string {
		return fmt.Sprintf(`{"data":{"cycle":{"list":{"nodes":[%s],"pageInfo":{"hasNextPage":%t,"endCursor":%q}}}}}`,
			strings.Join(issues, ","), next, cursor)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "lin_key" {
			http.Error(w, `{"errors":[{"message":"bad key"}]}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.Contains(body.Query, "viewer"):
			fmt.Fprint(w, `{"data":{"viewer":{"teams":{"nodes":[{"id":"t1","key":"ENG","name":"Eng","timezone":"America/Chicago"},{"id":"t2","key":"WEB","name":"Web","timezone":"America/Chicago"},{"id":"t3","key":"OPS","name":"Ops","timezone":"America/Chicago"}]}}}}`)
		case strings.Contains(body.Query, "cycles("):
			fmt.Fprint(w, `{"data":{"cycles":{"nodes":[
				{"id":"c1","number":41,"startsAt":"2026-11-16T06:00:00Z","endsAt":"2026-11-30T06:00:00Z","completedAt":"2026-11-30T06:00:05Z","team":{"id":"t1"}},
				{"id":"c2","number":42,"startsAt":"2026-11-30T06:00:00Z","endsAt":"2026-12-14T06:00:00Z","completedAt":"2026-12-14T06:00:05Z","team":{"id":"t1"}},
				{"id":"w9","number":9,"startsAt":"2026-11-30T05:00:00Z","endsAt":"2026-12-14T05:00:00Z","completedAt":"2026-12-14T05:00:05Z","team":{"id":"t2"}},
				{"id":"o3","number":3,"startsAt":"2026-11-23T06:00:00Z","endsAt":"2026-12-07T06:00:00Z","completedAt":"2026-12-07T06:00:05Z","team":{"id":"t3"}}]}}}`)
		case body.Variables["id"] == "w9":
			// ENG-1 is repeated to check that a ticket is counted once.
			fmt.Fprint(w, page(false, "",
				fmt.Sprintf(issueFmt, "WEB-1", "2", `"2026-12-02T15:00:00Z"`, "completed", "null"),
				fmt.Sprintf(issueFmt, "ENG-1", "5", `"2026-12-01T15:00:00Z"`, "completed", `{"name":"Checkout"}`)))
		case body.Variables["id"] != "c2":
			t.Errorf("read tickets of cycle %v", body.Variables["id"])
		case strings.Contains(body.Query, "uncompletedIssuesUponClose"):
			fmt.Fprint(w, page(false, "",
				fmt.Sprintf(issueFmt, "ENG-4", "2", `"2026-12-10T15:00:00Z"`, "started", "null"),
				fmt.Sprintf(issueFmt, "ENG-5", "2", "null", "unstarted", "null"),
				fmt.Sprintf(issueFmt, "ENG-6", "2", `"2026-12-10T15:00:00Z"`, "canceled", "null"),
				fmt.Sprintf(issueFmt, "ENG-7", "2", `"2026-12-15T15:00:00Z"`, "started", "null")))
		case body.Variables["after"] == nil:
			fmt.Fprint(w, page(true, "p2",
				fmt.Sprintf(issueFmt, "ENG-1", "5", `"2026-12-01T15:00:00Z"`, "completed", `{"name":"Checkout"}`),
				fmt.Sprintf(issueFmt, "ENG-2", "3", `"2026-12-01T15:00:00Z"`, "canceled", "null")))
		default:
			fmt.Fprint(w, page(false, "",
				fmt.Sprintf(issueFmt, "ENG-3", "null", `"2026-12-04T15:00:00Z"`, "completed", "null")))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type togglState struct {
	projects string
	entries  []map[string]any
	posts    int
	limited  bool // answer the second POST with a quota error once
}

func fakeToggl(t *testing.T, s *togglState) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "tog_key" || p != "api_token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.URL.Path == "/me":
			fmt.Fprint(w, `{"default_workspace_id":7,"timezone":"America/Chicago"}`)
		case r.URL.Path == "/workspaces/7/projects":
			fmt.Fprint(w, s.projects)
		case r.URL.Path == "/me/time_entries":
			json.NewEncoder(w).Encode(s.entries)
		case r.Method == http.MethodPost && r.URL.Path == "/workspaces/7/time_entries":
			s.posts++
			if s.limited && s.posts == 2 {
				w.Header().Set("X-Toggl-Quota-Remaining", "0")
				w.Header().Set("X-Toggl-Quota-Resets-In", "120")
				w.WriteHeader(http.StatusPaymentRequired)
				return
			}
			var e map[string]any
			json.NewDecoder(r.Body).Decode(&e)
			s.entries = append(s.entries, e)
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const goodProjects = `[{"id":10,"name":"checkout","active":true,"billable":true},{"id":20,"name":"General Backlog","active":true,"billable":null}]`

func newApp(t *testing.T, s *togglState, now time.Time) (*App, *bytes.Buffer, *[]time.Duration) {
	t.Helper()
	out := &bytes.Buffer{}
	slept := &[]time.Duration{}
	return &App{
		Config: testConfig(t),
		Linear: &Linear{URL: fakeLinear(t).URL, Key: "lin_key", HTTP: http.DefaultClient},
		Toggl: &Toggl{URL: fakeToggl(t, s).URL, Token: "tog_key", HTTP: http.DefaultClient,
			Sleep: func(d time.Duration) { *slept = append(*slept, d) }},
		Out: out,
		Now: now,
	}, out, slept
}

var monday = time.Date(2026, 12, 14, 15, 17, 0, 0, time.UTC)

func TestRunWritesCycleOnce(t *testing.T) {
	s := &togglState{projects: goodProjects, limited: true}
	app, out, slept := newApp(t, s, monday)
	if err := app.run(context.Background(), nil, false); err != nil {
		t.Fatal(err)
	}
	seconds := map[string]float64{}
	project := map[string]float64{}
	total := 0.0
	for _, e := range s.entries {
		id, _, _ := strings.Cut(e["description"].(string), " ")
		seconds[id] += e["duration"].(float64)
		project[id] = e["project_id"].(float64)
		if want := project[id] == 10; e["billable"] != want {
			t.Errorf("%s: billable is %v, want %v", id, e["billable"], want)
		}
		total += e["duration"].(float64)
	}
	if total != 49*3600 {
		t.Errorf("logged %v hours, want 49", total/3600)
	}
	// Points 5, none, 2, and 2 from the second team.
	if seconds["ENG-1"] != 40*3600 || seconds["ENG-3"] != 1*3600 || seconds["ENG-4"] != 4*3600 || seconds["WEB-1"] != 4*3600 || len(seconds) != 4 {
		t.Errorf("seconds per ticket: %v", seconds)
	}
	if project["ENG-1"] != 10 || project["ENG-3"] != 20 {
		t.Errorf("projects: %v", project)
	}
	if !strings.Contains(out.String(), "skipped OPS cycle 3") {
		t.Errorf("no warning about the team on another schedule:\n%s", out)
	}
	waited := false
	for _, d := range *slept {
		waited = waited || d == 125*time.Second
	}
	if !waited {
		t.Errorf("did not wait for the quota reset: %v", *slept)
	}

	before := len(s.entries)
	out.Reset()
	if err := app.run(context.Background(), nil, false); err != nil {
		t.Fatal(err)
	}
	if len(s.entries) != before || !strings.Contains(out.String(), "0 new entries") {
		t.Errorf("rerun wrote %d entries", len(s.entries)-before)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	s := &togglState{projects: goodProjects}
	app, out, _ := newApp(t, s, monday)
	if err := app.run(context.Background(), nil, true); err != nil {
		t.Fatal(err)
	}
	if s.posts != 0 || !strings.Contains(out.String(), "Total new: 49:00") || !strings.Contains(out.String(), "Total           31:00") {
		t.Errorf("posts=%d output:\n%s", s.posts, out)
	}
}

func TestOffWeekDoesNothing(t *testing.T) {
	s := &togglState{projects: goodProjects}
	app, out, _ := newApp(t, s, monday.AddDate(0, 0, 7))
	if err := app.run(context.Background(), nil, false); err != nil {
		t.Fatal(err)
	}
	if s.posts != 0 || !strings.Contains(out.String(), "Nothing to do") {
		t.Errorf("posts=%d output:\n%s", s.posts, out)
	}
}

func TestMissingProjectStopsBeforeWriting(t *testing.T) {
	s := &togglState{projects: `[]`}
	app, _, _ := newApp(t, s, monday)
	err := app.run(context.Background(), nil, false)
	if err == nil || !strings.Contains(err.Error(), "Checkout") || !strings.Contains(err.Error(), "General Backlog") {
		t.Errorf("want both missing projects listed, got %v", err)
	}
	if s.posts != 0 {
		t.Error("wrote entries despite missing projects")
	}
}

func TestProjectMap(t *testing.T) {
	cfg := testConfig(t)
	projects := []Project{{ID: 1, Name: "Web"}, {ID: 2, Name: "Web"}, {ID: 3, Name: "General Backlog"}}
	tickets := []Ticket{{Identifier: "E-1", Project: "Storefront"}}
	cfg.ProjectMap = map[string]string{"Storefront": "Web"}
	if _, err := resolveProjects(cfg, tickets, projects); err == nil {
		t.Error("want an error for two projects with the same name")
	}
	cfg.ProjectMap["Storefront"] = "2"
	got, err := resolveProjects(cfg, tickets, projects)
	if err != nil || got["E-1"].ID != 2 {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestPaidFeatureErrorIsNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer srv.Close()
	tg := &Toggl{URL: srv.URL, HTTP: http.DefaultClient, Sleep: func(time.Duration) {}}
	if _, err := tg.profile(context.Background()); err == nil || calls != 1 {
		t.Errorf("calls=%d err=%v", calls, err)
	}
}
