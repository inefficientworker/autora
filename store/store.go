package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a requested task does not exist.
var ErrNotFound = errors.New("task not found")

// Store persists scheduled launch tasks in SQLite.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite database at dbPath and runs schema migrations.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("creating db directory %s: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite %s: %w", dbPath, err)
	}
	// SQLite allows one writer at a time; a single pooled connection avoids intra-process lock contention.
	db.SetMaxOpenConns(1)

	if err := configureAndMigrate(db, dbPath == ":memory:"); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func configureAndMigrate(db *sql.DB, isMemory bool) error {
	if !isMemory {
		if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
			return fmt.Errorf("enabling WAL mode: %w", err)
		}
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000;`); err != nil {
		return fmt.Errorf("setting busy_timeout: %w", err)
	}

	const schema = `
CREATE TABLE IF NOT EXISTS tasks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	chat_id INTEGER NOT NULL,
	created_by INTEGER NOT NULL,
	status TEXT NOT NULL,
	instance_spec_json TEXT NOT NULL,
	schedule_spec_json TEXT NOT NULL,
	attempt_count INTEGER NOT NULL DEFAULT 0,
	next_ad_index INTEGER NOT NULL DEFAULT 0,
	last_attempt_at TEXT,
	last_error TEXT NOT NULL DEFAULT '',
	next_run_at TEXT,
	launched_instance_id TEXT NOT NULL DEFAULT '',
	launched_public_ip TEXT NOT NULL DEFAULT '',
	launched_private_ip TEXT NOT NULL DEFAULT '',
	launched_ipv6 TEXT NOT NULL DEFAULT '',
	launched_ad TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("migrating tasks schema: %w", err)
	}
	if err := ensureColumn(db, "tasks", "launched_ipv6", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("ensuring launched_ipv6 column: %w", err)
	}
	return nil
}

func ensureColumn(db *sql.DB, table, column, colDef string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + colDef)
	return err
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// CreateTask inserts a new task and returns a copy populated with its ID and timestamps.
func (s *Store) CreateTask(ctx context.Context, task *Task) (*Task, error) {
	now := time.Now().UTC()
	instJSON, err := json.Marshal(task.InstanceSpec)
	if err != nil {
		return nil, fmt.Errorf("marshaling instance spec: %w", err)
	}
	schedJSON, err := json.Marshal(task.ScheduleSpec)
	if err != nil {
		return nil, fmt.Errorf("marshaling schedule spec: %w", err)
	}

	status := task.Status
	if status == "" {
		status = StatusActive
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO tasks (
			name, chat_id, created_by, status,
			instance_spec_json, schedule_spec_json,
			attempt_count, next_ad_index, last_attempt_at, last_error, next_run_at,
			launched_instance_id, launched_public_ip, launched_private_ip, launched_ipv6, launched_ad,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.Name,
		task.ChatID,
		task.CreatedBy,
		string(status),
		string(instJSON),
		string(schedJSON),
		task.AttemptCount,
		task.NextADIndex,
		formatNullTime(task.LastAttemptAt),
		task.LastError,
		formatNullTime(task.NextRunAt),
		task.LaunchedInstanceID,
		task.LaunchedPublicIP,
		task.LaunchedPrivateIP,
		task.LaunchedIPv6,
		task.LaunchedAD,
		now.Format(time.RFC3339Nano),
		now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, fmt.Errorf("inserting task: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("reading inserted task id: %w", err)
	}
	return s.GetTask(ctx, id)
}

const taskSelectCols = `
	id, name, chat_id, created_by, status,
	instance_spec_json, schedule_spec_json,
	attempt_count, next_ad_index, last_attempt_at, last_error, next_run_at,
	launched_instance_id, launched_public_ip, launched_private_ip, launched_ipv6, launched_ad,
	created_at, updated_at`

// GetTask loads a single task by ID.
func (s *Store) GetTask(ctx context.Context, id int64) (*Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+taskSelectCols+` FROM tasks WHERE id = ?`, id)
	task, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("getting task %d: %w", id, err)
	}
	return task, nil
}

// ListTasks returns all tasks ordered newest-first.
func (s *Store) ListTasks(ctx context.Context) ([]*Task, error) {
	return s.queryTasks(ctx, `SELECT `+taskSelectCols+` FROM tasks ORDER BY id DESC`)
}

// ListActiveTasks returns all active tasks ordered oldest-first for recovery.
func (s *Store) ListActiveTasks(ctx context.Context) ([]*Task, error) {
	return s.queryTasks(ctx, `SELECT `+taskSelectCols+` FROM tasks WHERE status = ? ORDER BY id ASC`, string(StatusActive))
}

func (s *Store) queryTasks(ctx context.Context, query string, args ...any) ([]*Task, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying tasks: %w", err)
	}
	defer rows.Close()

	var tasks []*Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning task row: %w", err)
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating task rows: %w", err)
	}
	return tasks, nil
}

