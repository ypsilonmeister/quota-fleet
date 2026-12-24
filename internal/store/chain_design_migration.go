package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
)

// Rebuild the step CHECK without renaming the original table, so the
// chain_publish foreign key keeps referring to chain_steps.
func migrateChainDesignSteps(ctx context.Context, db *sql.DB) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	cleanup := context.WithoutCancel(ctx)
	defer func() {
		if _, restoreErr := conn.ExecContext(cleanup, "PRAGMA foreign_keys = ON"); restoreErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, restoreErr)
		}
	}()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(cleanup, "ROLLBACK")

	var ddl string
	if err := conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name='chain_steps'").Scan(&ddl); err != nil {
		return err
	}
	if !strings.Contains(ddl, "'design_fix'") || !strings.Contains(ddl, "'resolve'") {
		if _, err := conn.ExecContext(ctx, strings.Replace(chainStepsDDL, "chain_steps", "chain_steps_new", 1)+
			"INSERT INTO chain_steps_new ("+chainStepColumns+") SELECT "+chainStepColumns+" FROM chain_steps;"+
			"DROP TABLE chain_steps; ALTER TABLE chain_steps_new RENAME TO chain_steps;"); err != nil {
			return err
		}
		// Dropping the table dropped its approval trigger; restore it in the same
		// transaction so that no older binary can open a database without it.
		if _, err := conn.ExecContext(ctx, chainApprovalStepTrigger); err != nil {
			return err
		}
		var table string
		err := conn.QueryRowContext(ctx, "SELECT \"table\" FROM pragma_foreign_key_check LIMIT 1").Scan(&table)
		if err == nil {
			return fmt.Errorf("chain step migration: foreign key violation in %s", table)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}
