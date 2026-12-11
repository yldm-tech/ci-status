# ci-status

![The construction game with live GitHub Actions data](docs/showcase.gif)

A CI observatory for public GitHub projects. A poller pulls workflow runs
and sampled jobs from the GitHub Actions API into PostgreSQL, and an NSGo web
app turns them into a single-screen construction game: one building per
repository, live workers for running jobs, fires for failures, and a BUG boss
when a default branch stays red.

## Layout

- `cmd/server` — HTTP API, status page host, periodic sync scheduler
- `cmd/sync` — one-shot sync for local testing and demos
- `internal/github` — GitHub REST client with ETag, retry, and rate-limit handling
- `internal/ingest` — discovery, paginated run ingestion, budgets, telemetry
- `internal/store` — PostgreSQL storage and embedded migrations
- `internal/metrics` — success rate, percentiles, daily buckets
- `internal/api` — JSON API and static hosting
- `web` — independent NSGo app (Go to WebAssembly) for the web target
- `docker-compose.yml` — local PostgreSQL service

## Data model

| Table | Scope |
|---|---|
| `orgs` | organizations included in the metrics |
| `projects` | repositories, default branch, and repository sync state |
| `project_workflows` | CI workflows, selection, and per-workflow sync state |
| `ci_jobs` | sampled job names, conclusions, and durations per run |
| `ci_logs` | raw GitHub API payload for each run (jobs for failed runs) |
| `ci_metrics` | one derived row per run: status, conclusion, duration, and counters |
| `sync_runs` | one row per pull attempt (a `project` row for each project pass plus one per workflow): pages, requests, rows seen/inserted/updated, duration; a project's `last_sync` is its latest finished `project` row |

## Ingestion

Every sync tick discovers the configured org, keyed by GitHub's repository id so a renamed repository stays one project. A stored project the org's public listing no longer holds is checked on GitHub, and one that is private, deleted, out of sight or blocked by GitHub (a DMCA takedown answers `451`, a disabled repository `403 Repository access blocked`) is deleted together with its runs, jobs and sync rows, since everything stored is served publicly. The listing still holds a repository GitHub has blocked, marked `disabled`; discovery treats it as unlisted, so it is never stored, and one blocked after it was stored is removed the same way. GitHub answers the old name of a renamed or transferred repository with the repository under its new name, so a project whose name now answers with another repository id, or with the repository under another owner, is deleted the same way; this also removes a duplicate left by a rename before repository ids were stored. A rename within the org keeps the project and its runs. A repository that takes the name of a stored project with another repository id starts as a new project; the old one is moved aside and, on its next discovery or sync, is looked up by its repository id and either renamed to its current name or deleted when GitHub no longer has it public (a moved-aside project outside the discovered org, such as one added with `sync -project`, is handled the same way, and none of its runs are read under the moved-aside name). The same checks run when the daily repository read finds a project no longer public or no longer the same repository. The tick then syncs a bounded set of enabled projects, least recently synced first. Already-synced projects always keep their `SYNC_PROJECT_LIMIT` round-robin slots. Projects that have never been synced get up to three times `SYNC_PROJECT_LIMIT` extra slots per tick, plus any round-robin slots left unused, so a fresh deployment or a newly discovered repository is synced in the tick it appears rather than waiting its turn. A first sync in the scheduler fetches runs only and leaves job samples to the project's next sync, which keeps the burst cheap. A sync that GitHub rate-limits, primary or secondary limit, keeps the project's place in the queue, so it is retried next tick; no request is sent until GitHub's `Retry-After` or rate-limit reset has passed. Each project sync:

- takes a PostgreSQL advisory lock, so the server and the CLI cannot sync the
  same project at the same time;
- reads the repository's default branch and workflows once per day, and
  selects CI workflows by file path (`ci.yml`, `test.yml`, `tests.yml`,
  `check.yml`, `build.yml`, `lint.yml`) or by a name word (`ci`, `test`,
  `tests`, `check`, `build`, `lint`, `verify`); a project with no match
  selects none and the page says so; a workflow GitHub no longer lists is deselected;
