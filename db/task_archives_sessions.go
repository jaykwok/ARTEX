package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// ValidateStreams checks paths before the server opens any archive member.
func (s *TaskArchiveSnapshot) ValidateStreams() error {
	if s == nil || !IsTaskArchiveFormatSupported(s.FormatVersion) {
		return ErrTaskArchiveFormatMismatch
	}
	for name, path := range s.StreamedTables {
		switch {
		case name == "llm_records" && s.FormatVersion >= 2 && path == TaskArchiveLLMRecordsPath:
		case name == "eino_sessions" && s.FormatVersion >= 4 && path == TaskArchiveEinoSessionsPath:
		default:
			return fmt.Errorf("%w: unsupported stream %q", ErrTaskArchiveFormatMismatch, name)
		}
	}
	if s.FormatVersion >= 4 {
		for _, name := range []string{"llm_records", "eino_sessions"} {
			count, ok := s.DataCounts[name]
			if s.StreamedTables[name] == "" || !ok || count < 0 {
				return fmt.Errorf("%w: missing stream or count for %s", ErrTaskArchiveFormatMismatch, name)
			}
		}
		// A v4 session history lives exclusively in the external stream.
		if _, ok := s.Tables["eino_sessions"]; ok {
			return fmt.Errorf("%w: inline eino_sessions in v4", ErrTaskArchiveFormatMismatch)
		}
	}
	return nil
}

// Messages stays a string in the envelope so JSON whitespace, escape sequences,
// and large numeric literals survive the round trip exactly as stored in SQLite.
type archivedSession struct {
	ID            string `json:"session_id"`
	TaskID        int64  `json:"task_id"`
	ExplorationID int64  `json:"exploration_id"`
	Messages      string `json:"messages"`
	UpdatedAt     string `json:"updated_at"`
}

// Pre-v4 packages may have no session table at all, or contain inline rows.
// Apply the same owner check to both archive layouts.
func restoreInlineSessions(tx *sql.Tx, s *TaskArchiveSnapshot, taskID, expID int64) error {
	rows, err := decodeArchiveRows(s.Tables["eino_sessions"])
	if err != nil {
		return err
	}
	if n, ok := s.DataCounts["eino_sessions"]; ok && n != int64(len(rows)) {
		return errors.New("inline session count differs from manifest")
	}
	for _, row := range rows {
		tid, okTask := jsonInt64(row["task_id"])
		eid, okExp := jsonInt64(row["exploration_id"])
		if !okTask || !okExp || tid != taskID || eid != expID || row["conversation_id"] != nil {
			return errors.New("invalid inline session owner")
		}
		if _, err := insertJSONRow(tx, "eino_sessions", row, false); err != nil {
			return err
		}
	}
	return nil
}

func (r archivedSession) validate(taskID, expID int64) error {
	if strings.TrimSpace(r.ID) == "" || !utf8.ValidString(r.ID) || r.TaskID != taskID || r.ExplorationID != expID || r.UpdatedAt == "" {
		return errors.New("invalid session identity or owner")
	}
	if !utf8.ValidString(r.Messages) || !strings.HasPrefix(strings.TrimSpace(r.Messages), "[") || !json.Valid([]byte(r.Messages)) {
		return errors.New("invalid session message array")
	}
	return nil
}

func writeSessionArchive(tx *sql.Tx, w io.Writer, taskID, expID int64) (int64, error) {
	rows, err := tx.Query(`SELECT session_id,task_id,exploration_id,messages,CAST(updated_at AS TEXT)
FROM eino_sessions WHERE task_id=$1 OR exploration_id=$2 ORDER BY session_id`, taskID, expID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	enc := json.NewEncoder(w)
	var count int64
	for rows.Next() {
		var r archivedSession
		if err := rows.Scan(&r.ID, &r.TaskID, &r.ExplorationID, &r.Messages, &r.UpdatedAt); err != nil {
			return 0, err
		}
		if err := r.validate(taskID, expID); err != nil {
			return 0, err
		}
		if err := enc.Encode(r); err != nil {
			return 0, err
		}
		count++
	}
	return count, rows.Err()
}

func readSessionArchive(tx *sql.Tx, src io.Reader, taskID, expID, want int64) error {
	dec := json.NewDecoder(src)
	dec.DisallowUnknownFields()
	stmt, err := tx.Prepare(`INSERT INTO eino_sessions(session_id,task_id,exploration_id,messages,updated_at)
VALUES($1,$2,$3,$4,$5)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for n := int64(0); ; n++ {
		var r archivedSession
		err := dec.Decode(&r)
		if err == io.EOF {
			if n != want {
				return fmt.Errorf("session stream has %d records, expected %d", n, want)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if n >= want {
			return errors.New("session stream exceeds declared row count")
		}
		if err := r.validate(taskID, expID); err != nil {
			return err
		}
		if _, err := stmt.Exec(r.ID, taskID, expID, r.Messages, r.UpdatedAt); err != nil {
			return err
		}
	}
}
