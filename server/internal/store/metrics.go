package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type Health struct {
	Queued           int
	Running          int
	OldestQueued     *time.Time
	OldestUpload     *time.Time
	StoredUploads    int
	StoredBytes      int64
	PlatformSpendUSD float64
	UserSpendUSD     float64
	OpenSessions     int
}

func instant(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	at := fromMillis(value.Int64)
	return &at
}

func (s *Store) Health(ctx context.Context, now time.Time) (Health, error) {
	var health Health
	var oldestQueued, oldestUpload sql.NullInt64
	dayStart := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	err := s.db.QueryRowContext(ctx,
		`SELECT
			(SELECT COUNT(*) FROM jobs WHERE status = ?),
			(SELECT COUNT(*) FROM jobs WHERE status = ?),
			(SELECT MIN(created_at) FROM jobs WHERE status = ?),
			(SELECT MIN(created_at) FROM uploads WHERE deleted_at IS NULL),
			(SELECT COUNT(*) FROM uploads WHERE deleted_at IS NULL),
			(SELECT COALESCE(SUM(size), 0) FROM uploads WHERE deleted_at IS NULL),
			(SELECT COALESCE(SUM(spent_usd), 0) FROM jobs WHERE key_source = ? AND started_at >= ?),
			(SELECT COALESCE(SUM(spent_usd), 0) FROM jobs WHERE key_source = ? AND started_at >= ?),
			(SELECT COUNT(*) FROM upload_sessions WHERE expires_at > ?)`,
		StatusQueued, StatusRunning, StatusQueued, KeyPlatform, millis(dayStart), KeyUser, millis(dayStart), millis(now),
	).Scan(&health.Queued, &health.Running, &oldestQueued, &oldestUpload, &health.StoredUploads, &health.StoredBytes,
		&health.PlatformSpendUSD, &health.UserSpendUSD, &health.OpenSessions)
	if err != nil {
		return Health{}, fmt.Errorf("read health: %w", err)
	}
	health.OldestQueued, health.OldestUpload = instant(oldestQueued), instant(oldestUpload)
	return health, nil
}
