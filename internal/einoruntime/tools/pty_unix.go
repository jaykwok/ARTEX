//go:build !windows

package tools

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/hinshun/vt10x"
)

// InteractiveShellDisabled reports whether interactive PTY sessions are unavailable or disabled via env.
func InteractiveShellDisabled() bool {
	return os.Getenv("AGENT_CORE_DISABLE_INTERACTIVE_SHELL") == "1" ||
		os.Getenv("ARTEX_DISABLE_INTERACTIVE_SHELL") == "1"
}

type ptySession struct {
	id        string
	command   string
	cmd       *exec.Cmd
	ptmx      *os.File
	term      vt10x.Terminal
	mu        sync.Mutex
	buf       bytes.Buffer
	closed    bool
	exitErr   error
	startedAt time.Time
}

func startPTYSession(ctx context.Context, id, command, workDir string, env []string, cols, rows int) (*ptySession, error) {
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 40
	}
	bin, args := shellCommand(command)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.Env = mergeEnv(os.Environ(), append(env, "TERM=xterm-256color"))
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}
	s := &ptySession{
		id:        id,
		command:   command,
		cmd:       cmd,
		ptmx:      ptmx,
		term:      vt10x.New(vt10x.WithSize(cols, rows)),
		startedAt: time.Now(),
	}
	go s.readLoop()
	return s, nil
}

func (s *ptySession) readLoop() {
	tmp := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(tmp)
		if n > 0 {
			s.mu.Lock()
			_, _ = s.term.Write(tmp[:n])
			s.buf.Write(tmp[:n])
			if s.buf.Len() > 256*1024 {
				keep := append([]byte(nil), s.buf.Bytes()[s.buf.Len()-128*1024:]...)
				s.buf.Reset()
				s.buf.Write(keep)
			}
			s.mu.Unlock()
		}
		if err != nil {
			if err != io.EOF {
				s.mu.Lock()
				s.exitErr = err
				s.mu.Unlock()
			}
			break
		}
	}
	waitErr := s.cmd.Wait()
	s.mu.Lock()
	s.closed = true
	if waitErr != nil {
		s.exitErr = waitErr
	}
	s.mu.Unlock()
}

func (s *ptySession) write(data string) error {
	_, err := io.WriteString(s.ptmx, data)
	return err
}

func (s *ptySession) snapshot() (screen string, closed bool, exitErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.term.String(), s.closed, s.exitErr
}

func (s *ptySession) close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.ptmx.Close()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	return nil
}
