package deliverydb

import (
	"context"
	"database/sql"
	"errors"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
	"path/filepath"
	"testing"
)

func TestScopedRevisionAndRollback(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st.DB)
	ctx := context.Background()
	put := func(ctx context.Context, rev int64) (Record, error) {
		return s.Put(ctx, "teamA", "nodes", "", "id", rev, "资料")
	}
	if r, err := put(ctx, 0); err != nil || r.Revision != 1 {
		t.Fatal(r, err)
	}
	if _, err := put(ctx, 0); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	for _, a := range [][3]string{{"teama", "nodes", ""}, {"teamA", "other", ""}, {"teamA", "nodes", "p"}} {
		if _, err = s.Get(ctx, a[0], a[1], a[2], "id"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		if rows, err := s.List(ctx, a[0], a[1], a[2]); err != nil || len(rows) != 0 {
			t.Fatal(rows, err)
		}
		if _, err = s.Put(ctx, a[0], a[1], a[2], "id", 1, 0); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	aborted := errors.New("aborted")
	err = configstate.WithWriteTxContext(ctx, st.DB, func(ctx context.Context, _ configstate.DBTX) error {
		if _, e := put(ctx, 1); e != nil {
			return e
		}
		if r, e := s.Get(ctx, "teamA", "nodes", "", "id"); e != nil || r.Revision != 2 {
			t.Fatal(r, e)
		}
		return aborted
	})
	if !errors.Is(err, aborted) {
		t.Fatal(err)
	}
	if r, e := s.Get(ctx, "teamA", "nodes", "", "id"); e != nil || r.Revision != 1 || string(r.Payload) != `"资料"` {
		t.Fatal(r, e)
	}
	if _, e := put(ctx, 1); e != nil {
		t.Fatal(e)
	}
	if _, e := put(ctx, 1); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
}
