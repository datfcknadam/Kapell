package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"kapell/internal/domain"
	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

const Lease = 20 * time.Second

var ErrLease = errors.New("task unavailable or lease lost")

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "state.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS tasks (
		id TEXT PRIMARY KEY, payload BLOB NOT NULL, owner TEXT NOT NULL DEFAULT '',
		expires INTEGER NOT NULL DEFAULT 0, cancelled INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE IF NOT EXISTS workflow_updates (id TEXT PRIMARY KEY, payload BLOB NOT NULL);
		CREATE TABLE IF NOT EXISTS quotas (name TEXT PRIMARY KEY, reset INTEGER NOT NULL);
		CREATE TABLE IF NOT EXISTS optimization_runs (id TEXT PRIMARY KEY, payload BLOB NOT NULL);
		CREATE TABLE IF NOT EXISTS optimization_state (singleton INTEGER PRIMARY KEY CHECK(singleton=1), active TEXT NOT NULL, previous TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS optimization_background (singleton INTEGER PRIMARY KEY CHECK(singleton=1), checked_at INTEGER NOT NULL, payload BLOB NOT NULL);
		INSERT OR IGNORE INTO optimization_state(singleton, active, previous) VALUES(1, '', '');`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Create(t *domain.Task) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT INTO tasks(id,payload) VALUES(?,?)", t.ID, b)
	return err
}

func (s *Store) Get(id string) (domain.Task, error) {
	var t domain.Task
	var b []byte
	err := s.db.QueryRow("SELECT payload FROM tasks WHERE id=?", id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("task %s does not exist", id)
	}
	if err != nil {
		return t, err
	}
	return t, json.Unmarshal(b, &t)
}

func (s *Store) List() ([]domain.Task, error) {
	rows, err := s.db.Query("SELECT payload FROM tasks ORDER BY rowid DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []domain.Task
	for rows.Next() {
		var t domain.Task
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &t); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

func requireRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrLease
	}
	return err
}

func (s *Store) Claim(id, owner string) error {
	return s.claim(id, owner, false)
}

// ClaimFollowUp acquires the conversation for a new explicit user request.
// A cancellation of the previous execution must not cancel the new one.
func (s *Store) ClaimFollowUp(id, owner string) error {
	return s.claim(id, owner, true)
}

func (s *Store) claim(id, owner string, followUp bool) error {
	now := time.Now()
	return requireRow(s.db.Exec("UPDATE tasks SET owner=?,expires=?,cancelled=CASE WHEN ? THEN 0 ELSE cancelled END WHERE id=? AND (owner='' OR expires<=?)", owner, now.Add(Lease).UnixMilli(), followUp, id, now.UnixMilli()))
}

func (s *Store) Save(t *domain.Task, owner string) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return requireRow(s.db.Exec("UPDATE tasks SET payload=? WHERE id=? AND owner=? AND expires>?", b, t.ID, owner, time.Now().UnixMilli()))
}

func (s *Store) Finish(t *domain.Task, owner string) error {
	cancelled := *t
	if t.State != "cancelled" {
		cancelled.State, cancelled.Message = "cancelled", "task cancelled"
		events := append([]domain.Event(nil), t.Events...)
		if len(events) > 0 {
			events[len(events)-1] = domain.Event{At: time.Now(), Message: cancelled.Message}
		}
		cancelled.Events = events
	}
	normal, err := json.Marshal(t)
	if err != nil {
		return err
	}
	cancellation, err := json.Marshal(&cancelled)
	if err != nil {
		return err
	}
	var requested bool
	err = s.db.QueryRow("UPDATE tasks SET payload=CASE WHEN cancelled=1 THEN ? ELSE ? END WHERE id=? AND owner=? AND expires>? RETURNING cancelled",
		cancellation, normal, t.ID, owner, time.Now().UnixMilli()).Scan(&requested)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLease
	}
	if err == nil && requested {
		*t = cancelled
	}
	return err
}

func (s *Store) Release(id, owner string) error {
	_, err := s.db.Exec("UPDATE tasks SET owner='',expires=0 WHERE id=? AND owner=?", id, owner)
	return err
}

func (s *Store) Renew(ctx context.Context, id, owner string) (bool, error) {
	now := time.Now()
	var cancelled bool
	err := s.db.QueryRowContext(ctx, "UPDATE tasks SET expires=? WHERE id=? AND owner=? AND expires>? RETURNING cancelled", now.Add(Lease).UnixMilli(), id, owner, now.UnixMilli()).Scan(&cancelled)
	return cancelled, err
}

func (s *Store) Cancel(id string) error {
	return requireRow(s.db.Exec(`UPDATE tasks SET cancelled=CASE
		WHEN json_extract(CAST(payload AS TEXT),'$.state') IN ('completed','failed','cancelled') THEN cancelled ELSE 1 END WHERE id=?`, id))
}

func (s *Store) Block(name string, reset time.Time) error {
	until := int64(0)
	if !reset.IsZero() {
		until = reset.UnixMilli()
	}
	_, err := s.db.Exec(`INSERT INTO quotas VALUES(?,?) ON CONFLICT(name) DO UPDATE SET reset=
		CASE WHEN quotas.reset=0 OR excluded.reset=0 THEN 0 ELSE max(quotas.reset,excluded.reset) END`, name, until)
	return err
}

func (s *Store) Quota(name string) (domain.Quota, error) {
	q := domain.Quota{State: "unknown", Scope: domain.QuotaUnknown}
	var reset int64
	err := s.db.QueryRow("SELECT reset FROM quotas WHERE name=?", name).Scan(&reset)
	if errors.Is(err, sql.ErrNoRows) {
		return q, nil
	}
	if err != nil {
		return q, err
	}
	if reset == 0 {
		q.State = "exhausted"
	} else if at := time.UnixMilli(reset); time.Now().Before(at) {
		q.State, q.ResetsAt = "exhausted", at
	}
	return q, nil
}

func (s *Store) ClearQuota(name string) error {
	_, err := s.db.Exec("DELETE FROM quotas WHERE name=?", name)
	return err
}

func (s *Store) Queue(id string, payload []byte) error {
	_, err := s.db.Exec("INSERT INTO workflow_updates VALUES(?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload", id, payload)
	return err
}

func (s *Store) Queued(id string) ([]byte, error) {
	var payload []byte
	err := s.db.QueryRow("SELECT payload FROM workflow_updates WHERE id=?", id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return payload, err
}

func (s *Store) ApplyQueued(t *domain.Task, owner string, queued []byte) error {
	payload, err := json.Marshal(t)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireRow(tx.Exec("UPDATE tasks SET payload=? WHERE id=? AND owner=? AND expires>?", payload, t.ID, owner, time.Now().UnixMilli())); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM workflow_updates WHERE id=? AND payload=?", t.ID, queued); err != nil {
		return err
	}
	return tx.Commit()
}

type ModelStats struct {
	Provider, Model, Transport, Kind    string
	Success, Failure, LatencyMS, Tokens int64
}

func (s *Store) History(exclude string) ([]ModelStats, error) {
	rows, err := s.db.Query(`SELECT
		json_extract(a.value,'$.provider'),json_extract(a.value,'$.model'),
		coalesce(json_extract(a.value,'$.transport'),''),
		coalesce(json_extract(a.value,'$.kind'),json_extract(CAST(t.payload AS TEXT),'$.kind'),''),
		sum(CASE WHEN json_extract(a.value,'$.status')='succeeded' AND coalesce(json_extract(a.value,'$.validation_passed'),1)=1 THEN 1 ELSE 0 END),
		sum(CASE WHEN NOT (json_extract(a.value,'$.status')='succeeded' AND coalesce(json_extract(a.value,'$.validation_passed'),1)=1) THEN 1 ELSE 0 END),
		coalesce(CAST(avg(CASE WHEN json_extract(a.value,'$.status')='succeeded' AND coalesce(json_extract(a.value,'$.validation_passed'),1)=1 THEN json_extract(a.value,'$.duration_ms') END) AS INTEGER),0),
		coalesce(CAST(avg(CASE WHEN json_extract(a.value,'$.status')='succeeded' AND coalesce(json_extract(a.value,'$.validation_passed'),1)=1
			THEN coalesce(json_extract(a.value,'$.usage.uncached'),json_extract(a.value,'$.usage.input')) + json_extract(a.value,'$.usage.output') END) AS INTEGER),0)
		FROM tasks t,json_each(CAST(t.payload AS TEXT),'$.attempts') AS a
		WHERE t.id!=? AND json_extract(a.value,'$.status') IN ('succeeded','failed','no_progress','validation_failed')
			AND NOT EXISTS (
			SELECT 1 FROM json_each(CAST(t.payload AS TEXT),'$.config.Providers') p
			WHERE p.key=json_extract(a.value,'$.provider') AND json_extract(p.value,'$.Kind')='chatgpt')
		GROUP BY 1,2,3,4`, exclude)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []ModelStats
	for rows.Next() {
		var m ModelStats
		if err := rows.Scan(&m.Provider, &m.Model, &m.Transport, &m.Kind, &m.Success, &m.Failure, &m.LatencyMS, &m.Tokens); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}
