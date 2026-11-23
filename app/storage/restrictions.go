package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/umputun/tg-spam/app/storage/engine"
)

// Restrictions keeps members restricted for good and the time the restriction started.
// used to remove them from the group some days later.
type Restrictions struct {
	*engine.SQL
	engine.RWLocker
}

// Restriction is one restricted member, Since is unix time
type Restriction struct {
	GID      string `db:"gid"`
	UserID   int64  `db:"user_id"`
	UserName string `db:"user_name"`
	Since    int64  `db:"since"`
}

// restrictions-related command constants
const (
	CmdCreateRestrictionsTable engine.DBCmd = iota + 700
	CmdCreateRestrictionsIndexes
)

const restrictionsTable = `CREATE TABLE IF NOT EXISTS restrictions (
            gid TEXT NOT NULL DEFAULT '',
            user_id BIGINT NOT NULL,
            user_name TEXT NOT NULL DEFAULT '',
            since BIGINT NOT NULL,
            PRIMARY KEY (gid, user_id)
        )`

var restrictionsQueries = engine.NewQueryMap().
	AddSame(CmdCreateRestrictionsTable, restrictionsTable).
	AddSame(CmdCreateRestrictionsIndexes,
		`CREATE INDEX IF NOT EXISTS idx_restrictions_gid_since ON restrictions(gid, since)`)

// NewRestrictions creates the storage and initializes its table
func NewRestrictions(ctx context.Context, db *engine.SQL) (*Restrictions, error) {
	if db == nil {
		return nil, fmt.Errorf("db connection is nil")
	}
	res := &Restrictions{SQL: db, RWLocker: db.MakeLock()}
	cfg := engine.TableConfig{
		Name:          "restrictions",
		CreateTable:   CmdCreateRestrictionsTable,
		CreateIndexes: CmdCreateRestrictionsIndexes,
		MigrateFunc:   func(context.Context, *sqlx.Tx, string) error { return nil },
		QueriesMap:    restrictionsQueries,
	}
	if err := engine.InitTable(ctx, db, cfg); err != nil {
		return nil, fmt.Errorf("failed to init restrictions storage: %w", err)
	}
	return res, nil
}

// Add records a restricted member. a member already recorded keeps the original start time.
func (r *Restrictions) Add(ctx context.Context, userID int64, userName string, since time.Time) error {
	r.Lock()
	defer r.Unlock()
	q := r.Adopt("INSERT INTO restrictions (gid, user_id, user_name, since) VALUES (?, ?, ?, ?) ON CONFLICT (gid, user_id) DO NOTHING")
	if _, err := r.ExecContext(ctx, q, r.GID(), userID, userName, since.Unix()); err != nil {
		return fmt.Errorf("failed to add restriction: %w", err)
	}
	return nil
}

// Remove forgets a member, no error if not recorded
func (r *Restrictions) Remove(ctx context.Context, userID int64) error {
	r.Lock()
	defer r.Unlock()
	q := r.Adopt("DELETE FROM restrictions WHERE gid = ? AND user_id = ?")
	if _, err := r.ExecContext(ctx, q, r.GID(), userID); err != nil {
		return fmt.Errorf("failed to remove restriction: %w", err)
	}
	return nil
}

// Before returns members restricted at or before the given time, oldest first
func (r *Restrictions) Before(ctx context.Context, t time.Time) ([]Restriction, error) {
	r.RLock()
	defer r.RUnlock()
	var res []Restriction
	q := r.Adopt("SELECT gid, user_id, user_name, since FROM restrictions WHERE gid = ? AND since <= ? ORDER BY since")
	if err := r.SelectContext(ctx, &res, q, r.GID(), t.Unix()); err != nil {
		return nil, fmt.Errorf("failed to get restrictions: %w", err)
	}
	return res, nil
}
