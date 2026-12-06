package checkpoint

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Autumn-27/artex/db"
	"github.com/cloudwego/eino/schema"
)

// SessionStore persists native Eino []*schema.Message conversation histories
// into SQLite's eino_sessions table with explicit task or conversation ownership.
type SessionStore struct {
	pg *db.DB
}

// NewSessionStore creates a SQLite-backed Eino session store.
func NewSessionStore(pg *db.DB) *SessionStore {
	return &SessionStore{pg: pg}
}

// Load reads the persisted message history for sessionID. Returns nil, nil when
// no prior session exists yet.
func (s *SessionStore) Load(ctx context.Context, sessionID string) ([]*schema.Message, error) {
	if s == nil || s.pg == nil {
		return nil, nil
	}
	raw, ok, err := s.pg.LoadEinoSession(ctx, sessionID)
	if err != nil || !ok || len(raw) == 0 {
		return nil, err
	}
	var msgs []*schema.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// Save atomically persists msgs for sessionID under owner.
func (s *SessionStore) Save(ctx context.Context, sessionID string, owner db.EinoOwner, msgs []*schema.Message) error {
	if s == nil || s.pg == nil {
		return errors.New("session store has nil db")
	}
	if msgs == nil {
		msgs = []*schema.Message{}
	}
	raw, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	return s.pg.SaveEinoSession(ctx, sessionID, owner, raw)
}

// Delete deletes one session record by sessionID.
func (s *SessionStore) Delete(ctx context.Context, sessionID string) error {
	if s == nil || s.pg == nil {
		return nil
	}
	return s.pg.DeleteEinoSession(ctx, sessionID)
}
