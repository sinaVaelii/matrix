package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newTestApp(t *testing.T) (*App, *httptest.Server) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "nested", "focus_matrix.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	app := NewApp(db, nil)
	ts := httptest.NewServer(app.Handler())
	t.Cleanup(ts.Close)
	return app, ts
}

func doJSONRequest(t *testing.T, method, targetURL string, payload any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, targetURL, err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	return resp, respBytes
}

func TestStaticHandlerDoesNotExposeDatabaseOrSource(t *testing.T) {
	_, ts := newTestApp(t)

	resp, body := doJSONRequest(t, http.MethodGet, ts.URL+"/", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Contains(body, []byte("FocusMatrix")) {
		t.Fatalf("GET / did not serve index.html")
	}

	for _, sensitive := range []string{"/focus_matrix.db", "/main.go", "/.git/config"} {
		r, _ := doJSONRequest(t, http.MethodGet, ts.URL+sensitive, nil, nil)
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", sensitive, r.StatusCode)
		}
	}
}

func TestLegacySchemaMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	_, err = rawDB.Exec(`
		CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT NOT NULL, impact INTEGER, urgency INTEGER, effort INTEGER, quadrant TEXT, priority_score REAL, xp_reward INTEGER, completed BOOLEAN, created_at TEXT);
		CREATE TABLE brain_dump (id TEXT PRIMARY KEY, text TEXT);
		CREATE TABLE history (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT, xp INTEGER, weight REAL, completed_at TEXT);
		CREATE TABLE user_stats (id INTEGER PRIMARY KEY CHECK (id = 1), xp INTEGER DEFAULT 0, level INTEGER DEFAULT 1, current_streak INTEGER DEFAULT 0, best_streak INTEGER DEFAULT 0, last_active_date TEXT, daily_highlight TEXT, deepseek_url TEXT, deepseek_key TEXT, deepseek_model TEXT);
		INSERT INTO user_stats (id, xp, level) VALUES (1, 100, 1);
	`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}

	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB migration failed: %v", err)
	}
	defer db.Close()

	app := NewApp(db, nil)
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	resp, body := doJSONRequest(t, http.MethodGet, ts.URL+"/api/state", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state status = %d, body = %s", resp.StatusCode, body)
	}
	var st AppState
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if st.Stats.XP != 100 || st.Stats.Theme != "dark" {
		t.Fatalf("unexpected migrated stats: %+v", st.Stats)
	}
}

func TestTaskLifecycleAndValidation(t *testing.T) {
	_, ts := newTestApp(t)

	// Invalid inputs
	r, _ := doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks", Task{ID: "t1", Title: "Bad", Impact: 99, Urgency: 5, Effort: 5, Quadrant: "q1"}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid impact, got %d", r.StatusCode)
	}
	r, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks", Task{ID: "t1", Title: "BadQ", Impact: 5, Urgency: 5, Effort: 5, Quadrant: "q9"}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid quadrant, got %d", r.StatusCode)
	}

	// Create valid Q1 task
	task := Task{
		ID: "task-1", Title: "Write tests", Impact: 9, Urgency: 8, Effort: 6,
		Quadrant: "q1", PriorityScore: 27.6, XpReward: 50, CreatedAt: "2026/12/16",
	}
	r, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks", task, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("create task status = %d", r.StatusCode)
	}

	// Move to Q2
	r, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks/quadrant?id=task-1&quadrant=q2", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("move quadrant status = %d", r.StatusCode)
	}

	// Invalid quadrant move
	r, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks/quadrant?id=task-1&quadrant=invalid", nil, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid quadrant move status = %d, want 400", r.StatusCode)
	}

	// Toggle requires POST
	r, _ = doJSONRequest(t, http.MethodGet, ts.URL+"/api/tasks/toggle?id=task-1", nil, nil)
	if r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET toggle status = %d, want 405", r.StatusCode)
	}

	// Toggle complete -> awards 50 XP, history count 1, streak 1
	r, b := doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks/toggle?id=task-1", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST toggle status = %d: %s", r.StatusCode, b)
	}
	var toggleResp struct {
		Completed      bool        `json:"completed"`
		Gamification   UserStats   `json:"gamification"`
		Streak         StreakStats `json:"streak"`
		TotalCompleted int         `json:"totalCompleted"`
	}
	if err := json.Unmarshal(b, &toggleResp); err != nil {
		t.Fatalf("unmarshal toggle: %v", err)
	}
	if !toggleResp.Completed || toggleResp.Gamification.XP != 50 || toggleResp.Streak.Count != 1 || toggleResp.TotalCompleted != 1 {
		t.Fatalf("unexpected toggle response: %+v", toggleResp)
	}

	// Toggle back to uncompleted -> reverts XP and removes reverted history row
	r, b = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks/toggle?id=task-1", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST untoggle status = %d", r.StatusCode)
	}
	_ = json.Unmarshal(b, &toggleResp)
	if toggleResp.Completed || toggleResp.Gamification.XP != 0 || toggleResp.TotalCompleted != 0 {
		t.Fatalf("unexpected untoggle response: %+v", toggleResp)
	}
}

