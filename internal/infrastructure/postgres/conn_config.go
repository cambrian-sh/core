package postgres

import (
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/internal/config"
)

// connString is the kernel's one description of its database (cfg.Database). The
// pool (NewPgVectorAdapter) and the kernel lock (KernelConnConfig) both start from
// it, so the lock is always taken on the database the pool serves.
func connString(cfg *config.Config) string {
	return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		cfg.Database.Host, cfg.Database.Port, cfg.Database.User, cfg.Database.Password, cfg.Database.DBName,
	)
}

// KernelConnConfig is the connection config of the kernel's database, for the
// connections the boot opens outside the pool: the kernel lock (CAMBR-DF210,
// migrate.AcquireKernelLock). The caller owns the returned config.
func KernelConnConfig(cfg *config.Config) (*pgx.ConnConfig, error) {
	cc, err := pgx.ParseConfig(connString(cfg))
	if err != nil {
		return nil, fmt.Errorf("database connection config: %w", err)
	}
	cc.ConnectTimeout = 10 * time.Second // the pool's bound (NewPgVectorAdapter)
	return cc, nil
}
