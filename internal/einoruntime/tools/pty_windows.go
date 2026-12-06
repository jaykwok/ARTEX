//go:build windows

package tools

import (
	"context"
	"errors"
	"time"
)

// InteractiveShellDisabled reports that Unix PTY shells are disabled on Windows.
func InteractiveShellDisabled() bool { return true }

type ptySession struct {
	id        string
	command   string
	startedAt time.Time
}

func startPTYSession(_ context.Context, _, _, _ string, _ []string, _, _ int) (*ptySession, error) {
	return nil, errors.New("interactive PTY shell is not supported on Windows")
}

func (s *ptySession) write(string) error         { return errors.New("unsupported on Windows") }
func (s *ptySession) snapshot() (string, bool, error) { return "", true, errors.New("unsupported on Windows") }
func (s *ptySession) close() error               { return nil }
