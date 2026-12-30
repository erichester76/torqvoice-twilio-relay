// Package queue is a durable SQLite webhook queue.
package queue

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	StatusPending    = "pending"
	StatusDelivering = "delivering"
	StatusDelivered  = "delivered"
	StatusHeld       = "held"
	StatusPurged     = "purged"
)

// Item is one persisted Twilio webhook.
type Item struct {
	ID              int64
	IdempotencyKey  string
	Method          string
	Path            string
	Query           string
	HeadersJSON     string
	Body            []byte
	ContentType     string
	ReceivedAt      time.Time
	ConversationKey string
	Status          string
	Attempts        int
	NextAttemptAt   time.Time
	LastError       string
	LastStatusCode  int
	DeliveredAt     *time.Time
	AlertedAt       *time.Time
	Forward         bool
}

// Stats is a snapshot of queue health.
type Stats struct {
	Pending         int        `json:"pending"`
	Delivering      int        `json:"delivering"`
	Held            int        `json:"held"`
	Delivered       int        `json:"delivered"`
	OldestPendingAt *time.Time `json:"oldest_pending_at,omitempty"`
	OldestAgeSec    float64    `json:"oldest_age_seconds"`
	MaxAttempts     int        `json:"max_attempts"`
}

// Store is a SQLite-backed queue.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the queue database under dataDir.
func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "queue.db")
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.recoverDelivering(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS items (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  idempotency_key TEXT NOT NULL UNIQUE,
  method TEXT NOT NULL,
  path TEXT NOT NULL,
  query TEXT NOT NULL,
  headers_json TEXT NOT NULL,
  body BLOB NOT NULL,
  content_type TEXT NOT NULL DEFAULT '',
  received_at INTEGER NOT NULL,
  conversation_key TEXT NOT NULL,
  status TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL,
  last_error TEXT NOT NULL DEFAULT '',
  last_status_code INTEGER NOT NULL DEFAULT 0,
  delivered_at INTEGER,
  alerted_at INTEGER,
  forward INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS idx_items_work ON items(status, next_attempt_at, conversation_key, id);
CREATE INDEX IF NOT EXISTS idx_items_received ON items(received_at);
`)
	return err
}

func (s *Store) recoverDelivering() error {
	_, err := s.db.Exec(`UPDATE items SET status = ? WHERE status = ?`, StatusPending, StatusDelivering)
	return err
}

// Enqueue persists a webhook. If the idempotency key already exists, the
// existing row is returned and inserted is false.
func (s *Store) Enqueue(item Item) (stored Item, inserted bool, err error) {
	if item.ReceivedAt.IsZero() {
		item.ReceivedAt = time.Now().UTC()
	}
	if item.NextAttemptAt.IsZero() {
		item.NextAttemptAt = item.ReceivedAt
	}
	if item.Status == "" {
		if item.Forward {
			item.Status = StatusPending
		} else {
			item.Status = StatusHeld
		}
	}
	if item.HeadersJSON == "" {
		item.HeadersJSON = "{}"
	}
	res, err := s.db.Exec(`
INSERT INTO items (
  idempotency_key, method, path, query, headers_json, body, content_type,
  received_at, conversation_key, status, attempts, next_attempt_at, forward
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
ON CONFLICT(idempotency_key) DO NOTHING
`, item.IdempotencyKey, item.Method, item.Path, item.Query, item.HeadersJSON, item.Body, item.ContentType,
		item.ReceivedAt.UTC().UnixNano(), item.ConversationKey, item.Status,
		item.NextAttemptAt.UTC().UnixNano(), boolToInt(item.Forward))
	if err != nil {
		return Item{}, false, err
	}
	n, _ := res.RowsAffected()
	stored, err = s.GetByKey(item.IdempotencyKey)
	return stored, n == 1, err
}

func (s *Store) GetByKey(key string) (Item, error) {
	return scanItem(s.db.QueryRow(itemSelect+` WHERE idempotency_key = ?`, key))
}

func (s *Store) Get(id int64) (Item, error) {
	return scanItem(s.db.QueryRow(itemSelect+` WHERE id = ?`, id))
}

const itemSelect = `
SELECT id, idempotency_key, method, path, query, headers_json, body, content_type,
       received_at, conversation_key, status, attempts, next_attempt_at, last_error,
       last_status_code, delivered_at, alerted_at, forward
FROM items`

type scanner interface {
	Scan(dest ...any) error
}

func scanItem(row scanner) (Item, error) {
	var it Item
	var received, next int64
	var delivered, alerted sql.NullInt64
	var forward int
	err := row.Scan(&it.ID, &it.IdempotencyKey, &it.Method, &it.Path, &it.Query, &it.HeadersJSON, &it.Body, &it.ContentType,
		&received, &it.ConversationKey, &it.Status, &it.Attempts, &next, &it.LastError,
		&it.LastStatusCode, &delivered, &alerted, &forward)
	if err != nil {
		return Item{}, err
	}
	it.ReceivedAt = time.Unix(0, received).UTC()
	it.NextAttemptAt = time.Unix(0, next).UTC()
	it.DeliveredAt = nanoPtr(delivered)
	it.AlertedAt = nanoPtr(alerted)
	it.Forward = forward == 1
	return it, nil
}

// Claim locks the oldest ready item whose conversation has no in-flight or
// earlier pending work. Returns sql.ErrNoRows when nothing is ready.
func (s *Store) Claim(now time.Time) (Item, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRow(`
SELECT i.id FROM items i
WHERE i.status = ? AND i.forward = 1 AND i.next_attempt_at <= ?
  AND NOT EXISTS (
    SELECT 1 FROM items j
    WHERE j.conversation_key = i.conversation_key
      AND j.id != i.id
      AND (
        j.status = ?
        OR (j.status = ? AND j.forward = 1 AND j.id < i.id)
      )
  )
ORDER BY i.id
LIMIT 1
`, StatusPending, now.UTC().UnixNano(), StatusDelivering, StatusPending).Scan(&id)
	if err != nil {
		return Item{}, err
	}
	res, err := tx.Exec(`UPDATE items SET status = ? WHERE id = ? AND status = ?`, StatusDelivering, id, StatusPending)
	if err != nil {
		return Item{}, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return Item{}, sql.ErrNoRows
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	return s.Get(id)
}

// MarkDelivered records a 2xx delivery.
func (s *Store) MarkDelivered(id int64, statusCode int, at time.Time) error {
	_, err := s.db.Exec(`
UPDATE items SET status = ?, last_status_code = ?, last_error = '', delivered_at = ?, attempts = attempts + 1
WHERE id = ?`, StatusDelivered, statusCode, at.UTC().UnixNano(), id)
	return err
}

// MarkRetry schedules another attempt after a failed delivery.
func (s *Store) MarkRetry(id int64, statusCode int, lastError string, next time.Time) error {
	_, err := s.db.Exec(`
UPDATE items SET status = ?, last_status_code = ?, last_error = ?, next_attempt_at = ?, attempts = attempts + 1
WHERE id = ?`, StatusPending, statusCode, truncate(lastError, 1000), next.UTC().UnixNano(), id)
	return err
}

// RetryNow makes a pending, held, or delivered item eligible immediately.
func (s *Store) RetryNow(id int64) error {
	res, err := s.db.Exec(`
UPDATE items SET status = ?, forward = 1, next_attempt_at = ?, last_error = ''
WHERE id = ? AND status != ?`, StatusPending, time.Now().UTC().UnixNano(), id, StatusPurged)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// Purge marks an item purged so it is no longer delivered. The idempotency
// key is kept until retention expires so a Twilio retry is still absorbed.
func (s *Store) Purge(id int64) error {
	res, err := s.db.Exec(`UPDATE items SET status = ? WHERE id = ? AND status != ?`, StatusPurged, id, StatusPurged)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// List returns items, newest first. status may be empty for all.
func (s *Store) List(status string, limit int) ([]Item, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if status == "" {
		rows, err = s.db.Query(itemSelect+` ORDER BY id DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.Query(itemSelect+` WHERE status = ? ORDER BY id DESC LIMIT ?`, status, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// Stats returns queue counters.
func (s *Store) Stats(now time.Time) (Stats, error) {
	var st Stats
	rows, err := s.db.Query(`SELECT status, COUNT(*) FROM items GROUP BY status`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return st, err
		}
		switch status {
		case StatusPending:
			st.Pending = n
		case StatusDelivering:
			st.Delivering = n
		case StatusHeld:
			st.Held = n
		case StatusDelivered:
			st.Delivered = n
		}
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	var oldest sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(received_at) FROM items WHERE status IN (?, ?)`, StatusPending, StatusDelivering).Scan(&oldest); err != nil {
		return st, err
	}
	if oldest.Valid {
		t := time.Unix(0, oldest.Int64).UTC()
		st.OldestPendingAt = &t
		st.OldestAgeSec = now.Sub(t).Seconds()
		if st.OldestAgeSec < 0 {
			st.OldestAgeSec = 0
		}
	}
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(attempts), 0) FROM items WHERE status IN (?, ?)`, StatusPending, StatusDelivering).Scan(&st.MaxAttempts)
	return st, nil
}

// DueAlerts returns pending/held items older than cutoff that have not been alerted.
func (s *Store) DueAlerts(cutoff time.Time) ([]Item, error) {
	rows, err := s.db.Query(itemSelect+`
WHERE status IN (?, ?, ?) AND alerted_at IS NULL AND received_at <= ?
ORDER BY id`, StatusPending, StatusDelivering, StatusHeld, cutoff.UTC().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) MarkAlerted(id int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE items SET alerted_at = ? WHERE id = ?`, at.UTC().UnixNano(), id)
	return err
}

// ExpireDedup deletes delivered and purged rows older than retention so the
// database does not grow without bound. Pending work is never expired.
func (s *Store) ExpireDedup(olderThan time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM items WHERE status IN (?, ?) AND received_at < ?`,
		StatusDelivered, StatusPurged, olderThan.UTC().UnixNano())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Headers decodes the stored header map.
func (it Item) Headers() map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(it.HeadersJSON), &out)
	return out
}

func nanoPtr(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(0, v.Int64).UTC()
	return &t
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// PublicItem is the admin JSON view. Bodies are omitted.
type PublicItem struct {
	ID              int64      `json:"id"`
	IdempotencyKey  string     `json:"idempotency_key"`
	Method          string     `json:"method"`
	Path            string     `json:"path"`
	Query           string     `json:"query"`
	ReceivedAt      time.Time  `json:"received_at"`
	ConversationKey string     `json:"conversation_key"`
	Status          string     `json:"status"`
	Attempts        int        `json:"attempts"`
	NextAttemptAt   time.Time  `json:"next_attempt_at"`
	LastError       string     `json:"last_error,omitempty"`
	LastStatusCode  int        `json:"last_status_code,omitempty"`
	DeliveredAt     *time.Time `json:"delivered_at,omitempty"`
	Forward         bool       `json:"forward"`
}

func (it Item) Public() PublicItem {
	return PublicItem{
		ID: it.ID, IdempotencyKey: it.IdempotencyKey, Method: it.Method, Path: it.Path, Query: it.Query,
		ReceivedAt: it.ReceivedAt, ConversationKey: it.ConversationKey, Status: it.Status, Attempts: it.Attempts,
		NextAttemptAt: it.NextAttemptAt, LastError: it.LastError, LastStatusCode: it.LastStatusCode,
		DeliveredAt: it.DeliveredAt, Forward: it.Forward,
	}
}

// FormatTarget rebuilds path?query for logs without the body.
func FormatTarget(path, query string) string {
	if query == "" {
		return path
	}
	if strings.HasPrefix(query, "?") {
		return path + query
	}
	return path + "?" + query
}

func ErrNotFound(err error) bool { return err == sql.ErrNoRows }

func WrapOpenError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("open queue: %w", err)
}
