package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"rea-anything/server/internal/origin"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusFailed    = "failed"

	KeyPlatform = "platform"
	KeyUser     = "user"

	schemaWait  = 15 * time.Second
	schemaRetry = 50 * time.Millisecond
)

var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidTransition = errors.New("invalid state transition")
	ErrJobRunning        = errors.New("job is running")
	ErrJobPublished      = errors.New("job is published")
	ErrTakenDown         = errors.New("sample was taken down")
)

type Upload struct {
	ID        string
	Owner     string
	SHA256    string
	Filename  string
	Kind      string
	Size      int64
	Path      string
	CreatedAt time.Time
	ExpiresAt time.Time
	DeletedAt *time.Time
}

type Job struct {
	ID         string
	UploadID   string
	Owner      string
	Status     string
	KeySource  string
	Error      string
	Report     string
	SpentUSD   float64
	Steps      int
	Overview   string
	Redactions int
	TakenDown  bool
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

type Evidence struct {
	Source string         `json:"source"`
	Detail string         `json:"detail,omitempty"`
	Origin *origin.Origin `json:"origin,omitempty"`
}

type Finding struct {
	Seq        int        `json:"seq"`
	Category   string     `json:"category"`
	Label      string     `json:"label"`
	Summary    string     `json:"summary"`
	Evidence   []Evidence `json:"evidence"`
	Confidence string     `json:"confidence"`
	CreatedAt  time.Time  `json:"time"`
}

type Result struct {
	Status     string
	Error      string
	Report     string
	SpentUSD   float64
	Steps      int
	Redactions int
}

type Store struct {
	db *sql.DB
}

func Open(ctx context.Context, path string) (*Store, error) {
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "foreign_keys(1)")
	query.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+path+"?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := applySchema(ctx, db); err != nil {
		return nil, errors.Join(fmt.Errorf("apply schema: %w", err), db.Close())
	}
	return &Store{db: db}, nil
}

func applySchema(ctx context.Context, db *sql.DB) error {
	if err := retryBusy(ctx, func() error {
		_, err := db.ExecContext(ctx, schema)
		return err
	}); err != nil {
		return err
	}
	for _, index := range droppedIndexes {
		if err := retryBusy(ctx, func() error {
			_, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS `+index)
			return err
		}); err != nil {
			return fmt.Errorf("drop index %s: %w", index, err)
		}
	}
	for _, table := range droppedTables {
		if err := retryBusy(ctx, func() error {
			_, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS `+table)
			return err
		}); err != nil {
			return fmt.Errorf("drop table %s: %w", table, err)
		}
	}
	for _, dropped := range droppedColumns {
		if err := retryBusy(ctx, func() error { return dropColumn(ctx, db, dropped) }); err != nil {
			return fmt.Errorf("drop column %s.%s: %w", dropped.table, dropped.name, err)
		}
	}
	return nil
}

func dropColumn(ctx context.Context, db *sql.DB, dropped column) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, dropped.table, dropped.name).Scan(&present); err != nil {
		return err
	}
	if present > 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+dropped.table+` DROP COLUMN `+dropped.name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func retryBusy(ctx context.Context, apply func() error) error {
	deadline := time.Now().Add(schemaWait)
	for {
		err := apply()
		if err == nil || !strings.Contains(err.Error(), "SQLITE_BUSY") || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(schemaRetry):
		}
	}
}

func (s *Store) Close() error {
	return s.db.Close()
}

func millis(t time.Time) int64 {
	return t.UnixMilli()
}

func fromMillis(v int64) time.Time {
	return time.UnixMilli(v).UTC()
}

func optionalTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMillis(v.Int64)
	return &t
}

func (s *Store) CreateUpload(ctx context.Context, u Upload) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO uploads (id, owner, sha256, filename, kind, size, path, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Owner, u.SHA256, u.Filename, u.Kind, u.Size, u.Path, millis(u.CreatedAt), millis(u.ExpiresAt))
	if err != nil {
		return fmt.Errorf("create upload: %w", err)
	}
	return nil
}

