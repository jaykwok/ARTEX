package toolrun

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

type outputWriter struct {
	mu     sync.Mutex
	file   *os.File
	size   int
	last   time.Time
	cancel context.CancelFunc
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = time.Now()
	if w.size+len(p) > 32<<20 {
		w.cancel()
		return 0, fmt.Errorf("tool output exceeds 32 MiB")
	}
	n, err := w.file.Write(p)
	w.size += n
	return n, err
}

// RunCommand always uses an argv vector. No shell, interpolation or eval.
func RunCommand(ctx context.Context, command string, args []string, rc einotools.RunContext, idle time.Duration) (CommandResult, error) {
	if rc.WorkingDir == "" {
		return CommandResult{Text: "Error: recipe requires a session working directory", IsError: true}, nil
	}
	dir := rc.OutputDir
	if dir == "" {
		dir = filepath.Join(rc.WorkingDir, "cmd-output")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return CommandResult{Text: "Error: " + err.Error(), IsError: true}, nil
	}
	f, err := os.CreateTemp(dir, "recipe-*.log")
	if err != nil {
		return CommandResult{Text: "Error: " + err.Error(), IsError: true}, nil
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &outputWriter{file: f, last: time.Now(), cancel: cancel}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = rc.WorkingDir
	cmd.Env = append(os.Environ(), rc.Env...)
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.WaitDelay = 2 * time.Second
	einotools.PrepareCommand(cmd)
	if err := cmd.Start(); err != nil {
		return CommandResult{Text: "Error: " + err.Error(), IsError: true}, nil
	}
	cleanup, err := einotools.ContainCommand(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return CommandResult{Text: "Error: process isolation: " + err.Error(), IsError: true}, nil
	}
	defer cleanup()
	stop := context.AfterFunc(ctx, func() { einotools.KillCommand(cmd) })
	defer stop()
	finished := make(chan struct{})
	if idle > 0 {
		go func() {
			timer := time.NewTicker(time.Second)
			defer timer.Stop()
			for {
				select {
				case <-finished:
					return
				case <-ctx.Done():
					return
				case <-timer.C:
					w.mu.Lock()
					quiet := time.Since(w.last) > idle
					w.mu.Unlock()
					if quiet {
						cancel()
						return
					}
				}
			}
		}()
	}
	err = cmd.Wait()
	close(finished)
	if _, e := f.Seek(0, io.SeekStart); e != nil {
		return CommandResult{Text: "Error: " + e.Error(), IsError: true}, nil
	}
	// Full output stays in the private file. Only a bounded preview reaches memory.
	preview, e := io.ReadAll(io.LimitReader(f, 30000))
	if e != nil {
		return CommandResult{Text: "Error: " + e.Error(), IsError: true}, nil
	}
	text := strings.ToValidUTF8(string(preview), "")
	if w.size > len(preview) {
		text += fmt.Sprintf("\n<persisted-output>Full output: %s (%d bytes)</persisted-output>", f.Name(), w.size)
	}
	if err != nil {
		text += "\nExecution failed: " + err.Error() + "\nOutput file: " + f.Name()
	}
	return CommandResult{Text: text, IsError: err != nil}, nil
}
