package main

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed web/*
var embeddedWeb embed.FS

const (
	defaultDeepSeekURL   = "https://api.deepseek.com/chat/completions"
	defaultDeepSeekModel = "deepseek-chat"
	defaultTheme         = "dark"
	xpPerLevel           = 150
	highlightBonusXP     = 50
	q4DeleteBonusXP      = 5
	maxRequestBodyBytes  = 2 << 20 // 2 MiB
	historyQueryLimit    = 50
)

var (
	errTaskNotFound = errors.New("task not found")
	validQuadrants  = map[string]bool{"q1": true, "q2": true, "q3": true, "q4": true}
	validThemes     = map[string]bool{"dark": true, "matrix": true, "cyberpunk": true, "light": true}
)

type Task struct {
	ID            string  `json:"id"`
	Title         string  `json:"title"`
	Impact        int     `json:"impact"`
	Urgency       int     `json:"urgency"`
	Effort        int     `json:"effort"`
	Quadrant      string  `json:"quadrant"`
	PriorityScore float64 `json:"priorityScore"`
	XpReward      int     `json:"xpReward"`
	Completed     bool    `json:"completed"`
	CreatedAt     string  `json:"createdAt"`
}

type BrainDump struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type UserStats struct {
	XP             int     `json:"xp"`
	Level          int     `json:"level"`
	CurrentStreak  int     `json:"currentStreak"`
	BestStreak     int     `json:"bestStreak"`
	LastActiveDate *string `json:"lastActiveDate"`
	DailyHighlight string  `json:"dailyHighlight"`
	Theme          string  `json:"theme"`
}

type StreakStats struct {
	Count          int     `json:"count"`
	Best           int     `json:"best"`
	LastActiveDate *string `json:"lastActiveDate"`
}

type APIConfig struct {
	URL   string `json:"url"`
	Key   string `json:"key"`
	Model string `json:"model"`
}

type HistoryLog struct {
	ID          int64   `json:"id"`
	TaskID      string  `json:"taskId,omitempty"`
	Title       string  `json:"title"`
	XP          int     `json:"xp"`
	Weight      float64 `json:"weight"`
	CompletedAt string  `json:"completedAt"`
}

type AppState struct {
	Tasks          []Task       `json:"tasks"`
	BrainDump      []BrainDump  `json:"brainDump"`
	History        []HistoryLog `json:"history"`
	TotalCompleted int          `json:"totalCompleted"`
	Stats          UserStats    `json:"gamification"`
	Streak         StreakStats  `json:"streak"`
	ApiConfig      APIConfig    `json:"apiConfig"`
}

type importPayload struct {
	Theme          string       `json:"theme"`
	DailyHighlight string       `json:"dailyHighlight"`
	Tasks          []Task       `json:"tasks"`
	BrainDump      []BrainDump  `json:"brainDump"`
	History        []HistoryLog `json:"history"`
	Gamification   UserStats    `json:"gamification"`
	Streak         StreakStats  `json:"streak"`
	ApiConfig      APIConfig    `json:"apiConfig"`
}

// App encapsulates the database connection, HTTP client, and request handlers.
type App struct {
	db            *sql.DB
	httpClient    *http.Client
	staticHandler http.Handler
	now           func() time.Time
}

// NewApp constructs an App with the provided SQLite handle and static asset handler.
func NewApp(db *sql.DB, staticHandler http.Handler) *App {
	if staticHandler == nil {
		staticHandler = buildStaticHandler()
	}
	return &App{
		db: db,
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
		},
		staticHandler: staticHandler,
		now:           time.Now,
	}
}

func main() {
	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "./focus_matrix.db"
	}

	db, err := openDB(dbPath)
	if err != nil {
		log.Fatalf("خطا در راه‌اندازی دیتابیس sqlite: %v", err)
	}
	defer db.Close()

	app := NewApp(db, buildStaticHandler())

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		log.Fatalf("❌ خطا: پورت %s در حال حاضر اشغال است یا دسترسی مسدود است: %v\nراهکار: با دستور lsof -i :%s پروسه قبلی را ببندید یا با PORT=8081 پورت دیگری انتخاب کنید.", port, err, port)
	}

	srv := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("🚀 سرور روی پورت %s آماده است: http://localhost:%s", port, port)
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("خطای غیرمنتظره سرور: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	log.Println("در حال متوقف‌سازی منظم سرور (Graceful Shutdown)...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("خطا در خاموش‌سازی سرور: %v", err)
	}
	log.Println("سرور و پورت با موفقیت آزاد شدند.")
}

func openDB(dbPath string) (*sql.DB, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		dir := filepath.Dir(dbPath)
		if dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("creating db directory %q: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}

	// Single open connection serializes writes cleanly and eliminates SQLITE_BUSY across goroutines.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pinging sqlite: %w", err)
	}

	pragmas := []string{
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA journal_mode = WAL;",
		"PRAGMA foreign_keys = ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("applying %q: %w", p, err)
		}
	}

	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initializing schema: %w", err)
	}

	return db, nil
}

func initSchema(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS tasks (
		id TEXT PRIMARY KEY,
		title TEXT NOT NULL,
		impact INTEGER NOT NULL DEFAULT 5,
		urgency INTEGER NOT NULL DEFAULT 5,
		effort INTEGER NOT NULL DEFAULT 5,
		quadrant TEXT NOT NULL,
		priority_score REAL NOT NULL DEFAULT 1,
		xp_reward INTEGER NOT NULL DEFAULT 25,
		completed BOOLEAN NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS brain_dump (
		id TEXT PRIMARY KEY,
		text TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		task_id TEXT,
		title TEXT NOT NULL,
		xp INTEGER NOT NULL,
		weight REAL NOT NULL,
		completed_at TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS user_stats (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		xp INTEGER NOT NULL DEFAULT 0,
		level INTEGER NOT NULL DEFAULT 1,
		current_streak INTEGER NOT NULL DEFAULT 0,
		best_streak INTEGER NOT NULL DEFAULT 0,
		last_active_date TEXT,
		daily_highlight TEXT NOT NULL DEFAULT '',
		deepseek_url TEXT NOT NULL DEFAULT '',
		deepseek_key TEXT NOT NULL DEFAULT '',
		deepseek_model TEXT NOT NULL DEFAULT '',
		theme TEXT NOT NULL DEFAULT 'dark'
	);`

	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("creating tables: %w", err)
	}

	if err := ensureColumn(db, "user_stats", "theme", "ALTER TABLE user_stats ADD COLUMN theme TEXT NOT NULL DEFAULT 'dark'"); err != nil {
		return err
	}
	if err := ensureColumn(db, "history", "task_id", "ALTER TABLE history ADD COLUMN task_id TEXT"); err != nil {
		return err
	}

	insertDefault := `
	INSERT OR IGNORE INTO user_stats (
		id, xp, level, current_streak, best_streak, daily_highlight,
		deepseek_url, deepseek_key, deepseek_model, theme
	) VALUES (1, 0, 1, 0, 0, '', ?, '', ?, ?);`
	if _, err := db.Exec(insertDefault, defaultDeepSeekURL, defaultDeepSeekModel, defaultTheme); err != nil {
		return fmt.Errorf("seeding user_stats: %w", err)
	}
	return nil
}

func ensureColumn(db *sql.DB, table, column, alterStmt string) error {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("inspecting %s schema: %w", table, err)
	}
	var found bool
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning table_info(%s): %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating table_info(%s): %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing table_info(%s): %w", table, err)
	}

	if !found {
		if _, err := db.Exec(alterStmt); err != nil {
			return fmt.Errorf("migrating %s.%s: %w", table, column, err)
		}
	}
	return nil
}

func buildStaticHandler() http.Handler {
	// Never serve "." directly because working directories contain focus_matrix.db and config files.
	if _, err := os.Stat("./web/index.html"); err == nil {
		return http.FileServer(http.Dir("./web"))
	}
	subFS, err := fs.Sub(embeddedWeb, "web")
	if err == nil {
		return http.FileServer(http.FS(subFS))
	}
	return http.FileServer(http.FS(embeddedWeb))
}

// Handler returns the configured HTTP router wrapped with CORS headers.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", a.staticHandler)
	mux.HandleFunc("/api/state", a.handleGetState)
	mux.HandleFunc("/api/tasks", a.handleTasks)
	mux.HandleFunc("/api/tasks/quadrant", a.handleTaskQuadrant)
	mux.HandleFunc("/api/tasks/toggle", a.handleToggleTask)
	mux.HandleFunc("/api/tasks/delete", a.handleDeleteTask)
	mux.HandleFunc("/api/brain-dump", a.handleBrainDump)
	mux.HandleFunc("/api/highlight", a.handleHighlight)
	mux.HandleFunc("/api/highlight/complete", a.handleCompleteHighlight)
	mux.HandleFunc("/api/settings", a.handleSettings)
	mux.HandleFunc("/api/settings/theme", a.handleThemeSettings)
	mux.HandleFunc("/api/import", a.handleImport)
	mux.HandleFunc("/api/ai/proxy", a.handleAIProxy)
	return withCORS(mux)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-AI-Endpoint")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) handleGetState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	state, err := a.fetchState(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load state: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (a *App) handleTasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost, http.MethodPut:
		var t Task
		if err := decodeJSON(w, r, &t); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Invalid task payload")
			return
		}
		t.ID = strings.TrimSpace(t.ID)
		t.Title = strings.TrimSpace(t.Title)
		if t.ID == "" || t.Title == "" {
			writeJSONError(w, http.StatusBadRequest, "Task ID and Title are required")
			return
		}
		if t.Impact < 1 || t.Impact > 10 || t.Urgency < 1 || t.Urgency > 10 || t.Effort < 1 || t.Effort > 10 {
			writeJSONError(w, http.StatusBadRequest, "Impact, urgency, and effort must be between 1 and 10")
			return
		}
		if t.Quadrant == "" {
			t.Quadrant, _, _ = calculateDecisionMetrics(t.Impact, t.Urgency, t.Effort, "")
		} else if !validQuadrants[t.Quadrant] {
			writeJSONError(w, http.StatusBadRequest, "Invalid quadrant; expected q1, q2, q3, or q4")
			return
		}
		if t.PriorityScore <= 0 || t.XpReward <= 0 {
			_, calcScore, calcXP := calculateDecisionMetrics(t.Impact, t.Urgency, t.Effort, t.Quadrant)
			if t.PriorityScore <= 0 {
				t.PriorityScore = calcScore
			}
			if t.XpReward <= 0 {
				t.XpReward = calcXP
			}
		}

		query := `
		INSERT INTO tasks (id, title, impact, urgency, effort, quadrant, priority_score, xp_reward, completed, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			title = excluded.title,
			impact = excluded.impact,
			urgency = excluded.urgency,
			effort = excluded.effort,
			quadrant = excluded.quadrant,
			priority_score = excluded.priority_score,
			xp_reward = excluded.xp_reward,
			completed = excluded.completed;`

		if _, err := a.db.ExecContext(r.Context(), query,
			t.ID, t.Title, t.Impact, t.Urgency, t.Effort, t.Quadrant, t.PriorityScore, t.XpReward, t.Completed, t.CreatedAt,
		); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save task: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, t)

	case http.MethodDelete:
		a.handleDeleteTask(w, r)

	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func (a *App) handleTaskQuadrant(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	quadrant := strings.TrimSpace(r.URL.Query().Get("quadrant"))
	if id == "" || !validQuadrants[quadrant] {
		writeJSONError(w, http.StatusBadRequest, "Valid id and quadrant (q1..q4) are required")
		return
	}

	res, err := a.db.ExecContext(r.Context(), "UPDATE tasks SET quadrant = ? WHERE id = ?", quadrant, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to update quadrant: %v", err))
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Checking affected rows: %v", err))
		return
	}
	if affected == 0 {
		writeJSONError(w, http.StatusNotFound, "Task not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "quadrant": quadrant})
}

func (a *App) handleToggleTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "Task ID is required")
		return
	}

	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Starting transaction: %v", err))
		return
	}
	defer tx.Rollback()

	var completed bool
	var title string
	var xp int
	var weight float64
	err = tx.QueryRowContext(r.Context(),
		"SELECT completed, title, xp_reward, priority_score FROM tasks WHERE id = ?", id,
	).Scan(&completed, &title, &xp, &weight)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "Task not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Loading task: %v", err))
		return
	}

	newStatus := !completed
	if _, err := tx.ExecContext(r.Context(), "UPDATE tasks SET completed = ? WHERE id = ?", newStatus, id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Updating task status: %v", err))
		return
	}

	if newStatus {
		if err := a.awardProgressTx(r.Context(), tx, xp, true); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		nowStr := a.now().Format("2006/01/02 15:04")
		if _, err := tx.ExecContext(r.Context(),
			"INSERT INTO history (task_id, title, xp, weight, completed_at) VALUES (?, ?, ?, ?, ?)",
			id, title, xp, weight, nowStr,
		); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Recording history: %v", err))
			return
		}
	} else {
		if err := a.awardProgressTx(r.Context(), tx, -xp, false); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if _, err := tx.ExecContext(r.Context(),
			"DELETE FROM history WHERE id = (SELECT id FROM history WHERE task_id = ? ORDER BY id DESC LIMIT 1)", id,
		); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Removing reverted history: %v", err))
			return
		}
	}

	if err := tx.Commit(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Committing transaction: %v", err))
		return
	}

	state, err := a.fetchState(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Reloading state: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"completed":      newStatus,
		"gamification":   state.Stats,
		"streak":         state.Streak,
		"history":        state.History,
		"totalCompleted": state.TotalCompleted,
	})
}

func (a *App) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "Task ID is required")
		return
	}

	xpAwarded, err := a.deleteTaskByID(r.Context(), id)
	if errors.Is(err, errTaskNotFound) {
		writeJSONError(w, http.StatusNotFound, "Task not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	stats, err := a.fetchUserStats(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Loading stats: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":      id,
		"xpAwarded":    xpAwarded,
		"gamification": stats,
	})
}

func (a *App) deleteTaskByID(ctx context.Context, id string) (int, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting transaction: %w", err)
	}
	defer tx.Rollback()

	var quadrant string
	var completed bool
	err = tx.QueryRowContext(ctx, "SELECT quadrant, completed FROM tasks WHERE id = ?", id).Scan(&quadrant, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errTaskNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("loading task %q: %w", id, err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM tasks WHERE id = ?", id); err != nil {
		return 0, fmt.Errorf("deleting task %q: %w", id, err)
	}

	xpAwarded := 0
	if quadrant == "q4" && !completed {
		xpAwarded = q4DeleteBonusXP
		if err := a.awardProgressTx(ctx, tx, xpAwarded, false); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing task delete: %w", err)
	}
	return xpAwarded, nil
}

func (a *App) handleBrainDump(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var d BrainDump
		if err := decodeJSON(w, r, &d); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Invalid brain dump payload")
			return
		}
		d.ID = strings.TrimSpace(d.ID)
		d.Text = strings.TrimSpace(d.Text)
		if d.ID == "" || d.Text == "" {
			writeJSONError(w, http.StatusBadRequest, "BrainDump ID and text are required")
			return
		}
		_, err := a.db.ExecContext(r.Context(),
			"INSERT INTO brain_dump (id, text) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET text = excluded.text",
			d.ID, d.Text,
		)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save brain dump: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, d)

	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "ID is required")
			return
		}
		res, err := a.db.ExecContext(r.Context(), "DELETE FROM brain_dump WHERE id = ?", id)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to delete brain dump: %v", err))
			return
		}
		affected, err := res.RowsAffected()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Checking affected rows: %v", err))
			return
		}
		if affected == 0 {
			writeJSONError(w, http.StatusNotFound, "BrainDump item not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"deleted": id})

	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func (a *App) handleHighlight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var body struct {
		Highlight string `json:"highlight"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid highlight payload")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), "UPDATE user_stats SET daily_highlight = ? WHERE id = 1", strings.TrimSpace(body.Highlight)); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save highlight: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"highlight": strings.TrimSpace(body.Highlight)})
}

func (a *App) handleCompleteHighlight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var body struct {
		Highlight string `json:"highlight"`
	}
	if r.Body != nil {
		err := decodeJSON(w, r, &body)
		if err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "Invalid JSON payload")
			return
		}
	}

	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Starting transaction: %v", err))
		return
	}
	defer tx.Rollback()

	highlight := strings.TrimSpace(body.Highlight)
	if highlight == "" {
		if err := tx.QueryRowContext(r.Context(), "SELECT COALESCE(daily_highlight, '') FROM user_stats WHERE id = 1").Scan(&highlight); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Reading highlight: %v", err))
			return
		}
		highlight = strings.TrimSpace(highlight)
	}
	if highlight == "" {
		writeJSONError(w, http.StatusBadRequest, "Daily highlight is empty")
		return
	}

	if err := a.awardProgressTx(r.Context(), tx, highlightBonusXP, true); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if _, err := tx.ExecContext(r.Context(), "UPDATE user_stats SET daily_highlight = '' WHERE id = 1"); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Clearing highlight: %v", err))
		return
	}

	nowStr := a.now().Format("2006/01/02 15:04")
	if _, err := tx.ExecContext(r.Context(),
		"INSERT INTO history (task_id, title, xp, weight, completed_at) VALUES (NULL, ?, ?, ?, ?)",
		"🌟 قطب‌نمای روز: "+highlight, highlightBonusXP, 30.0, nowStr,
	); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Recording highlight history: %v", err))
		return
	}

	if err := tx.Commit(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Committing highlight completion: %v", err))
		return
	}

	state, err := a.fetchState(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Reloading state: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"gamification":   state.Stats,
		"streak":         state.Streak,
		"history":        state.History,
		"totalCompleted": state.TotalCompleted,
	})
}

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var cfg struct {
		URL   string `json:"url"`
		Key   string `json:"key"`
		Model string `json:"model"`
		Theme string `json:"theme"`
	}
	if err := decodeJSON(w, r, &cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.URL != "" {
		if err := validateHTTPURL(cfg.URL); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	cfg.Key = strings.TrimSpace(cfg.Key)
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.Model == "" {
		cfg.Model = defaultDeepSeekModel
	}
	if cfg.Theme == "" {
		cfg.Theme = defaultTheme
	} else if !validThemes[cfg.Theme] {
		writeJSONError(w, http.StatusBadRequest, "Invalid theme")
		return
	}

	if _, err := a.db.ExecContext(r.Context(),
		"UPDATE user_stats SET deepseek_url = ?, deepseek_key = ?, deepseek_model = ?, theme = ? WHERE id = 1",
		cfg.URL, cfg.Key, cfg.Model, cfg.Theme,
	); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save settings: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"url":   cfg.URL,
		"model": cfg.Model,
		"theme": cfg.Theme,
	})
}

func (a *App) handleThemeSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var body struct {
		Theme string `json:"theme"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if !validThemes[body.Theme] {
		writeJSONError(w, http.StatusBadRequest, "Invalid theme")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), "UPDATE user_stats SET theme = ? WHERE id = 1", body.Theme); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to save theme: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"theme": body.Theme})
}

func (a *App) handleImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var payload importPayload
	if err := decodeJSON(w, r, &payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid backup JSON")
		return
	}

	theme := strings.TrimSpace(payload.Theme)
	if theme == "" {
		theme = strings.TrimSpace(payload.Gamification.Theme)
	}
	if !validThemes[theme] {
		theme = defaultTheme
	}

	highlight := strings.TrimSpace(payload.DailyHighlight)
	if highlight == "" {
		highlight = strings.TrimSpace(payload.Gamification.DailyHighlight)
	}

	xp := max(0, payload.Gamification.XP)
	level := (xp / xpPerLevel) + 1

	curStreak := max(0, payload.Streak.Count)
	if curStreak == 0 && payload.Gamification.CurrentStreak > 0 {
		curStreak = payload.Gamification.CurrentStreak
	}
	bestStreak := max(curStreak, payload.Streak.Best)
	if payload.Gamification.BestStreak > bestStreak {
		bestStreak = payload.Gamification.BestStreak
	}
	lastActive := payload.Streak.LastActiveDate
	if lastActive == nil {
		lastActive = payload.Gamification.LastActiveDate
	}

	apiURL := strings.TrimSpace(payload.ApiConfig.URL)
	if apiURL != "" {
		if err := validateHTTPURL(apiURL); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Invalid apiConfig.url: %v", err))
			return
		}
	} else {
		apiURL = defaultDeepSeekURL
	}
	apiModel := strings.TrimSpace(payload.ApiConfig.Model)
	if apiModel == "" {
		apiModel = defaultDeepSeekModel
	}

	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Starting import transaction: %v", err))
		return
	}
	defer tx.Rollback()

	for _, table := range []string{"tasks", "brain_dump", "history"} {
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM "+table); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Clearing %s: %v", table, err))
			return
		}
	}

	for _, t := range payload.Tasks {
		t.ID = strings.TrimSpace(t.ID)
		t.Title = strings.TrimSpace(t.Title)
		if t.ID == "" || t.Title == "" {
			continue
		}
		t.Impact = clampInt(t.Impact, 1, 10)
		t.Urgency = clampInt(t.Urgency, 1, 10)
		t.Effort = clampInt(t.Effort, 1, 10)
		q, score, reward := calculateDecisionMetrics(t.Impact, t.Urgency, t.Effort, t.Quadrant)
		t.Quadrant = q
		if t.PriorityScore <= 0 {
			t.PriorityScore = score
		}
		if t.XpReward <= 0 {
			t.XpReward = reward
		}
		if _, err := tx.ExecContext(r.Context(),
			`INSERT INTO tasks (id, title, impact, urgency, effort, quadrant, priority_score, xp_reward, completed, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, t.Title, t.Impact, t.Urgency, t.Effort, t.Quadrant, t.PriorityScore, t.XpReward, t.Completed, t.CreatedAt,
		); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Importing task %q: %v", t.ID, err))
			return
		}
	}

	// BrainDump in AppState is newest-first; insert oldest-first so rowid DESC preserves order.
	for i := len(payload.BrainDump) - 1; i >= 0; i-- {
		d := payload.BrainDump[i]
		d.ID = strings.TrimSpace(d.ID)
		d.Text = strings.TrimSpace(d.Text)
		if d.ID == "" || d.Text == "" {
			continue
		}
		if _, err := tx.ExecContext(r.Context(),
			"INSERT INTO brain_dump (id, text) VALUES (?, ?)", d.ID, d.Text,
		); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Importing brain dump %q: %v", d.ID, err))
			return
		}
	}

	// History in AppState is newest-first; insert oldest-first so AUTOINCREMENT id DESC preserves order.
	for i := len(payload.History) - 1; i >= 0; i-- {
		h := payload.History[i]
		if strings.TrimSpace(h.Title) == "" {
			continue
		}
		var taskID any
		if strings.TrimSpace(h.TaskID) != "" {
			taskID = h.TaskID
		}
		if _, err := tx.ExecContext(r.Context(),
			"INSERT INTO history (task_id, title, xp, weight, completed_at) VALUES (?, ?, ?, ?, ?)",
			taskID, h.Title, h.XP, h.Weight, h.CompletedAt,
		); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Importing history row: %v", err))
			return
		}
	}

	if _, err := tx.ExecContext(r.Context(),
		`UPDATE user_stats SET
			xp = ?, level = ?, current_streak = ?, best_streak = ?,
			last_active_date = ?, daily_highlight = ?,
			deepseek_url = ?, deepseek_key = ?, deepseek_model = ?, theme = ?
		 WHERE id = 1`,
		xp, level, curStreak, bestStreak,
		lastActive, highlight,
		apiURL, strings.TrimSpace(payload.ApiConfig.Key), apiModel, theme,
	); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Updating user_stats: %v", err))
		return
	}

	if err := tx.Commit(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Committing import: %v", err))
		return
	}

	state, err := a.fetchState(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Reloading state: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (a *App) handleAIProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var dbURL, apiKey string
	if err := a.db.QueryRowContext(r.Context(),
		"SELECT COALESCE(deepseek_url, ''), COALESCE(deepseek_key, '') FROM user_stats WHERE id = 1",
	).Scan(&dbURL, &apiKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Loading AI config: %v", err))
		return
	}

	targetURL := strings.TrimSpace(r.Header.Get("X-AI-Endpoint"))
	if targetURL == "" {
		targetURL = strings.TrimSpace(dbURL)
	}
	if targetURL == "" {
		targetURL = defaultDeepSeekURL
	}
	if err := validateHTTPURL(targetURL); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Invalid AI endpoint URL: %v", err))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Failed to read request body: %v", err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	proxyReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Building upstream request: %v", err))
		return
	}

	proxyReq.Header.Set("Content-Type", "application/json")
	if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
		proxyReq.Header.Set("Authorization", authHeader)
	} else if apiKey != "" {
		proxyReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := a.httpClient.Do(proxyReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("AI Proxy error: %v", err))
		return
	}
	defer resp.Body.Close()

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (a *App) awardProgressTx(ctx context.Context, tx *sql.Tx, xpDelta int, updateStreak bool) error {
	var curXP, curStreak, bestStreak int
	var lastDate sql.NullString
	if err := tx.QueryRowContext(ctx,
		"SELECT xp, current_streak, best_streak, last_active_date FROM user_stats WHERE id = 1",
	).Scan(&curXP, &curStreak, &bestStreak, &lastDate); err != nil {
		return fmt.Errorf("reading user_stats: %w", err)
	}

	newXP := max(0, curXP+xpDelta)
	newLevel := (newXP / xpPerLevel) + 1

	if updateStreak {
		now := a.now()
		today := now.Format("2006-01-02")
		if !lastDate.Valid || lastDate.String == "" {
			curStreak = 1
		} else if lastDate.String != today {
			yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
			if lastDate.String == yesterday {
				curStreak++
			} else {
				curStreak = 1
			}
		}
		if curStreak > bestStreak {
			bestStreak = curStreak
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE user_stats SET xp = ?, level = ?, current_streak = ?, best_streak = ?, last_active_date = ? WHERE id = 1",
			newXP, newLevel, curStreak, bestStreak, today,
		); err != nil {
			return fmt.Errorf("updating user_stats with streak: %w", err)
		}
		return nil
	}

	if _, err := tx.ExecContext(ctx,
		"UPDATE user_stats SET xp = ?, level = ? WHERE id = 1",
		newXP, newLevel,
	); err != nil {
		return fmt.Errorf("updating user_stats xp: %w", err)
	}
	return nil
}

func (a *App) fetchState(ctx context.Context) (AppState, error) {
	state := AppState{
		Tasks:     []Task{},
		BrainDump: []BrainDump{},
		History:   []HistoryLog{},
	}

	tasks, err := a.fetchTasks(ctx)
	if err != nil {
		return state, err
	}
	state.Tasks = tasks

	dumps, err := a.fetchBrainDump(ctx)
	if err != nil {
		return state, err
	}
	state.BrainDump = dumps

	history, totalCompleted, err := a.fetchHistory(ctx)
	if err != nil {
		return state, err
	}
	state.History = history
	state.TotalCompleted = totalCompleted

	stats, apiCfg, err := a.fetchUserStatsAndConfig(ctx)
	if err != nil {
		return state, err
	}
	state.Stats = stats
	state.Streak = StreakStats{
		Count:          stats.CurrentStreak,
		Best:           stats.BestStreak,
		LastActiveDate: stats.LastActiveDate,
	}
	state.ApiConfig = apiCfg
	return state, nil
}

func (a *App) fetchTasks(ctx context.Context) ([]Task, error) {
	rows, err := a.db.QueryContext(ctx,
		"SELECT id, title, impact, urgency, effort, quadrant, priority_score, xp_reward, completed, created_at FROM tasks",
	)
	if err != nil {
		return nil, fmt.Errorf("querying tasks: %w", err)
	}
	defer rows.Close()

	tasks := []Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Title, &t.Impact, &t.Urgency, &t.Effort, &t.Quadrant, &t.PriorityScore, &t.XpReward, &t.Completed, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning task row: %w", err)
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating tasks: %w", err)
	}
	return tasks, nil
}

func (a *App) fetchBrainDump(ctx context.Context) ([]BrainDump, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT id, text FROM brain_dump ORDER BY rowid DESC")
	if err != nil {
		return nil, fmt.Errorf("querying brain_dump: %w", err)
	}
	defer rows.Close()

	dumps := []BrainDump{}
	for rows.Next() {
		var d BrainDump
		if err := rows.Scan(&d.ID, &d.Text); err != nil {
			return nil, fmt.Errorf("scanning brain_dump row: %w", err)
		}
		dumps = append(dumps, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating brain_dump: %w", err)
	}
	return dumps, nil
}

func (a *App) fetchHistory(ctx context.Context) ([]HistoryLog, int, error) {
	var total int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM history").Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting history: %w", err)
	}

	rows, err := a.db.QueryContext(ctx,
		"SELECT id, COALESCE(task_id, ''), title, xp, weight, completed_at FROM history ORDER BY id DESC LIMIT ?",
		historyQueryLimit,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("querying history: %w", err)
	}
	defer rows.Close()

	history := []HistoryLog{}
	for rows.Next() {
		var h HistoryLog
		if err := rows.Scan(&h.ID, &h.TaskID, &h.Title, &h.XP, &h.Weight, &h.CompletedAt); err != nil {
			return nil, 0, fmt.Errorf("scanning history row: %w", err)
		}
		history = append(history, h)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating history: %w", err)
	}
	return history, total, nil
}

func (a *App) fetchUserStats(ctx context.Context) (UserStats, error) {
	stats, _, err := a.fetchUserStatsAndConfig(ctx)
	return stats, err
}

func (a *App) fetchUserStatsAndConfig(ctx context.Context) (UserStats, APIConfig, error) {
	var stats UserStats
	var cfg APIConfig
	var lastDate sql.NullString
	var theme string

	row := a.db.QueryRowContext(ctx, `
		SELECT xp, level, current_streak, best_streak, last_active_date,
		       COALESCE(daily_highlight, ''), COALESCE(deepseek_url, ''),
		       COALESCE(deepseek_key, ''), COALESCE(deepseek_model, ''),
		       COALESCE(NULLIF(theme, ''), 'dark')
		FROM user_stats WHERE id = 1`,
	)
	if err := row.Scan(
		&stats.XP, &stats.Level, &stats.CurrentStreak, &stats.BestStreak, &lastDate,
		&stats.DailyHighlight, &cfg.URL, &cfg.Key, &cfg.Model, &theme,
	); err != nil {
		return stats, cfg, fmt.Errorf("scanning user_stats: %w", err)
	}

	if lastDate.Valid && lastDate.String != "" {
		v := lastDate.String
		stats.LastActiveDate = &v
	}
	if !validThemes[theme] {
		theme = defaultTheme
	}
	stats.Theme = theme
	if cfg.URL == "" {
		cfg.URL = defaultDeepSeekURL
	}
	if cfg.Model == "" {
		cfg.Model = defaultDeepSeekModel
	}
	return stats, cfg, nil
}

func calculateDecisionMetrics(impact, urgency, effort int, overrideQuadrant string) (string, float64, int) {
	q := overrideQuadrant
	if !validQuadrants[q] {
		switch {
		case impact >= 6 && urgency >= 6:
			q = "q1"
		case impact >= 6 && urgency < 6:
			q = "q2"
		case impact < 6 && urgency >= 6:
			q = "q3"
		default:
			q = "q4"
		}
	}

	rawScore := float64(impact)*2 + float64(urgency)*1.5 - float64(effort)*0.4
	priorityScore := math.Max(1, math.Round(rawScore*10)/10)

	mult := map[string]float64{"q1": 1.5, "q2": 1.3, "q3": 1.0, "q4": 0.5}[q]
	xpReward := int(math.Round((float64(impact)*2 + float64(effort)*2.5) * mult))
	return q, priorityScore, xpReward
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func validateHTTPURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL format")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("URL must use http or https with a valid host")
	}
	return nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