const uploadColumns = `id, owner, sha256, filename, kind, size, path, created_at, expires_at, deleted_at`

func scanUpload(row interface{ Scan(...any) error }) (Upload, error) {
	var u Upload
	var created, expires int64
	var deleted sql.NullInt64
	if err := row.Scan(&u.ID, &u.Owner, &u.SHA256, &u.Filename, &u.Kind, &u.Size, &u.Path, &created, &expires, &deleted); err != nil {
		return Upload{}, err
	}
	u.CreatedAt, u.ExpiresAt, u.DeletedAt = fromMillis(created), fromMillis(expires), optionalTime(deleted)
	return u, nil
}

func (s *Store) GetUpload(ctx context.Context, id string) (Upload, error) {
	u, err := scanUpload(s.db.QueryRowContext(ctx, `SELECT `+uploadColumns+` FROM uploads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Upload{}, ErrNotFound
	}
	if err != nil {
		return Upload{}, fmt.Errorf("get upload: %w", err)
	}
	return u, nil
}

func (s *Store) ExpiredUploads(ctx context.Context, now time.Time) (uploads []Upload, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+uploadColumns+` FROM uploads u WHERE deleted_at IS NULL AND expires_at <= ?
		 AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.upload_id = u.id AND j.status IN (?, ?)) ORDER BY expires_at`,
		millis(now), StatusQueued, StatusRunning)
	if err != nil {
		return nil, fmt.Errorf("list expired uploads: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, fmt.Errorf("scan upload: %w", err)
		}
		uploads = append(uploads, u)
	}
	return uploads, rows.Err()
}

func (s *Store) MarkUploadDeleted(ctx context.Context, id string, now time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE uploads SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`, millis(now), id)
	return expectOneRow(result, err, "mark upload deleted", ErrNotFound)
}

func expectOneRow(result sql.Result, err error, action string, otherwise error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if affected != 1 {
		return fmt.Errorf("%s: %w", action, otherwise)
	}
	return nil
}

func (s *Store) CreateJob(ctx context.Context, j Job, sealedKey []byte) (err error) {
	source := KeyPlatform
	if sealedKey != nil {
		source = KeyUser
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	inserted, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (id, upload_id, owner, status, key_source, created_at)
		 SELECT ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM takedowns t JOIN uploads u ON u.sha256 = t.sha256 WHERE u.id = ?)`,
		j.ID, j.UploadID, j.Owner, StatusQueued, source, millis(j.CreatedAt), j.UploadID)
	if err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	rows, err := inserted.RowsAffected()
	if err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("create job: %w", ErrTakenDown)
	}
	if sealedKey != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_keys (job_id, sealed, created_at) VALUES (?, ?, ?)`, j.ID, sealedKey, millis(j.CreatedAt)); err != nil {
			return fmt.Errorf("store sealed key: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	return nil
}

func (s *Store) TakeJobKey(ctx context.Context, jobID string) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx, `DELETE FROM job_keys WHERE job_id = ? RETURNING sealed`, jobID).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("take job key: %w", err)
	}
	return sealed, nil
}

func (s *Store) DeleteOrphanKeys(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM job_keys WHERE job_id IN (SELECT id FROM jobs WHERE status <> ?)`, StatusQueued)
	if err != nil {
		return 0, fmt.Errorf("delete orphan keys: %w", err)
	}
	return result.RowsAffected()
}

func (s *Store) count(ctx context.Context, action, query string, args ...any) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("%s: %w", action, err)
	}
	return n, nil
}

func (s *Store) ActiveJobs(ctx context.Context, owner string) (int, error) {
	return s.count(ctx, "count active jobs", `SELECT COUNT(*) FROM jobs WHERE owner = ? AND status IN (?, ?)`, owner, StatusQueued, StatusRunning)
}

func (s *Store) QueuedJobs(ctx context.Context) (int, error) {
	return s.count(ctx, "count queued jobs", `SELECT COUNT(*) FROM jobs WHERE status = ?`, StatusQueued)
}

func (s *Store) RecordEvent(ctx context.Context, subject string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO rate_events (subject, at) VALUES (?, ?)`, subject, millis(at)); err != nil {
		return fmt.Errorf("record rate event: %w", err)
	}
	return nil
}