- syncs each selected workflow through its own runs endpoint, with its own ETag and watermark, least recently synced workflow first;
- pages through runs until a short page, a page that reaches the workflow watermark, the newest 1,000 runs, or the page budget (default 3 pages per project per tick, shared by its workflows; a `304 Not Modified` costs nothing, and neither does the page re-read one above a resumed catch-up);
- re-reads stored runs that were still queued or running once newer runs have pushed them past the pages it reads, and stores the repository's queued and running runs, so long-queued runs and re-runs seen while queued or running get their final status (a re-run of a run below the pages read that starts and finishes between two syncs of its project keeps its earlier result); when a run is first seen on a later attempt, or seen on an attempt more than one past its stored one, or on a later attempt while its stored attempt had not completed, the attempts before it finished unseen, so each of their results is read from GitHub's run attempt endpoint (a few per project sync, the most recently re-run runs first, a run GitHub cannot answer now behind the others; only for attempts started within the last seven days) and kept, in attempt order, with the run's earlier results, including when another re-run comes before they are read; a stored unfinished run GitHub no longer has is dropped, and one that cannot be read now waits behind the others;
- upserts each run into `ci_logs` and `ci_metrics` under
  `(project_id, run_id)`, so repeated syncs do not duplicate rows;
- fetches jobs only for failed runs, capped per sync, to keep request counts
  bounded;
- records each attempt in `sync_runs`, keeping GitHub's API errors, rate-limit pauses and timeouts but storing any other error as `internal error` (the full error goes to the log), and advances the workflow's
  `last_synced_at` even when it fails, so one bad project cannot starve the
  others.

Jobs are sampled separately so the page can show a run's parts without one request per run: each workflow contributes the two newest runs per day over the sample window (14 days), failed runs, and runs that took more than twice the workflow's median duration, capped by `JOBS_PER_PROJECT` per sync. A run is read only once it has completed, so its jobs are final. A sampled run GitHub no longer has is dropped, with its run row. A run's jobs are stored once and marked in `ci_metrics.jobs_fetched_at`; a re-run is read again, however old the run is. Once a run's jobs are stored, its start and duration are taken from its first job start, which leaves out the time it waited for a runner. The duration of a run whose jobs have not been read runs from GitHub's `run_started_at` and so still includes that wait; reading unusually long runs keeps a long wait from passing as a slow build.

The observatory uses selected workflows only. Workflow-scoped paging also keeps the newest 1,000 runs of a CI workflow instead of sharing the repository-wide limit with triage and deployment workflows. The selection is stored in `project_workflows.selected`; update it there to add or remove a workflow. A selection changed there is kept when the workflows are read again, unless GitHub no longer lists the workflow.

The GitHub runs listing exposes at most about 1,000 recent runs. The MVP does not backfill further back than that; the watermark keeps new runs flowing. A project sync that fails or hits its time or page budget still stores the pages it finished and records where it stopped; the watermark only advances once the listing has been read down to it, and the next attempt resumes one page above the first unread page instead of re-reading the same pages, so runs pulled up a page by deleted newer runs are not skipped. That page above is taken whenever a page of budget is left for the first unread page and is not charged to the budget. The server uses `SYNC_TIMEOUT` per project; the CLI defaults to a 5 minute budget for backfills.

## API

| Endpoint | Purpose |
|---|---|
| `GET /api/healthz` | database liveness |
| `GET /api/status?days=1` | overall banner, window totals, sync freshness, stored counts; `last_sync` is the newest finished project pass, and `ingestion_healthy` holds when it started within three `SYNC_INTERVAL` ticks (at least 15 minutes) and fewer than half of the projects whose latest pass started in that span failed it (passes of repositories without selected workflows, which call no GitHub endpoint, are not counted), so one repository GitHub keeps refusing does not mark ingestion unhealthy |
| `GET /api/projects?days=1` | per-project window stats, 30-day buckets, CI workflows, job durations, last run |
| `GET /api/projects/{id}/metrics?days=30` | daily buckets and stats for one project |
| `GET /api/projects/{id}/runs?limit=20&offset=0` | recent runs for one project |
| `GET /api/runs?limit=20` | latest runs across projects |
| `GET /api/syncs?limit=20` | pull telemetry |
| `GET /api/observatory?days=7` | readouts, 24h pulse and lanes, anatomy, findings, what-if levers, ledger, and the game aggregate |
| `GET /robots.txt` | lets crawlers index the page but not `/api/`, and names the sitemap |
| `GET /sitemap.xml` | the page's canonical URL |

