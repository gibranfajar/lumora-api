package database

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Sumber: github.com/cahyadsn/wilayah (MIT, lihat data/wilayah.LICENSE), Kepmendagri 2025.
// Kolom: kode, nama, lat, lng.
//
//go:embed data/wilayah.tsv.gz
var regionData []byte

// LoadRegions mengisi tabel regions bila masih kosong. Jumlah 0 berarti sudah terisi.
func LoadRegions(ctx context.Context, pool *pgxpool.Pool) (n int64, err error) {
	gz, err := gzip.NewReader(bytes.NewReader(regionData))
	if err != nil {
		return 0, err
	}
	var rows [][]any
	sc := bufio.NewScanner(gz)
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		var lat, lng any
		if f[2] != "" {
			if lat, err = strconv.ParseFloat(f[2], 64); err != nil {
				return 0, err
			}
			if lng, err = strconv.ParseFloat(f[3], 64); err != nil {
				return 0, err
			}
		}
		rows = append(rows, []any{f[0], f[1], lat, lng})
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7002)`); err != nil {
			return err
		}
		var filled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM regions)`).Scan(&filled); err != nil || filled {
			return err
		}
		n, err = tx.CopyFrom(ctx, pgx.Identifier{"regions"}, []string{"code", "name", "lat", "lng"}, pgx.CopyFromRows(rows))
		return err
	})
	return n, err
}