// UpdateTaskStatus updates a task's status (e.g. active, paused, expired).
func (s *Store) UpdateTaskStatus(ctx context.Context, id int64, status TaskStatus) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var res sql.Result
	var err error
	if status != StatusActive {
		res, err = s.db.ExecContext(ctx, `UPDATE tasks SET status = ?, next_run_at = NULL, updated_at = ? WHERE id = ?`,
			string(status), now, id)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?`,
			string(status), now, id)
	}
	if err != nil {
		return fmt.Errorf("updating task %d status: %w", id, err)
	}
	return requireAffected(res)
}

// UpdateNextRunAt updates the persisted next scheduled execution timestamp.
func (s *Store) UpdateNextRunAt(ctx context.Context, id int64, nextRunAt *time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET next_run_at = ?, updated_at = ? WHERE id = ?`,
		formatNullTime(nextRunAt), now, id)
	if err != nil {
		return fmt.Errorf("updating task %d next_run_at: %w", id, err)
	}
	return requireAffected(res)
}

// RecordAttemptError increments attempt_count and persists the latest error and AD index.
func (s *Store) RecordAttemptError(ctx context.Context, id int64, attemptAt time.Time, errMsg string, nextADIndex int, nextRunAt *time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks
		SET attempt_count = attempt_count + 1,
		    next_ad_index = ?,
		    last_attempt_at = ?,
		    last_error = ?,
		    next_run_at = ?,
		    updated_at = ?
		WHERE id = ?`,
		nextADIndex,
		attemptAt.UTC().Format(time.RFC3339Nano),
		errMsg,
		formatNullTime(nextRunAt),
		now,
		id,
	)
	if err != nil {
		return fmt.Errorf("recording attempt error for task %d: %w", id, err)
	}
	return requireAffected(res)
}

// RecordSuccess marks a task as succeeded and stores the launched instance metadata.
func (s *Store) RecordSuccess(ctx context.Context, id int64, attemptAt time.Time, instanceID, publicIP, privateIP, ipv6, ad string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks
		SET attempt_count = attempt_count + 1,
		    status = ?,
		    last_attempt_at = ?,
		    last_error = '',
		    next_run_at = NULL,
		    launched_instance_id = ?,
		    launched_public_ip = ?,
		    launched_private_ip = ?,
		    launched_ipv6 = ?,
		    launched_ad = ?,
		    updated_at = ?
		WHERE id = ?`,
		string(StatusSucceeded),
		attemptAt.UTC().Format(time.RFC3339Nano),
		instanceID,
		publicIP,
		privateIP,
		ipv6,
		ad,
		now,
		id,
	)
	if err != nil {
		return fmt.Errorf("recording success for task %d: %w", id, err)
	}
	return requireAffected(res)
}

// DeleteTask permanently removes a task by ID.
func (s *Store) DeleteTask(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting task %d: %w", id, err)
	}
	return requireAffected(res)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(row rowScanner) (*Task, error) {
	var (
		t              Task
		status         string
		instJSON       string
		schedJSON      string
		lastAttemptStr sql.NullString
		nextRunStr     sql.NullString
		createdStr     string
		updatedStr     string
	)

	err := row.Scan(
		&t.ID,
		&t.Name,
		&t.ChatID,
		&t.CreatedBy,
		&status,
		&instJSON,
		&schedJSON,
		&t.AttemptCount,
		&t.NextADIndex,
		&lastAttemptStr,
		&t.LastError,
		&nextRunStr,
		&t.LaunchedInstanceID,
		&t.LaunchedPublicIP,
		&t.LaunchedPrivateIP,
		&t.LaunchedIPv6,
		&t.LaunchedAD,
		&createdStr,
		&updatedStr,
	)
	if err != nil {
		return nil, err
	}

	t.Status = TaskStatus(status)
	if err := json.Unmarshal([]byte(instJSON), &t.InstanceSpec); err != nil {
		return nil, fmt.Errorf("unmarshaling instance_spec_json: %w", err)
	}
	if err := json.Unmarshal([]byte(schedJSON), &t.ScheduleSpec); err != nil {
		return nil, fmt.Errorf("unmarshaling schedule_spec_json: %w", err)
	}

	if lastAttemptStr.Valid && lastAttemptStr.String != "" {
		parsed, err := time.Parse(time.RFC3339Nano, lastAttemptStr.String)
		if err != nil {
			return nil, fmt.Errorf("parsing last_attempt_at: %w", err)
		}
		t.LastAttemptAt = &parsed
	}
	if nextRunStr.Valid && nextRunStr.String != "" {
		parsed, err := time.Parse(time.RFC3339Nano, nextRunStr.String)
		if err != nil {
			return nil, fmt.Errorf("parsing next_run_at: %w", err)
		}
		t.NextRunAt = &parsed
	}

	createdAt, err := time.Parse(time.RFC3339Nano, createdStr)
	if err != nil {
		return nil, fmt.Errorf("parsing created_at: %w", err)
	}
	updatedAt, err := time.Parse(time.RFC3339Nano, updatedStr)
	if err != nil {
		return nil, fmt.Errorf("parsing updated_at: %w", err)
	}
	t.CreatedAt = createdAt
	t.UpdatedAt = updatedAt

	return &t, nil
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(time.RFC3339Nano), Valid: true}
}

func requireAffected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
