# Toggl Track automation

Fills Toggl Track with time entries for the Linear tickets assigned to you in the 2-week cycle that just ended.

## How hours are calculated

- Each workday (Mon-Fri) is filled up to `hoursPerDay`. Time already in Toggl counts toward it and is never changed.
- Hours are split by ticket estimate, in 15-minute steps. A missing or zero estimate counts as 1 point.
- Tickets from all your Linear teams are combined. A team whose cycle ended on a different date is skipped with a warning.
- Tickets included: completed in the cycle, or started but unfinished when it closed. Canceled, duplicate and never-started tickets are ignored.
- The Toggl project has the same name as the Linear project. Tickets with no project go to `General Backlog`.
- Entries are tagged `linear-auto`. Running again adds only what is missing.

The hours are estimates based on points, not measured time.

## Run it locally

Requires Go.

```sh
cp .env.example .env      # then fill in both keys
set -a; source .env; set +a

go run . --dry-run            # show entries for the cycle that just ended
go run .                      # write them
go run . --date 2026-12-01 --dry-run # the past cycle containing that day
go test ./...
```

## Settings (`config.json`)

| Setting | Meaning |
|---|---|
| `teamKeys` | Linear teams to include, such as `["FRO", "FDN"]`. Empty means all your teams |
| `workspaceId` | Toggl workspace ID. `0` uses your default workspace |
| `hoursPerDay`, `dayStart` | Daily target and time of the first entry |
| `skipDates` | Holidays and days off, such as `["2026-12-25"]` |
| `fallbackProject` | Toggl project for tickets with no Linear project |
| `projectMap` | Linear project name to Toggl project name or ID, when the names differ |

**Before each cycle ends, add holidays and days off to `skipDates`**, or log them in Toggl. Otherwise those days are filled with ticket hours.

## Automation

`.github/workflows/log-hours.yml` runs every Monday and writes only if a cycle ended in the last 7 days. It needs two repository secrets: `LINEAR_API_KEY` and `TOGGL_API_TOKEN`.

To run it by hand, open Actions > Log hours > Run workflow. Manual runs are dry runs unless you untick the box. Run logs show ticket titles, so keep the repository private.
