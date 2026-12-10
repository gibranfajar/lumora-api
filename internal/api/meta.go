package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jackc/pgx/v5"

	"lumora"
	"lumora/internal/database"
)

// table adalah metadata satu tabel, dibaca dari database saat server mulai.
type table struct {
	name   string
	cols   []string // snake_case, tanpa password_hash
	schema map[string]*jsonschema.Resolved
}

func camel(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// object membuat ekspresi SQL jsonb camelCase untuk alias a, tanpa kolom pada hide (camelCase).
// Kolom pada hide tetap ada bernilai null agar bentuknya sama dengan skema.
func (t *table) object(a string, hide ...string) string {
	pairs := make([]string, 0, len(t.cols))
	for _, c := range t.cols {
		key := camel(c)
		if slices.Contains(hide, key) {
			pairs = append(pairs, fmt.Sprintf("'%s',NULL", key))
			continue
		}
		pairs = append(pairs, fmt.Sprintf(`'%s',%s."%s"`, key, a, c))
	}
	return "jsonb_build_object(" + strings.Join(pairs, ",") + ")"
}

func (t *table) has(col string) bool { return slices.Contains(t.cols, col) }

// validate mencocokkan setiap field kiriman dengan skema JSON kontrak.
func (t *table) validate(body map[string]json.RawMessage) error {
	for k, raw := range body {
		s := t.schema[k]
		if s == nil {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return badRequest("%s: JSON tidak valid", k)
		}
		if err := s.Validate(v); err != nil {
			return invalid("%s tidak sesuai skema", k)
		}
	}
	return nil
}

func loadSchema(entity string) (*jsonschema.Schema, error) {
	b, err := lumora.Contract.ReadFile(lumora.ContractDir + "schemas/" + entity + ".schema.json")
	if err != nil {
		return nil, err
	}
	s := new(jsonschema.Schema)
	return s, json.Unmarshal(b, s)
}

func loadTables(ctx context.Context, q querier) (map[string]*table, error) {
	rows, err := q.Query(ctx, `SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name <> 'password_hash' ORDER BY table_name, ordinal_position`)
	if err != nil {
		return nil, err
	}
	out := map[string]*table{}
	var tn, cn string
	if _, err := pgx.ForEachRow(rows, []any{&tn, &cn}, func() error {
		if out[tn] == nil {
			out[tn] = &table{name: tn}
		}
		out[tn].cols = append(out[tn].cols, cn)
		return nil
	}); err != nil {
		return nil, err
	}

	raw, err := lumora.Contract.ReadFile(lumora.ContractDir + "database/load-order.json")
	if err != nil {
		return nil, err
	}
	var entities []string
	if err := json.Unmarshal(raw, &entities); err != nil {
		return nil, err
	}
	for _, e := range entities {
		t := out[database.Snake(e)]
		if t == nil {
			return nil, fmt.Errorf("tabel %s belum ada; jalankan `lumora migrate`", database.Snake(e))
		}
		s, err := loadSchema(e)
		if err != nil {
			return nil, err
		}
		t.schema = map[string]*jsonschema.Resolved{}
		for name, prop := range s.Properties {
			// Subskema bisa merujuk $defs milik akar, jadi $defs ikut dibawa.
			sub := prop.CloneSchemas()
			sub.Defs = s.CloneSchemas().Defs
			r, err := sub.Resolve(nil)
			if err != nil {
				return nil, fmt.Errorf("skema %s.%s: %w", e, name, err)
			}
			t.schema[name] = r
		}
	}
	return out, nil
}
