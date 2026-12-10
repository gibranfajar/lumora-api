// Package database membuka koneksi, menjalankan migrasi, dan memuat data contoh.
package database

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"lumora"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Open membuat pool koneksi dengan zona waktu sesi UTC.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("koneksi database: %w", err)
	}
	return pool, nil
}

// Migrate menjalankan schema.sql kontrak sebagai migrasi pertama, lalu migrations/*.sql.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	schema, err := lumora.Contract.ReadFile(lumora.ContractDir + "database/schema.sql")
	if err != nil {
		return err
	}
	type migration struct{ name, sql string }
	list := []migration{{"0001_contract_schema", string(schema)}}
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	slices.Sort(files)
	for _, f := range files {
		b, err := migrations.ReadFile(f)
		if err != nil {
			return err
		}
		list = append(list, migration{strings.TrimSuffix(strings.TrimPrefix(f, "migrations/"), ".sql"), string(b)})
	}

	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7001);
			CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, m := range list {
			var done bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE name=$1)`, m.name).Scan(&done); err != nil {
				return err
			}
			if done {
				continue
			}
			if _, err := tx.Exec(ctx, m.sql); err != nil {
				return fmt.Errorf("migrasi %s: %w", m.name, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, m.name); err != nil {
				return err
			}
		}
		return nil
	})
}

// Snake mengubah camelCase menjadi snake_case.
func Snake(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsUpper(r) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// Seed memuat data contoh kontrak ke database kosong dan memasang passwordHash untuk semua akun.
func Seed(ctx context.Context, pool *pgxpool.Pool, passwordHash string) (total int, err error) {
	raw, err := lumora.Contract.ReadFile(lumora.ContractDir + "database/load-order.json")
	if err != nil {
		return 0, err
	}
	var order []string
	if err := json.Unmarshal(raw, &order); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM store_settings`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("database sudah berisi data; seed hanya untuk database kosong")
		}
		for _, entity := range order {
			b, err := lumora.Contract.ReadFile(lumora.ContractDir + "data/" + entity + ".json")
			if err != nil {
				return err
			}
			var rows []map[string]json.RawMessage
			if err := json.Unmarshal(b, &rows); err != nil {
				return fmt.Errorf("%s: %w", entity, err)
			}
			if len(rows) == 0 {
				continue
			}
			var cols []string
			for k := range rows[0] {
				cols = append(cols, pgx.Identifier{Snake(k)}.Sanitize())
			}
			slices.Sort(cols)
			snake := make([]map[string]json.RawMessage, len(rows))
			for i, row := range rows {
				snake[i] = make(map[string]json.RawMessage, len(row))
				for k, v := range row {
					snake[i][Snake(k)] = v
				}
			}
			payload, err := json.Marshal(snake)
			if err != nil {
				return err
			}
			table := pgx.Identifier{Snake(entity)}.Sanitize()
			list := strings.Join(cols, ",")
			tag, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM jsonb_populate_recordset(NULL::%s, $1::jsonb)`, table, list, list, table), string(payload))
			if err != nil {
				return fmt.Errorf("%s: %w", entity, err)
			}
			total += int(tag.RowsAffected())
		}
		for _, table := range []string{"staff_users", "customers"} {
			if _, err := tx.Exec(ctx, `UPDATE `+table+` SET password_hash=$1`, passwordHash); err != nil {
				return err
			}
		}
		return nil
	})
	return total, err
}
