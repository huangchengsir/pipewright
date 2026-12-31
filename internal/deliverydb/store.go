// Package deliverydb stores revisioned, scope-bound delivery state.
package deliverydb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
)

var ErrConflict = errors.New("delivery revision conflict")
var errScope = errors.New("invalid delivery scope")

type Store struct{ db *sql.DB }

func New(db *sql.DB) *Store { return &Store{db} }

type Record struct {
	ID       string
	Revision int64
	Payload  json.RawMessage
}

func valid(s string, n int) bool {
	return s != "" && len(s) <= n && strings.TrimSpace(s) == s && !strings.ContainsRune(s, 0)
}
func scope(team, area, project string) (string, error) {
	if project == "-" || !valid(team, 64) || !valid(area, 32) {
		return "", errScope
	}
	if project == "" {
		return "-", nil
	}
	if !valid(project, 64) {
		return "", errScope
	}
	return project, nil
}
func scan(row interface{ Scan(...any) error }) (Record, error) {
	var r Record
	var payload string
	if err := row.Scan(&r.ID, &r.Revision, &payload); err != nil {
		return Record{}, err
	}
	if !json.Valid([]byte(payload)) || r.Revision <= 0 {
		return Record{}, errors.New("invalid delivery record")
	}
	r.Payload = json.RawMessage(payload)
	return r, nil
}

const selectScope = "SELECT record_id, revision, payload FROM delivery_records WHERE team_id=? AND area=? AND project_id=?"

func (s *Store) Get(ctx context.Context, team, area, project, id string) (Record, error) {
	p, err := scope(team, area, project)
	if err != nil || !valid(id, 64) {
		return Record{}, errScope
	}
	return scan(configstate.Queryer(ctx, s.db).QueryRowContext(ctx, selectScope+" AND record_id=?", team, area, p, id))
}
func (s *Store) List(ctx context.Context, team, area, project string) ([]Record, error) {
	p, err := scope(team, area, project)
	if err != nil {
		return nil, err
	}
	rows, err := configstate.Queryer(ctx, s.db).QueryContext(ctx, selectScope+" ORDER BY record_id", team, area, p)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Record{}
	for rows.Next() {
		r, e := scan(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) Put(ctx context.Context, team, area, project, id string, expected int64, value any) (Record, error) {
	p, err := scope(team, area, project)
	if err != nil || !valid(id, 64) || expected < 0 || expected+1 < 1 {
		return Record{}, errScope
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return Record{}, err
	}
	q := configstate.Queryer(ctx, s.db)
	if expected == 0 {
		_, err = q.ExecContext(ctx, "INSERT INTO delivery_records (record_id,team_id,area,project_id,revision,payload) VALUES (?,?,?,?,?,?)", id, team, area, p, 1, string(raw))
		if store.IsUniqueErr(err) {
			return Record{}, ErrConflict
		}
	} else {
		var result sql.Result
		result, err = q.ExecContext(ctx, "UPDATE delivery_records SET payload=?, revision=revision+1 WHERE team_id=? AND area=? AND project_id=? AND record_id=? AND revision=?", string(raw), team, area, p, id, expected)
		if err == nil {
			var n int64
			n, err = result.RowsAffected()
			if err == nil && n != 1 {
				return Record{}, ErrConflict
			}
		}
	}
	if err != nil {
		return Record{}, err
	}
	return Record{id, expected + 1, raw}, nil
}
