package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	einotool "github.com/cloudwego/eino/components/tool"
)

// TestSkillTools functionally exercises create_skill + update_skill_file against a
// temp skill dir (no DB needed — these tools only touch the filesystem).
func TestSkillTools(t *testing.T) {
	dir := t.TempDir()
	s := &Server{skillDir: dir}

	in, _ := json.Marshal(map[string]any{
		"name": "my-skill", "description": "does X", "instructions": "## do\n1. a",
	})
	res, err := s.toolCreateSkill().(einotool.InvokableTool).InvokableRun(context.Background(), string(in))
	if err != nil || strings.HasPrefix(res, "Error:") {
		t.Fatalf("create_skill: err=%v result=%q", err, res)
	}
	md, err := os.ReadFile(filepath.Join(dir, "my-skill", "SKILL.md"))
	if err != nil {
		t.Fatalf("SKILL.md not written: %v", err)
	}
	if !strings.Contains(string(md), "name: my-skill") || !strings.Contains(string(md), "description: does X") || !strings.Contains(string(md), "1. a") {
		t.Fatalf("SKILL.md content:\n%s", md)
	}

	if r, _ := s.toolCreateSkill().(einotool.InvokableTool).InvokableRun(context.Background(), string(in)); !strings.HasPrefix(r, "Error:") {
		t.Fatal("duplicate create should error")
	}

	bad, _ := json.Marshal(map[string]any{"name": "Bad Name", "description": "x"})
	if r, _ := s.toolCreateSkill().(einotool.InvokableTool).InvokableRun(context.Background(), string(bad)); !strings.HasPrefix(r, "Error:") {
		t.Fatal("invalid skill name should error")
	}

	up, _ := json.Marshal(map[string]any{"name": "my-skill", "file": "scripts/run.py", "content": "print(1)"})
	if r, err := s.toolUpdateSkillFile().(einotool.InvokableTool).InvokableRun(context.Background(), string(up)); err != nil || strings.HasPrefix(r, "Error:") {
		t.Fatalf("update_skill_file: err=%v result=%q", err, r)
	}
	got, err := os.ReadFile(filepath.Join(dir, "my-skill", "scripts", "run.py"))
	if err != nil || string(got) != "print(1)" {
		t.Fatalf("nested file not written: %v %q", err, got)
	}
	evil, _ := json.Marshal(map[string]any{"name": "my-skill", "file": "../escape.txt", "content": "x"})
	if r, _ := s.toolUpdateSkillFile().(einotool.InvokableTool).InvokableRun(context.Background(), string(evil)); !strings.HasPrefix(r, "Error:") {
		t.Fatal("path traversal should be rejected")
	}
}
