package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileToolsAndOutputSpill(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(dir, "cmd-output")
	cfg := Config{WorkingDir: dir, OutputDir: outDir, MaxOutputChars: 120}

	wt := NewWriteTool(cfg)
	if res, err := wt.InvokableRun(context.Background(), `{"file_path":"sub/a.txt","content":"line1\nalpha\nline3\n"}`); err != nil || !strings.Contains(res, "Wrote") {
		t.Fatalf("Write: res=%q err=%v", res, err)
	}

	rt := NewReadTool(cfg)
	if res, err := rt.InvokableRun(context.Background(), `{"file_path":"sub/a.txt","offset":2,"limit":1}`); err != nil || !strings.Contains(res, "alpha") {
		t.Fatalf("Read: res=%q err=%v", res, err)
	}

	et := NewEditTool(cfg)
	if res, err := et.InvokableRun(context.Background(), `{"file_path":"sub/a.txt","old_string":"alpha","new_string":"beta"}`); err != nil || !strings.Contains(res, "Updated") {
		t.Fatalf("Edit: res=%q err=%v", res, err)
	}

	mt := NewMultiEditTool(cfg)
	if res, err := mt.InvokableRun(context.Background(), `{"file_path":"sub/a.txt","edits":[{"old_string":"line1","new_string":"first"},{"old_string":"beta","new_string":"second"}]}`); err != nil || !strings.Contains(res, "Applied 2") {
		t.Fatalf("MultiEdit: res=%q err=%v", res, err)
	}

	gt := NewGlobTool(cfg)
	if res, err := gt.InvokableRun(context.Background(), `{"pattern":"**/*.txt"}`); err != nil || !strings.Contains(res, "sub/a.txt") {
		t.Fatalf("Glob: res=%q err=%v", res, err)
	}

	gr := NewGrepTool(cfg)
	if res, err := gr.InvokableRun(context.Background(), `{"pattern":"second","glob":"*.txt"}`); err != nil || !strings.Contains(res, "sub/a.txt:2:second") {
		t.Fatalf("Grep: res=%q err=%v", res, err)
	}

	// Verify large output spill is bounded, persisted on disk, and idempotent.
	big := strings.Repeat("0123456789abcdef", 20)
	spilled := CaptureOutput(outDir, dir, 100, big)
	if !strings.Contains(spilled, "<persisted-output>") || len(spilled) >= len(big) {
		t.Fatalf("expected spilled preview, got len=%d %q", len(spilled), spilled)
	}
	if CaptureOutput(outDir, dir, 100, spilled) != spilled {
		t.Fatal("CaptureOutput was not idempotent")
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 spilled file in %s, got %d err=%v", outDir, len(entries), err)
	}
}

func TestBashForegroundBackgroundAndTaskLifecycle(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager(context.Background(), filepath.Join(dir, "cmd-output"), 0)
	defer tm.Close()

	cfg := Config{
		WorkingDir: dir,
		OutputDir:  filepath.Join(dir, "cmd-output"),
		BashEnv:    []string{"ARTEX_TEST_ENV=eino_ok"},
		Tasks:      tm,
	}
	bash := NewBashTool(cfg)
	out, err := bash.InvokableRun(context.Background(), `{"command":"echo hello_artex"}`)
	if err != nil || !strings.Contains(out, "hello_artex") {
		t.Fatalf("Bash foreground: out=%q err=%v", out, err)
	}

	bgOut, err := bash.InvokableRun(context.Background(), `{"command":"echo bg_done","run_in_background":true}`)
	if err != nil || !strings.Contains(bgOut, "Started background task bg-") {
		t.Fatalf("Bash bg: out=%q err=%v", bgOut, err)
	}
	tasks := tm.List()
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	tout := NewTaskOutputTool(tm, cfg)
	res, err := tout.InvokableRun(context.Background(), `{"task_id":"`+tasks[0].ID+`","wait":true,"timeout_ms":5000}`)
	if err != nil || !strings.Contains(res, "status=completed") || !strings.Contains(res, "bg_done") {
		t.Fatalf("TaskOutput: res=%q err=%v", res, err)
	}
}

func TestWebFetchAndDeepSeekSearchMock(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			var body map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"search hit: CVE-2026-0001"}]}`)
			return
		}
		w.Header().Set("X-Test", "yes")
		_, _ = io.WriteString(w, "target-body")
	}))
	defer srv.Close()

	cfg := Config{
		EnableWebFetch: true,
		WebSearch: WebSearchConfig{
			Enabled:         true,
			Backend:         "deepseek",
			DeepSeekBaseURL: srv.URL,
			DeepSeekAPIKey:  "sk-ds",
			DeepSeekModel:   "deepseek-chat",
		},
	}
	wf := NewWebFetchTool(cfg)
	got, err := wf.InvokableRun(context.Background(), `{"url":"`+srv.URL+`/probe"}`)
	if err != nil || !strings.Contains(got, "target-body") || !strings.Contains(got, "X-Test: yes") {
		t.Fatalf("WebFetch: got=%q err=%v", got, err)
	}

	ws := NewWebSearchTool(cfg)
	sGot, err := ws.InvokableRun(context.Background(), `{"query":"CVE-2026-0001"}`)
	if err != nil || !strings.Contains(sGot, "CVE-2026-0001") {
		t.Fatalf("WebSearch deepseek: got=%q err=%v", sGot, err)
	}

	// Verify Sleep honors context cancellation immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := NewSleepTool().InvokableRun(ctx, `{"seconds":10}`); err == nil {
		t.Fatal("expected Sleep to return ctx error on cancel")
	}
}
