package drivers

import (
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // pgx stdlib driver registers "pgx" with database/sql
	"github.com/jmoiron/sqlx"
)

// OpenDB opens a *sqlx.DB against the Postgres DSN using the pgx stdlib driver.
// Caller owns the returned handle and should defer db.Close().
func OpenDB(dsn string) (*sqlx.DB, error) {
	db, err := sqlx.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("drivers: open db: %w", err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("drivers: ping db: %w", err)
	}
	return db, nil
}
