// Package db opens the database and creates its schema.
package db

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

const appRole = "specter_app"

// appPassword is derived from the owner's, so nothing extra has to be stored.
func appPassword(ownerURL string) (string, error) {
	c, err := pgxpool.ParseConfig(ownerURL)
	if err != nil {
		return "", errors.New("the database URL is not valid") // the original error may repeat the URL
	}
	if c.ConnConfig.Password == "" {
		return "", errors.New("the database URL must include a password")
	}
	h := hmac.New(sha256.New, []byte(c.ConnConfig.Password))
	h.Write([]byte(appRole))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Migrate brings the schema up to date. It is safe to repeat.
func Migrate(ctx context.Context, ownerURL string) error { return MigrateTo(ctx, ownerURL, "") }

// MigrateTo stops after the named migration, for tests of later ones.
func MigrateTo(ctx context.Context, ownerURL, last string) error {
	password, err := appPassword(ownerURL)
	if err != nil {
		return err
	}
	c, err := pgxpool.ParseConfig(ownerURL) // it also accepts pool settings
	if err != nil {
		return errors.New("the database URL is not valid")
	}
	conn, err := pgx.ConnectConfig(ctx, c.ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	// Hex digits need no quoting. The role belongs to the whole server, so it may exist already.
	// Look first, because PostgreSQL logs a failing statement, and this one holds the password.
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)`, appRole).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		_, err = conn.Exec(ctx, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, appRole, password))
		var pg *pgconn.PgError
		if errors.As(err, &pg) && (pg.Code == "42710" || pg.Code == "23505") {
			exists, err = true, nil // created by another process just now
		}
	}
	if exists {
		if app, loginErr := Open(ctx, ownerURL); loginErr == nil {
			app.Close()
		} else {
			_, err = conn.Exec(ctx, fmt.Sprintf(`ALTER ROLE %s LOGIN PASSWORD '%s'`, appRole, password))
		}
	}
	if err != nil {
		return fmt.Errorf("create the application role: %w", err)
	}

	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('specter:migrate', 0))`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY);
			GRANT SELECT ON schema_migrations TO `+appRole); err != nil {
			return err
		}
		for _, f := range files {
			name := strings.TrimPrefix(f, "migrations/")
			if last != "" && name > last {
				break
			}
			tag, err := tx.Exec(ctx, `INSERT INTO schema_migrations VALUES ($1) ON CONFLICT DO NOTHING`, name)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			sql, err := migrations.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
		}
		return nil
	})
}

// Open connects as the application, which cannot change audit entries.
func Open(ctx context.Context, ownerURL string) (*pgxpool.Pool, error) {
	password, err := appPassword(ownerURL)
	if err != nil {
		return nil, err
	}
	c, err := pgxpool.ParseConfig(ownerURL)
	if err != nil {
		return nil, errors.New("the database URL is not valid")
	}
	c.ConnConfig.User, c.ConnConfig.Password = appRole, password
	pool, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
