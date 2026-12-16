# FocusMatrix

A lightweight, self-hosted weighted Eisenhower Matrix and ADHD-oriented task execution system written in Go and SQLite, bundled with an embedded single-page UI and an OpenAI-compatible AI proxy.

---

## Architecture

```text
Browser (web/index.html)
  ├── Static UI (Tailwind CDN + Vanilla JS + localStorage offline fallback)
  ├── REST JSON API (/api/*) ──► Go HTTP Server (main.go) ──► SQLite (modernc.org/sqlite, CGO-free)
  └── AI Requests
        ├── Remote endpoints (DeepSeek, OpenAI, OpenRouter) ──► /api/ai/proxy (avoids CORS)
        └── Local endpoints (localhost / 127.0.0.1: Ollama, LM Studio) ──► Direct browser fetch
```

### Design Decisions

- **Single self-contained binary**: Static assets in `web/` are embedded via `//go:embed web/*`. At runtime, `./web` is served if present locally (for development); otherwise the embedded filesystem is used. The working directory (`.`) is never served over HTTP so local `.db` files and configuration are never exposed.
- **SQLite concurrency safety**: Uses `modernc.org/sqlite` (`CGO_ENABLED=0`) configured with `SetMaxOpenConns(1)`, `PRAGMA busy_timeout = 5000`, `PRAGMA journal_mode = WAL`, and `PRAGMA foreign_keys = ON`. Multi-step state transitions (task completion toggles, Q4 delete bonuses, highlight completion, JSON backup import) execute inside explicit SQLite transactions.
- **Idempotent schema migrations**: `initSchema` inspects columns via `PRAGMA table_info` before running `ALTER TABLE` migrations, preserving compatibility with older `focus_matrix.db` files.

---

## Decision Scoring & Gamification Model

### Quadrant Classification (`1–10` scale)

| Quadrant | Condition | Multiplier | Meaning |
| --- | --- | --- | --- |
| `q1` | `Impact >= 6 && Urgency >= 6` | `1.5x` | Do First |
| `q2` | `Impact >= 6 && Urgency < 6` | `1.3x` | Schedule |
| `q3` | `Impact < 6 && Urgency >= 6` | `1.0x` | Batch / Delegate |
| `q4` | `Impact < 6 && Urgency < 6` | `0.5x` | Eliminate / Backlog |

### Formulas

- **Priority Score**:
  ```text
  max(1, round((Impact * 2) + (Urgency * 1.5) - (Effort * 0.4), 1))
  ```
- **Task XP Reward**:
  ```text
  round(((Impact * 2) + (Effort * 2.5)) * quadrantMultiplier)
  ```
- **Additional XP & Leveling**:
  - Deleting an uncompleted `q4` task awards `+5 XP`.
  - Completing the Daily Highlight (North Star) awards `+50 XP`, records a history entry, and updates the daily streak.
  - Level progression: `level = floor(xp / 150) + 1`.

---

## SQLite Schema

- `tasks`: `id`, `title`, `impact`, `urgency`, `effort`, `quadrant`, `priority_score`, `xp_reward`, `completed`, `created_at`
- `brain_dump`: `id`, `text`
- `history`: `id`, `task_id`, `title`, `xp`, `weight`, `completed_at`
- `user_stats` (singleton `id = 1`): `xp`, `level`, `current_streak`, `best_streak`, `last_active_date`, `daily_highlight`, `deepseek_url`, `deepseek_key`, `deepseek_model`, `theme`

---

## HTTP API

| Method | Endpoint | Description |
| --- | --- | --- |
| `GET` | `/api/state` | Fetch full application state (`tasks`, `brainDump`, `history` top 50, `totalCompleted`, `gamification`, `streak`, `apiConfig`) |
| `POST` / `PUT` | `/api/tasks` | Upsert a task (validates `id`, `title`, `1..10` metrics, `q1..q4` quadrant) |
| `DELETE` | `/api/tasks?id=...` | Delete a task; awards `+5 XP` if uncompleted `q4` |
| `POST` | `/api/tasks/delete?id=...` | Alternate delete endpoint sharing the same transactional logic |
| `POST` / `PUT` | `/api/tasks/quadrant?id=...&quadrant=q1..q4` | Move a task to another quadrant |
| `POST` | `/api/tasks/toggle?id=...` | Toggle completion atomically; updates XP, level, streak, and `history` |
| `POST` | `/api/brain-dump` | Create or update a brain-dump item |
| `DELETE` | `/api/brain-dump?id=...` | Delete a brain-dump item |
| `POST` | `/api/highlight` | Save daily highlight text |
| `POST` | `/api/highlight/complete` | Complete daily highlight (`+50 XP`, streak, history) and clear it |
| `POST` | `/api/settings` | Save AI endpoint URL, API key, model, and theme |
| `POST` | `/api/settings/theme` | Persist active UI theme (`dark`, `matrix`, `cyberpunk`, `light`) |
| `POST` | `/api/import` | Atomically restore an exported JSON backup into SQLite |
| `POST` | `/api/ai/proxy` | Forward chat-completions payload (`2 MiB` limit, `60s` timeout); uses `X-AI-Endpoint` or saved URL and `Authorization` or saved key |

---

## Running Locally

### Prerequisites

- Go `1.26+`

### Start Server

```bash
go run .
```

The server listens on `http://localhost:8080` with graceful shutdown on `SIGINT`/`SIGTERM`.

### Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP listen port |
| `DB_PATH` | `./focus_matrix.db` | SQLite database file path (parent directories are created automatically) |

---

## Testing

```bash
go vet ./...
go test -v -race ./...
```

---

## Docker

### Using Docker Compose

```bash
docker compose up --build -d
```

SQLite data is persisted in the `sqlite_data` volume mounted at `/root/data`, with `TZ=Asia/Tehran` configured by default.

### Using Docker Directly

```bash
docker build -t focus-matrix .
docker run -d -p 8080:8080 -v focus_matrix_data:/root/data --name focus-matrix focus-matrix
```

If needed, override the Go module proxy during build:

```bash
docker build --build-arg GOPROXY=https://proxy.golang.org,direct -t focus-matrix .
```

---

## Security Notes

- API endpoints do not implement user authentication and are intended for localhost or trusted private deployments.
- Local SQLite files (`*.db`, `*.db.bak`) and compiled binaries are excluded via `.gitignore` so API keys stored in `user_stats` are never committed.
