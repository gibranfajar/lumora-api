package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Error adalah galat yang aman ditampilkan ke klien.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

func fail(status int, code, format string, args ...any) *Error {
	return &Error{status, code, fmt.Sprintf(format, args...)}
}

func badRequest(format string, args ...any) *Error {
	return fail(http.StatusBadRequest, "bad_request", format, args...)
}
func invalid(format string, args ...any) *Error {
	return fail(http.StatusUnprocessableEntity, "invalid", format, args...)
}
func conflict(format string, args ...any) *Error {
	return fail(http.StatusConflict, "conflict", format, args...)
}

var (
	errNotFound     = fail(http.StatusNotFound, "not_found", "data tidak ditemukan")
	errUnauthorized = fail(http.StatusUnauthorized, "unauthorized", "silakan masuk")
	errForbidden    = fail(http.StatusForbidden, "forbidden", "tidak punya izin")
)

// mapError menerjemahkan galat database ke galat API tanpa membocorkan SQL.
func mapError(err error) *Error {
	var api *Error
	if errors.As(err, &api) {
		return api
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return conflict("data sudah ada (%s)", pg.ConstraintName)
		case "23503", "23001":
			return conflict("data masih dipakai atau rujukan tidak ada (%s)", pg.ConstraintName)
		case "23514":
			return invalid("nilai melanggar aturan (%s)", pg.ConstraintName)
		case "23502":
			return invalid("%s wajib diisi", camel(pg.ColumnName))
		case "22P02", "22007", "22008", "22003", "22023":
			return badRequest("format nilai tidak valid")
		case "40001", "40P01":
			return conflict("transaksi bentrok, silakan coba lagi")
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

func reply(w http.ResponseWriter, status int, data any) error {
	return writeJSON(w, status, map[string]any{"data": data})
}

const maxBody = 1 << 20

// decode membaca JSON dan menolak field yang tidak dikenal.
func decode(w http.ResponseWriter, r *http.Request, dst any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return badRequest("body JSON tidak valid: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if d.Decode(&struct{}{}) != io.EOF {
		return badRequest("body JSON harus satu objek")
	}
	return nil
}

func pathID(r *http.Request, name string) (string, error) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		return "", errNotFound
	}
	return id.String(), nil
}

func newID() string { return uuid.NewV7().String() }

func page(r *http.Request) (limit, offset int) {
	limit, offset = 50, 0
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, 200)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
		offset = n
	}
	return limit, offset
}

// querier dipenuhi oleh pool dan transaksi.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// jsonRows menjalankan kueri yang tiap barisnya satu kolom jsonb. Hasil tidak pernah nil.
func jsonRows(ctx context.Context, q querier, sql string, args ...any) ([]json.RawMessage, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (json.RawMessage, error) {
		var b []byte
		err := row.Scan(&b)
		return b, err
	})
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, err
}

func jsonRow(ctx context.Context, q querier, sql string, args ...any) (json.RawMessage, error) {
	var b []byte
	err := q.QueryRow(ctx, sql, args...).Scan(&b)
	return b, err
}
