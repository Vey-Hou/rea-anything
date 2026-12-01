package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"rea-anything/server/internal/appid"
)

func (s *Store) SetJobApp(ctx context.Context, jobID string, app appid.App, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO job_apps (job_id, app_id, app_key, platform, identifier, version, build, signer, verified, team, created_at)
		 SELECT id, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM jobs WHERE id = ? AND status = ?
		 ON CONFLICT (job_id) DO NOTHING`,
		app.ID, app.Key, app.Platform, app.Identifier, app.Version, app.Build, app.Signer, app.Verified, app.Team, millis(now), jobID, StatusRunning)
	if err != nil {
		return fmt.Errorf("set job app: %w", err)
	}
	return nil
}

func (s *Store) JobApp(ctx context.Context, jobID string) (appid.App, bool, error) {
	var app appid.App
	err := s.db.QueryRowContext(ctx,
		`SELECT app_id, app_key, platform, identifier, version, build, signer, verified, team FROM job_apps WHERE job_id = ?`, jobID).
		Scan(&app.ID, &app.Key, &app.Platform, &app.Identifier, &app.Version, &app.Build, &app.Signer, &app.Verified, &app.Team)
	if errors.Is(err, sql.ErrNoRows) {
		return appid.App{}, false, nil
	}
	if err != nil {
		return appid.App{}, false, fmt.Errorf("job app: %w", err)
	}
	return app, true, nil
}
