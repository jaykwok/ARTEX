package checkpoint

import (
	"context"
	"errors"

	"github.com/Autumn-27/artex/db"
	"github.com/cloudwego/eino/adk"
)

// Compile-time check that *SQLiteCheckPointStore satisfies Eino's CheckPointStore.
var _ adk.CheckPointStore = (*SQLiteCheckPointStore)(nil)

type metaContextKey struct{}

// Meta carries ownership and runner metadata attached to ctx so Set() records
// exact task/conversation ownership without altering Eino's CheckPointStore API.
type Meta struct {
	Owner      db.EinoOwner
	RunnerKind string
	RunnerRef  string
}

// WithMeta attaches checkpoint ownership and runner identity to ctx.
func WithMeta(ctx context.Context, m Meta) context.Context {
	return context.WithValue(ctx, metaContextKey{}, m)
}

// MetaFrom reads checkpoint metadata from ctx.
func MetaFrom(ctx context.Context) (Meta, bool) {
	if ctx == nil {
		return Meta{}, false
	}
	m, ok := ctx.Value(metaContextKey{}).(Meta)
	return m, ok
}

// SQLiteCheckPointStore implements Eino's CheckPointStore on top of ARTEX's
// SQLite eino_checkpoints table.
type SQLiteCheckPointStore struct {
	pg *db.DB
}

// NewSQLiteCheckPointStore wraps pg as an Eino CheckPointStore.
func NewSQLiteCheckPointStore(pg *db.DB) *SQLiteCheckPointStore {
	return &SQLiteCheckPointStore{pg: pg}
}

// Get loads persisted checkpoint bytes by checkPointID.
func (s *SQLiteCheckPointStore) Get(ctx context.Context, checkPointID string) ([]byte, bool, error) {
	if s == nil || s.pg == nil {
		return nil, false, errors.New("checkpoint store has nil db")
	}
	return s.pg.LoadEinoCheckpoint(ctx, checkPointID)
}

// Set persists checkpoint bytes along with explicit task/conversation ownership
// read from ctx via WithMeta.
func (s *SQLiteCheckPointStore) Set(ctx context.Context, checkPointID string, checkPoint []byte) error {
	if s == nil || s.pg == nil {
		return errors.New("checkpoint store has nil db")
	}
	meta, ok := MetaFrom(ctx)
	if !ok {
		return errors.New("checkpoint.Set requires checkpoint.WithMeta(ctx, ...) owner metadata")
	}
	return s.pg.SaveEinoCheckpoint(ctx, checkPointID, meta.Owner, meta.RunnerKind, meta.RunnerRef, checkPoint)
}

// Delete removes a checkpoint row once the interrupted run finishes or is cancelled.
func (s *SQLiteCheckPointStore) Delete(ctx context.Context, checkPointID string) error {
	if s == nil || s.pg == nil {
		return nil
	}
	return s.pg.DeleteEinoCheckpoint(ctx, checkPointID)
}