func (s *Store) EventsSince(ctx context.Context, subject string, since time.Time) (int, error) {
	return s.count(ctx, "count rate events", `SELECT COUNT(*) FROM rate_events WHERE subject = ? AND at > ?`, subject, millis(since))
}

func (s *Store) PruneEvents(ctx context.Context, before time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM rate_events WHERE at <= ?`, millis(before)); err != nil {
		return fmt.Errorf("prune rate events: %w", err)
	}
	return nil
}

const jobColumns = `id, upload_id, owner, status, key_source, error, report, spent_usd, steps, overview, redactions, taken_down, created_at, started_at, finished_at`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var created int64
	var started, finished sql.NullInt64
	if err := row.Scan(&j.ID, &j.UploadID, &j.Owner, &j.Status, &j.KeySource, &j.Error, &j.Report, &j.SpentUSD, &j.Steps, &j.Overview, &j.Redactions, &j.TakenDown, &created, &started, &finished); err != nil {
		return Job{}, err
	}
	j.CreatedAt, j.StartedAt, j.FinishedAt = fromMillis(created), optionalTime(started), optionalTime(finished)
	return j, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (Job, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("get job: %w", err)
	}
	return j, nil
}

func (s *Store) ClaimNextJob(ctx context.Context, now time.Time) (Job, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx,
		`UPDATE jobs SET status = ?, started_at = ? WHERE id = (SELECT id FROM jobs WHERE status = ? ORDER BY created_at, id LIMIT 1) RETURNING `+jobColumns,
		StatusRunning, millis(now), StatusQueued))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("claim job: %w", err)
	}
	return j, nil
}

type Lane string

const (
	LanePlatform Lane = "platform"
	LaneUser     Lane = "user"
	LaneRemote   Lane = "remote"
)

const ownerFreeForUserKey = `(key_source = '` + KeyUser + `' AND owner NOT IN (SELECT owner FROM jobs WHERE status = '` + StatusRunning + `' AND key_source = '` + KeyUser + `'))`

var laneQueries = map[Lane]string{
	LanePlatform: `SELECT id FROM jobs WHERE status = ? AND (key_source = '` + KeyPlatform + `' OR ` + ownerFreeForUserKey + `)
		ORDER BY key_source <> '` + KeyPlatform + `', created_at, id LIMIT 1`,
	LaneUser:   `SELECT id FROM jobs WHERE status = ? AND ` + ownerFreeForUserKey + ` ORDER BY created_at, id LIMIT 1`,
	LaneRemote: `SELECT id FROM jobs WHERE status = ? AND key_source = '` + KeyPlatform + `' ORDER BY created_at, id LIMIT 1`,
}

func (s *Store) ClaimNextJobIn(ctx context.Context, lane Lane, now time.Time) (Job, error) {
	pick, ok := laneQueries[lane]
	if !ok {
		return Job{}, fmt.Errorf("claim job: unknown lane %q", lane)
	}
	j, err := scanJob(s.db.QueryRowContext(ctx,
		`UPDATE jobs SET status = ?, started_at = ? WHERE id = (`+pick+`) RETURNING `+jobColumns,
		StatusRunning, millis(now), StatusQueued))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("claim job in %s lane: %w", lane, err)
	}
	return j, nil
}

var ErrReturnedTooOften = errors.New("the job went back to the queue too often")

func (s *Store) ReturnToQueue(ctx context.Context, id string, most int, now time.Time) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("return job: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	var returns int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT returns FROM job_returns WHERE job_id = ?), 0)`, id).Scan(&returns); err != nil {
		return fmt.Errorf("return job: %w", err)
	}
	if returns >= most {
		return ErrReturnedTooOften
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = ?, started_at = NULL, steps = 0, spent_usd = 0 WHERE id = ? AND status = ? AND key_source = ? AND steps = 0 AND spent_usd = 0`,
		StatusQueued, id, StatusRunning, KeyPlatform)
	if err := expectOneRow(result, err, "return job", ErrInvalidTransition); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO job_returns (job_id, returns, returned_at) VALUES (?, 1, ?)
		 ON CONFLICT (job_id) DO UPDATE SET returns = returns + 1, returned_at = excluded.returned_at`, id, millis(now)); err != nil {
		return fmt.Errorf("return job: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_activity WHERE job_id = ?`, id); err != nil {
		return fmt.Errorf("return job: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_prep WHERE job_id = ?`, id); err != nil {
		return fmt.Errorf("return job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("return job: %w", err)
	}
	return nil
}

func (s *Store) FinishJob(ctx context.Context, id string, r Result, now time.Time) error {
	if r.Status == StatusQueued || r.Status == StatusRunning || r.Status == "" {
		return fmt.Errorf("finish job with status %q: %w", r.Status, ErrInvalidTransition)
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET status = ?, error = ?, report = ?, spent_usd = ?, steps = ?, redactions = ?, finished_at = ? WHERE id = ? AND status = ?`,
		r.Status, r.Error, r.Report, r.SpentUSD, r.Steps, r.Redactions, millis(now), id, StatusRunning)
	if err := expectOneRow(result, err, "finish job", ErrInvalidTransition); err != nil {
		return err
	}
	if r.Status == StatusCompleted {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE uploads SET expires_at = MIN(expires_at, ?) WHERE id = (SELECT upload_id FROM jobs WHERE id = ?)`,
			millis(now), id); err != nil {
			return fmt.Errorf("expire analyzed upload: %w", err)
		}
	}
	return s.ClearActivity(ctx, id)
}

func (s *Store) UpdateProgress(ctx context.Context, id string, steps int, spentUSD float64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET steps = ?, spent_usd = ? WHERE id = ? AND status = ?`, steps, spentUSD, id, StatusRunning)
	return expectOneRow(result, err, "update progress", ErrInvalidTransition)
}

func (s *Store) SetOverview(ctx context.Context, id, overview string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET overview = ? WHERE id = ? AND status = ?`, overview, id, StatusRunning)
	return expectOneRow(result, err, "set overview", ErrInvalidTransition)
}

