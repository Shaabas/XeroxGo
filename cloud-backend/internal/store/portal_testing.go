package store

import (
	"context"
	"database/sql"
	"errors"
)

const portalTestingSchema = `
CREATE TABLE IF NOT EXISTS portal_testing_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1))
);
`

func (s *Store) PortalTestingEnabled(ctx context.Context) (bool, error) {
	var enabled int
	err := s.db.QueryRowContext(ctx, "SELECT enabled FROM portal_testing_settings WHERE id = 1").Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return enabled == 1 && err == nil, err
}

func (s *Store) SetPortalTesting(ctx context.Context, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	_, err := s.db.ExecContext(ctx, s.rebind(`
INSERT INTO portal_testing_settings (id, enabled) VALUES (1, ?)
ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled;
`), value)
	return err
}