The page's description, Open Graph and Twitter card tags, share image (`web/assets/Share.jpg`) and canonical URL come from `web` in `web/nsgo.yaml`; `robots.txt` and `sitemap.xml` take the site URL from the canonical link `nsgo build` writes into `index.html`, so a deployment on another domain changes `web.url` alone, and without it the sitemap is not served.

The observatory window is seven days. Readouts: runs per day, runner-hours
per day, and the 24-hour average and peak concurrency. Concurrency is computed
from the start and end of stored runs, re-runs of older runs included, with runs still in progress counted up to
now, except in archived or disabled repositories, which are no longer synced; the pulse curve buckets the last 24
hours into ten-minute averages. Lanes sample runs from the four busiest
workflows. Anatomy and the ledger aggregate completed runs by repository and
workflow. Findings are generated from the top consumer, never-success
workflows, duration regressions, cancellation share, and peak-to-average
concurrency; the top-consumer and top-three findings fire only when the share stands well above an even split across the workflows. Every figure, the game included, counts only the repositories of `DEMO_ORG`. Platform entries come from job names and runner names; jobs with
no platform token default to Linux; their shares are of sampled job time. Job sampling and run concurrency are
labeled as sampled where they are partial.

`game` adds the page view of the same window: per-repository level, streak,
last 14 conclusions, current workflows, running and queued counts (archived and disabled repositories, no longer synced, never count as running), a
repository BUG boss, with the branch it sits on, from the latest default-branch failure that no default-branch success of the same or a newer run has fixed yet (a workflow that has not failed again for seven days stops counting; pull request runs never count, even from a branch named like the default branch; a re-run keeps the results of every attempt it replaced, read from GitHub when attempts finished between two syncs (for re-runs started within the last seven days), so re-running the failed run keeps the boss while it runs and kills it when it passes, and a later re-run keeps that kill), the peace banner's start (the last time a boss was killed, cleared or expired), today's runs,
success rate and median duration, quest progress, the best combo, and a 7×24
heat grid. The page computes no statistics of its own; it renders this block.

## Frontend

`web` is an NSGo app module. Its `go.mod` requires the NSGo module and pins
`github.com/nsgo-dev/nsgo/cmd/nsgo` as a tool, so `go tool nsgo` builds the
project's exact version without a global install. The app fetches the API
from its own origin and refreshes every 30 seconds.

The page is one full-screen construction site in the GitHub dark palette.
The top bar carries the organization level and XP, the current combo, the
clock, and either the BUG boss or a peace banner. The left panel lists every
active repository with its level, streak, BUG badge, and a 14-segment health
bar. The canvas behind the HUD draws an isometric building per repository,
with height from level, lit windows, workers on running sites, fire on failed
sites, and a heat grid for the last seven days on the ground. The right panel
streams the latest successful and failed runs. The bottom bar shows four daily
quests derived from the same runs plus today's volume, running jobs, and the
best combo.

Click a repository row or a building to open its detail card: recent success
rate, average duration, streak, running workers, pipeline states, and recent
runs. The left, right, and bottom panels collapse independently, and the eye
button hides the whole HUD to leave only the city. The game aggregate refreshes
with the API every 30 seconds.

The web target writes `web/dist/ci-status-<version>-web`; `make web-build`
links it as `web/dist/site`, which the Go server serves. Hashed assets are
cached as immutable, `index.html` and `nsgo.json` are revalidated by a content ETag, and
`.br`/`.gz` files are served with their `Content-Encoding` when the browser
accepts them.

The build output is about 30 MB, mostly WebAssembly; the browser downloads it
once. NSGo's web target is an app platform, not a static site generator: the
page is one app entry, as this dashboard needs.