func TestQ4DeleteBonusAndStreakProgression(t *testing.T) {
	app, ts := newTestApp(t)
	curTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	app.now = func() time.Time { return curTime }

	// Deleting uncompleted Q4 task awards +5 XP once, and second delete returns 404
	_, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks", Task{
		ID: "q4-1", Title: "Doomscroll", Impact: 1, Urgency: 1, Effort: 1,
		Quadrant: "q4", PriorityScore: 3.1, XpReward: 2,
	}, nil)
	r, b := doJSONRequest(t, http.MethodDelete, ts.URL+"/api/tasks?id=q4-1", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("delete Q4 status = %d: %s", r.StatusCode, b)
	}
	var delResp struct {
		XPAwarded    int       `json:"xpAwarded"`
		Gamification UserStats `json:"gamification"`
	}
	_ = json.Unmarshal(b, &delResp)
	if delResp.XPAwarded != 5 || delResp.Gamification.XP != 5 {
		t.Fatalf("expected +5 XP on Q4 delete, got %+v", delResp)
	}
	r, _ = doJSONRequest(t, http.MethodDelete, ts.URL+"/api/tasks?id=q4-1", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404", r.StatusCode)
	}

	// Streak progression across days
	_, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/highlight", map[string]string{"highlight": "Day 1"}, nil)
	r, b = doJSONRequest(t, http.MethodPost, ts.URL+"/api/highlight/complete", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("complete highlight day 1 failed: %d %s", r.StatusCode, b)
	}

	// Day 2: consecutive day increments streak to 2
	curTime = curTime.AddDate(0, 0, 1)
	_, b = doJSONRequest(t, http.MethodPost, ts.URL+"/api/highlight/complete", map[string]string{"highlight": "Day 2"}, nil)
	var stResp AppState
	_ = json.Unmarshal(b, &stResp)
	if stResp.Streak.Count != 2 || stResp.Streak.Best != 2 {
		t.Fatalf("day 2 streak = %+v, want count=2 best=2", stResp.Streak)
	}

	// Day 5: skipped days reset current streak to 1, preserving best=2
	curTime = curTime.AddDate(0, 0, 3)
	_, b = doJSONRequest(t, http.MethodPost, ts.URL+"/api/highlight/complete", map[string]string{"highlight": "Day 5"}, nil)
	_ = json.Unmarshal(b, &stResp)
	if stResp.Streak.Count != 1 || stResp.Streak.Best != 2 {
		t.Fatalf("day 5 streak = %+v, want count=1 best=2", stResp.Streak)
	}
	if stResp.Stats.XP != 155 || stResp.Stats.Level != 2 {
		t.Fatalf("expected XP=155 Level=2, got XP=%d Level=%d", stResp.Stats.XP, stResp.Stats.Level)
	}
}

