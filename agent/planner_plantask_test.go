package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderPlannerPlanTasksReadsPlantaskSubdir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tasks", "1.json"),
		[]byte(`{"id":"1","subject":"扫描登录接口","status":"pending"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A file at the backend root is not a plantask item and must be ignored.
	if err := os.WriteFile(filepath.Join(dir, "stray.json"),
		[]byte(`{"id":"9","subject":"stray","status":"pending"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := renderPlannerPlanTasks(dir)
	if !strings.Contains(out, "扫描登录接口") {
		t.Fatalf("plantask item not rendered: %q", out)
	}
	if strings.Contains(out, "stray") {
		t.Fatalf("backend-root file leaked into plan tasks: %q", out)
	}
}