## Quick start

Prerequisites: Go 1.27.4+ and Docker (OrbStack or Docker Desktop). No Node
installation is needed; the first build downloads the pinned NSGo module.

```sh
cp .env.example .env
# Set POSTGRES_PASSWORD in .env and the password value in DATABASE_URL.
docker compose up -d
make migrate
GITHUB_TOKEN=$(gh auth token) make sync-demo
make dev
```

Open http://localhost:8099. `make dev` builds the NSGo web app and serves it
from the Go server. Use `make sync-project PROJECT=owner/repo` for a single
repository.

The sync command looks a `-project` name up on GitHub and stores it under GitHub's spelling and archived state, so any letter case finds the existing project; a private repository is refused and nothing is stored. `-org` discovers that org and syncs only its projects; `-all` syncs every enabled project with no cap. Ctrl-C or SIGTERM stops the sync in progress after it records its outcome and the pages it stored; any sync error, including a project skipped because another sync holds its lock, makes the command exit 1; a malformed `-project` name exits 2 before anything is opened or synced; and `-json` keeps stdout to the JSON results.

## Checks

```sh
make build
make test
make web-build
make web-test
```

`make test` and `make web-test` do not need a database, network, or token.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `DATABASE_URL` | — | PostgreSQL connection string |
| `GITHUB_TOKEN` | empty | required for sync; anonymous access is too limited |
| `ADDR` | `:8099` | HTTP listen address |
| `SYNC_INTERVAL` | `5m` | scheduler tick |
| `SYNC_PROJECT_LIMIT` | `6` | projects synced per tick; never-synced projects get up to 3x this many extra slots |
| `SYNC_MAX_PAGES` | `3` | page budget per project per sync |
| `SYNC_TIMEOUT` | `60s` | time budget per project sync |
| `JOBS_PER_PROJECT` | `6` | job sample budget per workflow per sync |
| `DEMO_ORG` | `yldm-tech` | org discovered by the scheduler and `make sync-demo`, and shown by the observatory |
| `ALLOW_PRIVATE_REPOS` | `false` | store and serve the org's private and internal repositories too; see [Private repositories](#private-repositories) |
| `WEB_DIR` | `web/dist/site` | built NSGo app directory |

Step-level timings inside a job and every run's jobs are intentionally out of
scope; the sample gives recent parts and a trend without one request per run.

The token is read from the environment only. It is never written to the
database, logs, or the page. PostgreSQL binds to `127.0.0.1` only.

## Private repositories

By default only public repositories are stored, because everything stored is served by the page and the API without authentication. `ALLOW_PRIVATE_REPOS=true` lifts that for an instance whose CI runs in private repositories: discovery lists every repository the token can see, a private or internal repository is stored and synced instead of refused, and one that drops out of the listing is kept while GitHub still answers it. A repository GitHub answers 404, 451 or `403 Repository access blocked` for is still removed.

The instance itself does not authenticate anyone, so turn this on only behind an access gate such as Cloudflare Access, and give it a token that can read those repositories (a fine-grained token owned by the org with Actions: read and Metadata: read). With it on, `robots.txt` disallows every path, there is no sitemap, every response carries `X-Robots-Tag: noindex, nofollow`, and API responses carry `Cache-Control: private, no-store`.

## Deployment

`docker build .` produces one image that serves the API and the built web app from the same origin, so the frontend needs no API address or CORS. The server runs migrations at startup; the image also carries the sync command as `ci-status-sync`. It runs as UID 10001 and works with a read-only root filesystem.

Every push to `master` that passes the tests publishes `ghcr.io/yldm-tech/ci-status:0.1.<run number>` (see `.github/workflows/release.yml`). The public instance at `https://ci.nsgo.dev` runs on the yldm k3s cluster, which picks up the newest tag on its own.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities through
[SECURITY.md](SECURITY.md), never in a public issue.

## License

Copyright 2026 nsgo-dev. [Apache License 2.0](LICENSE), following NSGo.
The web build includes NSGo; see [NOTICE](NOTICE) and NSGo's own NOTICE for
the third-party works it lists.
