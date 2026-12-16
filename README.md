# FocusMatrix

Smart weighted Eisenhower matrix & ADHD-friendly decision engine backed by Go and SQLite, with an embedded web UI and optional DeepSeek / OpenAI-compatible AI proxy.

## Features

- Weighted decision scoring (`Impact`, `Urgency`, `Effort`) with automatic Q1–Q4 quadrant placement and drag-and-drop reordering
- XP, leveling, daily streak tracking, daily North Star highlight, and completion archive
- Quick-win selector and built-in hyperfocus Pomodoro timer
- Brain Dump capture box
- Theme switcher (`dark`, `matrix`, `cyberpunk`, `light`)
- JSON export/import backup
- Built-in `/api/ai/proxy` for DeepSeek or any OpenAI-compatible chat completions endpoint

## Run Locally

```bash
go run .
```

The server listens on `http://localhost:8080` by default.

Environment variables:
- `PORT` (default `8080`)
- `DB_PATH` (default `./focus_matrix.db`)

## Run Tests

```bash
go test -v -race ./...
```

## Run with Docker

```bash
docker compose up --build -d
```
# matrix