func (s *Store) FailRunningJobs(ctx context.Context, reason string, now time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET status = ?, error = ?, finished_at = ? WHERE status = ?`,
		StatusFailed, reason, millis(now), StatusRunning)
	if err != nil {
		return 0, fmt.Errorf("fail running jobs: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM job_activity`); err != nil {
		return 0, fmt.Errorf("clear activity: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM job_prep`); err != nil {
		return 0, fmt.Errorf("clear prep: %w", err)
	}
	return result.RowsAffected()
}

func (s *Store) ReusableJob(ctx context.Context, owner, sha256 string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT j.id FROM jobs j JOIN uploads u ON u.id = j.upload_id
		 WHERE j.owner = ? AND u.sha256 = ? AND j.status IN (?, ?, ?)
		 ORDER BY j.created_at DESC, j.id DESC LIMIT 1`,
		owner, sha256, StatusCompleted, StatusQueued, StatusRunning).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("find earlier job: %w", err)
	}
	return id, nil
}

func (s *Store) AttachKey(ctx context.Context, jobID, owner string, sealedKey []byte, now time.Time) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("attach key: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET key_source = ? WHERE id = ? AND owner = ? AND status = ? AND key_source = ?`,
		KeyUser, jobID, owner, StatusQueued, KeyPlatform)
	if err := expectOneRow(result, err, "attach key", ErrInvalidTransition); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_keys (job_id, sealed, created_at) VALUES (?, ?, ?)`, jobID, sealedKey, millis(now)); err != nil {
		return fmt.Errorf("store sealed key: %w", err)
	}
	return tx.Commit()
}

func (s *Store) TypicalRunSeconds(ctx context.Context, recent int) (seconds float64, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT finished_at - started_at FROM jobs WHERE status = ? AND started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at >= started_at
		 ORDER BY finished_at DESC LIMIT ?`, StatusCompleted, recent)
	if err != nil {
		return 0, fmt.Errorf("recent run times: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var durations []int64
	for rows.Next() {
		var millisTaken int64
		if err := rows.Scan(&millisTaken); err != nil {
			return 0, fmt.Errorf("read run time: %w", err)
		}
		durations = append(durations, millisTaken)
	}
	if err := rows.Err(); err != nil || len(durations) == 0 {
		return 0, err
	}
	sort.Slice(durations, func(a, b int) bool { return durations[a] < durations[b] })
	return float64(durations[len(durations)/2]) / 1000, nil
}

type Waiting struct {
	Kind      string
	Size      int64
	Running   bool
	OwnKey    bool
	Earlier   bool
	StartedAt time.Time
}

func (s *Store) RunSeconds(ctx context.Context, kind string, aboveBytes, upToBytes int64, recent int) (seconds []int, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT j.finished_at - j.started_at FROM jobs j JOIN uploads u ON u.id = j.upload_id
		 WHERE j.status NOT IN (?, ?, ?) AND u.kind = ? AND u.size > ? AND u.size <= ?
		 AND j.started_at IS NOT NULL AND j.finished_at IS NOT NULL AND j.finished_at > j.started_at
		 ORDER BY j.finished_at DESC LIMIT ?`, StatusQueued, StatusRunning, StatusFailed, kind, aboveBytes, upToBytes, recent)
	if err != nil {
		return nil, fmt.Errorf("run times by kind: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var millisTaken int64
		if err := rows.Scan(&millisTaken); err != nil {
			return nil, fmt.Errorf("read run time: %w", err)
		}
		seconds = append(seconds, int(millisTaken/1000))
	}
	return seconds, rows.Err()
}

func (s *Store) QueueAround(ctx context.Context, id string) (around []Waiting, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT u.kind, u.size, q.status = ?, q.key_source = ?,
		 (q.created_at < me.created_at OR (q.created_at = me.created_at AND q.id < me.id)), COALESCE(q.started_at, 0)
		 FROM jobs me JOIN jobs q ON q.id != me.id JOIN uploads u ON u.id = q.upload_id
		 WHERE me.id = ? AND me.status = ? AND q.status IN (?, ?)
		 ORDER BY q.status = ? DESC, q.created_at, q.id`,
		StatusRunning, KeyUser, id, StatusQueued, StatusRunning, StatusQueued, StatusRunning)
	if err != nil {
		return nil, fmt.Errorf("queue around: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var item Waiting
		var started int64
		if err := rows.Scan(&item.Kind, &item.Size, &item.Running, &item.OwnKey, &item.Earlier, &started); err != nil {
			return nil, fmt.Errorf("read queue around: %w", err)
		}
		item.StartedAt = time.UnixMilli(started).UTC()
		around = append(around, item)
	}
	return around, rows.Err()
}

func (s *Store) QueueNow(ctx context.Context) (queue []Waiting, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT u.kind, u.size, q.status = ?, q.key_source = ?, COALESCE(q.started_at, 0)
		 FROM jobs q JOIN uploads u ON u.id = q.upload_id
		 WHERE q.status IN (?, ?)
		 ORDER BY q.status = ? DESC, q.created_at, q.id`,
		StatusRunning, KeyUser, StatusQueued, StatusRunning, StatusRunning)
	if err != nil {
		return nil, fmt.Errorf("queue now: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		item := Waiting{Earlier: true}
		var started int64
		if err := rows.Scan(&item.Kind, &item.Size, &item.Running, &item.OwnKey, &started); err != nil {
			return nil, fmt.Errorf("read queue now: %w", err)
		}
		item.StartedAt = time.UnixMilli(started).UTC()
		queue = append(queue, item)
	}
	return queue, rows.Err()
}

func (s *Store) RunningJobs(ctx context.Context) (int, error) {
	var running int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status = ?`, StatusRunning).Scan(&running); err != nil {
		return 0, fmt.Errorf("count running jobs: %w", err)
	}
	return running, nil
}