func TestConcurrentTogglesAreSerializedWithoutRaceOrDoubleXP(t *testing.T) {
	_, ts := newTestApp(t)

	_, _ = doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks", Task{
		ID: "race-1", Title: "Concurrent", Impact: 8, Urgency: 8, Effort: 4,
		Quadrant: "q1", PriorityScore: 26.4, XpReward: 40,
	}, nil)

	const workers = 9 // odd count -> final completed must be true, XP must be 40
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			r, _ := doJSONRequest(t, http.MethodPost, ts.URL+"/api/tasks/toggle?id=race-1", nil, nil)
			if r.StatusCode != http.StatusOK {
				t.Errorf("concurrent toggle status = %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()

	_, b := doJSONRequest(t, http.MethodGet, ts.URL+"/api/state", nil, nil)
	var st AppState
	_ = json.Unmarshal(b, &st)
	if len(st.Tasks) != 1 || !st.Tasks[0].Completed {
		t.Fatalf("expected task completed after 9 toggles, got %+v", st.Tasks)
	}
	if st.Stats.XP != 40 || st.TotalCompleted != 1 {
		t.Fatalf("expected deterministic XP=40 and TotalCompleted=1, got XP=%d TotalCompleted=%d", st.Stats.XP, st.TotalCompleted)
	}
}

func TestSettingsImportAndAIProxy(t *testing.T) {
	_, ts := newTestApp(t)

	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
	}))
	defer mockAI.Close()

	// Save settings
	r, _ := doJSONRequest(t, http.MethodPost, ts.URL+"/api/settings", map[string]string{
		"url":   mockAI.URL,
		"key":   "sk-test-123",
		"model": "deepseek-chat",
		"theme": "matrix",
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("save settings status = %d", r.StatusCode)
	}

	// Proxy uses saved DB key and endpoint
	r, b := doJSONRequest(t, http.MethodPost, ts.URL+"/api/ai/proxy", map[string]any{"model": "deepseek-chat"}, nil)
	if r.StatusCode != http.StatusOK || !bytes.Contains(b, []byte(`"OK"`)) {
		t.Fatalf("ai proxy failed: status=%d body=%s", r.StatusCode, b)
	}

	// Import backup restores full state atomically
	backup := map[string]any{
		"theme":          "cyberpunk",
		"dailyHighlight": "Ship v2",
		"tasks": []Task{
			{ID: "imp-1", Title: "Imported task", Impact: 7, Urgency: 7, Effort: 3, Quadrant: "q1", PriorityScore: 23.3, XpReward: 32},
		},
		"brainDump": []BrainDump{
			{ID: "bd-1", Text: "Newest idea"},
			{ID: "bd-2", Text: "Older idea"},
		},
		"history": []HistoryLog{
			{Title: "Newest done", XP: 40, Weight: 20, CompletedAt: "2026/12/16 12:00"},
			{Title: "Older done", XP: 30, Weight: 15, CompletedAt: "2026/12/15 12:00"},
		},
		"gamification": map[string]any{"xp": 320, "level": 3},
		"streak":       map[string]any{"count": 4, "best": 7, "lastActiveDate": "2026-12-16"},
		"apiConfig":    map[string]string{"url": mockAI.URL, "key": "sk-imported", "model": "deepseek-reasoner"},
	}

	r, b = doJSONRequest(t, http.MethodPost, ts.URL+"/api/import", backup, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("import failed: %d %s", r.StatusCode, b)
	}
	var imported AppState
	_ = json.Unmarshal(b, &imported)
	if imported.Stats.Theme != "cyberpunk" || imported.Stats.DailyHighlight != "Ship v2" || imported.Stats.XP != 320 || imported.Stats.Level != 3 {
		t.Fatalf("unexpected imported stats: %+v", imported.Stats)
	}
	if len(imported.Tasks) != 1 || len(imported.BrainDump) != 2 || imported.BrainDump[0].ID != "bd-1" {
		t.Fatalf("unexpected imported tasks/brainDump: tasks=%+v dump=%+v", imported.Tasks, imported.BrainDump)
	}
	if len(imported.History) != 2 || imported.History[0].Title != "Newest done" {
		t.Fatalf("history order not preserved: %+v", imported.History)
	}
}
