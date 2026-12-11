package fleets

import (
	"context"
	"database/sql"
	"fmt"
)

// createChangeTable creates the table of the change counter when it does not
// exist: one row holding the number of the last change, kept in the
// database so that the numbers go on growing after a restart.
func createChangeTable(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS fleet_changes (
		id   INTEGER PRIMARY KEY CHECK (id = 1),
		last INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("creating change counter table: %w", err)
	}
	return nil
}

// nextChange takes the next number of the change counter and returns it.
// Every change that can alter a device's desired state takes one, inside its
// own transaction tx, so a number is taken only by a change that is written,
// numbers only grow, and two changes never share one. The first number is 1.
func nextChange(ctx context.Context, tx *sql.Tx) (int64, error) {
	var n int64
	err := tx.QueryRowContext(ctx,
		`INSERT INTO fleet_changes (id, last) VALUES (1, 1)
		 ON CONFLICT (id) DO UPDATE SET last = last + 1
		 RETURNING last`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("taking a change number: %w", err)
	}
	return n, nil
}