func (s *Store) QueuePosition(ctx context.Context, id string) (int, error) {
	var position int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs q, jobs me WHERE me.id = ? AND me.status = ? AND q.status = ?
		 AND (q.created_at < me.created_at OR (q.created_at = me.created_at AND q.id <= me.id))`,
		id, StatusQueued, StatusQueued).Scan(&position)
	if err != nil {
		return 0, fmt.Errorf("queue position: %w", err)
	}
	return position, nil
}

func (s *Store) AddFinding(ctx context.Context, jobID string, f Finding) (int, error) {
	evidence, err := json.Marshal(f.Evidence)
	if err != nil {
		return 0, fmt.Errorf("encode evidence: %w", err)
	}
	var seq int
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO findings (job_id, seq, category, label, summary, evidence, confidence, created_at)
		 VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM findings WHERE job_id = ?), ?, ?, ?, ?, ?, ?) RETURNING seq`,
		jobID, jobID, f.Category, f.Label, f.Summary, string(evidence), f.Confidence, millis(f.CreatedAt)).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("add finding: %w", err)
	}
	return seq, nil
}

func (s *Store) Findings(ctx context.Context, jobID string, afterSeq int) (findings []Finding, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, category, label, summary, evidence, confidence, created_at FROM findings WHERE job_id = ? AND seq > ? ORDER BY seq`, jobID, afterSeq)
	if err != nil {
		return nil, fmt.Errorf("list findings: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var f Finding
		var evidence string
		var created int64
		if err := rows.Scan(&f.Seq, &f.Category, &f.Label, &f.Summary, &evidence, &f.Confidence, &created); err != nil {
			return nil, fmt.Errorf("scan finding: %w", err)
		}
		if err := json.Unmarshal([]byte(evidence), &f.Evidence); err != nil {
			return nil, fmt.Errorf("decode evidence: %w", err)
		}
		f.CreatedAt = fromMillis(created)
		findings = append(findings, f)
	}
	return findings, rows.Err()
}

type Listing struct {
	Filename   string
	Job        Job
	Kind       string
	Size       int64
	Categories []string
	Origins    int
	Inferred   int
	AppID      string
	Version    string
}

const originsOf = `(SELECT COUNT(DISTINCT json_extract(e.value, '$.origin.kind') || ':' || json_extract(e.value, '$.origin.key'))
	FROM findings f, json_each(CASE WHEN json_valid(f.evidence) THEN f.evidence ELSE '[]' END) e
	WHERE f.job_id = j.id AND json_extract(e.value, '$.origin.key') IS NOT NULL)`

func (s *Store) list(ctx context.Context, action, where, order string, args ...any) (listings []Listing, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT j.id, j.status, j.overview, j.error, j.taken_down, j.created_at, j.finished_at, u.kind, u.size, u.filename,
		 COALESCE((SELECT group_concat(category, ',') FROM (SELECT category FROM findings f WHERE f.job_id = j.id ORDER BY seq)), ''),
		 `+originsOf+`, (SELECT COUNT(*) FROM findings f WHERE f.job_id = j.id AND f.confidence != 'observed'),
		 COALESCE(a.app_id, ''), COALESCE(a.version, '')
		 FROM jobs j JOIN uploads u ON u.id = j.upload_id LEFT JOIN job_apps a ON a.job_id = j.id WHERE `+where+` ORDER BY `+order, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var item Listing
		var created int64
		var finished sql.NullInt64
		var categories string
		if err := rows.Scan(&item.Job.ID, &item.Job.Status, &item.Job.Overview, &item.Job.Error, &item.Job.TakenDown, &created, &finished, &item.Kind, &item.Size, &item.Filename, &categories, &item.Origins, &item.Inferred, &item.AppID, &item.Version); err != nil {
			return nil, fmt.Errorf("%s: %w", action, err)
		}
		item.Job.CreatedAt, item.Job.FinishedAt = fromMillis(created), optionalTime(finished)
		if categories != "" {
			item.Categories = strings.Split(categories, ",")
		}
		listings = append(listings, item)
	}
	return listings, rows.Err()
}

func (s *Store) DeleteJob(ctx context.Context, id, owner string, now time.Time) (orphan *Upload, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("delete job: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	var status, uploadID string
	err = tx.QueryRowContext(ctx, `SELECT status, upload_id FROM jobs WHERE id = ? AND owner = ?`, id, owner).Scan(&status, &uploadID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("delete job: %w", ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("delete job: %w", err)
	}
	if status == StatusRunning {
		return nil, fmt.Errorf("delete job: %w", ErrJobRunning)
	}
	if err := dropJobRecords(ctx, tx, id); err != nil {
		return nil, fmt.Errorf("delete job: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ? AND owner = ? AND status != ?`, id, owner, StatusRunning)
	if err := expectOneRow(result, err, "delete job", ErrJobRunning); err != nil {
		return nil, err
	}
	upload, err := scanUpload(tx.QueryRowContext(ctx,
		`UPDATE uploads SET expires_at = MIN(expires_at, ?) WHERE id = ?
		 AND NOT EXISTS (SELECT 1 FROM jobs WHERE upload_id = uploads.id) RETURNING `+uploadColumns, millis(now), uploadID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("delete job: %w", err)
	default:
		orphan = &upload
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("delete job: %w", err)
	}
	return orphan, nil
}

var jobRecordTables = []string{"findings", "job_keys", "job_activity", "job_prep", "job_apps", "reports", "job_returns"}

func dropJobRecords(ctx context.Context, tx *sql.Tx, id string) error {
	for _, table := range jobRecordTables {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE job_id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

var ErrNotTakenDown = errors.New("sample is not taken down")

type Purged struct {
	SHA256 string
	Jobs   int
}

func (s *Store) Purge(ctx context.Context, id string, now time.Time) (Purged, error) {
	var purged Purged
	err := s.inTx(ctx, "purge sample", func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			`SELECT sha256 FROM takedowns WHERE job_id = ? OR sha256 = (SELECT u.sha256 FROM jobs j JOIN uploads u ON u.id = j.upload_id WHERE j.id = ?)`,
			id, id).Scan(&purged.SHA256)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotTakenDown
		}
		if err != nil {
			return err
		}
		var running bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE status = ? AND `+sameSampleJobs+`)`, StatusRunning, purged.SHA256).Scan(&running); err != nil {
			return err
		}
		if running {
			return ErrJobRunning
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM jobs WHERE `+sameSampleJobs, purged.SHA256)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var jobID string
			if err := rows.Scan(&jobID); err != nil {
				return errors.Join(err, rows.Close())
			}
			ids = append(ids, jobID)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, jobID := range ids {
			if err := dropJobRecords(ctx, tx, jobID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE `+sameSampleJobs, purged.SHA256); err != nil {
			return err
		}
		purged.Jobs = len(ids)
		_, err = tx.ExecContext(ctx, `UPDATE uploads SET expires_at = MIN(expires_at, ?) WHERE sha256 = ?`, millis(now), purged.SHA256)
		return err
	})
	return purged, err
}

func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM uploads WHERE id = ? AND NOT EXISTS (SELECT 1 FROM jobs WHERE upload_id = uploads.id)`, id)
	return expectOneRow(result, err, "delete upload", ErrNotFound)
}

const sameSampleJobs = `upload_id IN (SELECT id FROM uploads WHERE sha256 = ?)`

func (s *Store) inTx(ctx context.Context, action string, work func(tx *sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if err := work(tx); err != nil {
		return errors.Join(fmt.Errorf("%s: %w", action, err), tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}

func (s *Store) Takedown(ctx context.Context, id string, now time.Time) (sha256 string, err error) {
	err = s.inTx(ctx, "take down job", func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT u.sha256 FROM jobs j JOIN uploads u ON u.id = j.upload_id WHERE j.id = ?`, id).Scan(&sha256)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO takedowns (sha256, job_id, created_at) VALUES (?, ?, ?) ON CONFLICT (sha256) DO NOTHING`, sha256, id, millis(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET taken_down = 1 WHERE `+sameSampleJobs, sha256); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET status = ?, error = ?, finished_at = ? WHERE status = ? AND `+sameSampleJobs,
			StatusFailed, takenDownReason, millis(now), StatusQueued, sha256)
		return err
	})
	return sha256, err
}

const takenDownReason = "the sample was taken down before the analysis started"

func (s *Store) SampleTakenDown(ctx context.Context, sha256 string) (bool, error) {
	var taken bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM takedowns WHERE sha256 = ?)`, sha256).Scan(&taken); err != nil {
		return false, fmt.Errorf("check takedown: %w", err)
	}
	return taken, nil
}

func (s *Store) Restore(ctx context.Context, id string) (sha256 string, err error) {
	err = s.inTx(ctx, "restore job", func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			`SELECT sha256 FROM takedowns WHERE job_id = ? OR sha256 = (SELECT u.sha256 FROM jobs j JOIN uploads u ON u.id = j.upload_id WHERE j.id = ?)`,
			id, id).Scan(&sha256)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM takedowns WHERE sha256 = ?`, sha256); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET taken_down = 0 WHERE `+sameSampleJobs, sha256)
		return err
	})
	return sha256, err
}

type storedEvidence struct {
	jobID    string
	seq      int
	evidence []Evidence
}

func (s *Store) RewriteEvidence(ctx context.Context, rewrite func([]Evidence) bool) (changed int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin evidence rewrite: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	rows, err := tx.QueryContext(ctx, `SELECT job_id, seq, evidence FROM findings ORDER BY job_id, seq`)
	if err != nil {
		return 0, fmt.Errorf("read evidence: %w", err)
	}
	var pending []storedEvidence
	for rows.Next() {
		var item storedEvidence
		var encoded string
		if err := rows.Scan(&item.jobID, &item.seq, &encoded); err != nil {
			return 0, errors.Join(fmt.Errorf("scan evidence: %w", err), rows.Close())
		}
		if err := json.Unmarshal([]byte(encoded), &item.evidence); err != nil {
			return 0, errors.Join(fmt.Errorf("decode evidence of %s #%d: %w", item.jobID, item.seq, err), rows.Close())
		}
		if rewrite(item.evidence) {
			pending = append(pending, item)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, fmt.Errorf("read evidence: %w", err)
	}
	for _, item := range pending {
		encoded, err := json.Marshal(item.evidence)
		if err != nil {
			return 0, fmt.Errorf("encode evidence: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE findings SET evidence = ? WHERE job_id = ? AND seq = ?`, string(encoded), item.jobID, item.seq); err != nil {
			return 0, fmt.Errorf("write evidence of %s #%d: %w", item.jobID, item.seq, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit evidence rewrite: %w", err)
	}
	return len(pending), nil
}

func (s *Store) ListByOwner(ctx context.Context, owner string) ([]Listing, error) {
	return s.list(ctx, "list owner jobs", `j.owner = ?`, `j.created_at DESC, j.id`, owner)
}
