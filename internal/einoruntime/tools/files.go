package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/internal/einoruntime/media"
)

// NewReadTool reads a UTF-8 file with optional 1-based offset and line limit, or
// loads supported images (PNG/JPEG/GIF <=5MiB) directly as multimodal tool output.
func NewReadTool(cfg Config) *EnhancedFuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"file_path": map[string]any{"type": "string", "description": "Path to file (relative to working directory or absolute). Supports text files and PNG/JPEG/GIF images (screenshots)."},
			"offset":    map[string]any{"type": "integer", "description": "1-based starting line number (text files only)."},
			"limit":     map[string]any{"type": "integer", "description": "Maximum number of lines to return (default 400, text files only)."},
		},
		"required": []any{"file_path"},
	}
	return NewEnhancedFuncTool(
		"Read",
		"Read file contents with line numbers. Also supports reading PNG/JPEG/GIF images directly (such as browser screenshots or uploaded images) so multimodal models can inspect them without extra tools.",
		schemaMap, true, true,
		func(ctx context.Context, raw string) (*schema.ToolResult, error) {
			var in struct {
				FilePath string `json:"file_path"`
				Path     string `json:"path"`
				Offset   int    `json:"offset"`
				Limit    int    `json:"limit"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return nil, err
			}
			p := in.FilePath
			if p == "" {
				p = in.Path
			}
			full := resolvePath(cfg.WorkingDir, p)
			f, err := os.Open(full)
			if err != nil {
				return ToolResultFromText(fmt.Sprintf("Error reading %s: %v", p, err)), nil
			}
			defer f.Close()

			var header [16]byte
			n, _ := f.Read(header[:])
			if _, SeekErr := f.Seek(0, io.SeekStart); SeekErr != nil {
				return ToolResultFromText(fmt.Sprintf("Error reading %s: %v", p, SeekErr)), nil
			}
			_, isMagicImg := media.DetectImageFormat(header[:n])
			if isMagicImg || media.IsImagePath(p) {
				img, imgErr := media.PrepareImageReader(f)
				if imgErr != nil {
					if isMagicImg {
						return ToolResultFromText(fmt.Sprintf("Error reading image %s: %v", p, imgErr)), nil
					}
					// Extension looked like an image but file isn't a valid image; fall through to text read.
					if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
						return ToolResultFromText(fmt.Sprintf("Error reading %s: %v", p, seekErr)), nil
					}
				} else {
					rc := RunContextFrom(ctx)
					if rc.VisionDisabled {
						if rc.VisionFallback {
							return ToolResultFromText(fmt.Sprintf("[当前主模型已关闭直接读图，图片位于 %s (%dx%d)；请调用 analyze_image 识别图片内容]", p, img.Width, img.Height)), nil
						}
						return ToolResultFromText(fmt.Sprintf("[当前主模型已关闭直接读图且未配置独立视觉兜底模型，无法直接查看图片 %s (%dx%d)；若该模型支持多模态，请在「系统 → LLM 配置」开启「支持直接读图」，或在「视觉兜底」绑定多模态模型]", p, img.Width, img.Height)), nil
					}
					return &schema.ToolResult{
						Parts: []schema.ToolOutputPart{
							{
								Type: schema.ToolPartTypeText,
								Text: fmt.Sprintf("[图片已直接加载: %s (%dx%d, 原始 %d 字节)]", p, img.Width, img.Height, img.RawBytes),
							},
							img.ToToolOutputPart(p),
						},
					}, nil
				}
			}

			start := in.Offset
			if start < 1 {
				start = 1
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 400
			}
			var sb strings.Builder
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			lineNo := 0
			emitted := 0
			for sc.Scan() {
				lineNo++
				if lineNo < start {
					continue
				}
				if emitted >= limit {
					fmt.Fprintf(&sb, "\n... (more lines after line %d)", lineNo-1)
					break
				}
				fmt.Fprintf(&sb, "%6d\t%s\n", lineNo, sc.Text())
				emitted++
			}
			if err := sc.Err(); err != nil {
				return ToolResultFromText(fmt.Sprintf("Error scanning %s: %v", p, err)), nil
			}
			if emitted == 0 {
				return ToolResultFromText("(empty file or offset past EOF)"), nil
			}
			return ToolResultFromText(CaptureOutput(cfg.OutputDir, cfg.WorkingDir, cfg.MaxOutputChars, sb.String())), nil
		})
}

// NewWriteTool creates or overwrites a file.
func NewWriteTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"file_path": map[string]any{"type": "string", "description": "Destination file path."},
			"content":   map[string]any{"type": "string", "description": "Full text content to write."},
		},
		"required": []any{"file_path", "content"},
	}
	return NewFuncTool("Write", "Write full text content to a file, creating parent directories if needed.", schemaMap, false, false,
		func(_ context.Context, raw string) (string, error) {
			var in struct {
				FilePath string `json:"file_path"`
				Path     string `json:"path"`
				Content  string `json:"content"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			p := in.FilePath
			if p == "" {
				p = in.Path
			}
			full := resolvePath(cfg.WorkingDir, p)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return fmt.Sprintf("Error creating dir: %v", err), nil
			}
			if err := os.WriteFile(full, []byte(in.Content), 0o644); err != nil {
				return fmt.Sprintf("Error writing %s: %v", p, err), nil
			}
			return fmt.Sprintf("Wrote %d bytes to %s", len(in.Content), p), nil
		})
}

// NewEditTool performs targeted string replacement in a file.
func NewEditTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"file_path":   map[string]any{"type": "string", "description": "Target file path."},
			"old_string":  map[string]any{"type": "string", "description": "Exact text to replace."},
			"new_string":  map[string]any{"type": "string", "description": "Replacement text."},
			"replace_all": map[string]any{"type": "boolean", "description": "Replace every occurrence (default false: requires unique match)."},
		},
		"required": []any{"file_path", "old_string", "new_string"},
	}
	return NewFuncTool("Edit", "Replace exact text in a file.", schemaMap, false, false,
		func(_ context.Context, raw string) (string, error) {
			var in struct {
				FilePath   string `json:"file_path"`
				OldString  string `json:"old_string"`
				NewString  string `json:"new_string"`
				ReplaceAll bool   `json:"replace_all"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			full := resolvePath(cfg.WorkingDir, in.FilePath)
			b, err := os.ReadFile(full)
			if err != nil {
				return fmt.Sprintf("Error reading %s: %v", in.FilePath, err), nil
			}
			text := string(b)
			cnt := strings.Count(text, in.OldString)
			if cnt == 0 {
				return "Error: old_string not found", nil
			}
			if cnt > 1 && !in.ReplaceAll {
				return fmt.Sprintf("Error: old_string matched %d times; specify more context or set replace_all=true", cnt), nil
			}
			var updated string
			if in.ReplaceAll {
				updated = strings.ReplaceAll(text, in.OldString, in.NewString)
			} else {
				updated = strings.Replace(text, in.OldString, in.NewString, 1)
			}
			if err := os.WriteFile(full, []byte(updated), 0o644); err != nil {
				return fmt.Sprintf("Error writing %s: %v", in.FilePath, err), nil
			}
			return fmt.Sprintf("Updated %s (%d replacement(s))", in.FilePath, cnt), nil
		})
}

// NewMultiEditTool applies multiple sequential string edits atomically to a file.
func NewMultiEditTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"file_path": map[string]any{"type": "string"},
			"edits": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"old_string":  map[string]any{"type": "string"},
						"new_string":  map[string]any{"type": "string"},
						"replace_all": map[string]any{"type": "boolean"},
					},
					"required": []any{"old_string", "new_string"},
				},
			},
		},
		"required": []any{"file_path", "edits"},
	}
	return NewFuncTool("MultiEdit", "Apply multiple sequential edits atomically to a single file.", schemaMap, false, false,
		func(_ context.Context, raw string) (string, error) {
			var in struct {
				FilePath string `json:"file_path"`
				Edits    []struct {
					OldString  string `json:"old_string"`
					NewString  string `json:"new_string"`
					ReplaceAll bool   `json:"replace_all"`
				} `json:"edits"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			full := resolvePath(cfg.WorkingDir, in.FilePath)
			b, err := os.ReadFile(full)
			if err != nil {
				return fmt.Sprintf("Error reading %s: %v", in.FilePath, err), nil
			}
			text := string(b)
			for i, e := range in.Edits {
				cnt := strings.Count(text, e.OldString)
				if cnt == 0 {
					return fmt.Sprintf("Error: edit[%d] old_string not found", i), nil
				}
				if cnt > 1 && !e.ReplaceAll {
					return fmt.Sprintf("Error: edit[%d] matched %d times without replace_all", i, cnt), nil
				}
				if e.ReplaceAll {
					text = strings.ReplaceAll(text, e.OldString, e.NewString)
				} else {
					text = strings.Replace(text, e.OldString, e.NewString, 1)
				}
			}
			if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
				return fmt.Sprintf("Error writing %s: %v", in.FilePath, err), nil
			}
			return fmt.Sprintf("Applied %d edits to %s", len(in.Edits), in.FilePath), nil
		})
}

// NewLSTool lists directory entries.
func NewLSTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string", "description": "Directory path (default working directory)."}},
	}
	return NewFuncTool("LS", "List files and directories at a path.", schemaMap, true, true,
		func(_ context.Context, raw string) (string, error) {
			var in struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal([]byte(raw), &in)
			full := resolvePath(cfg.WorkingDir, in.Path)
			entries, err := os.ReadDir(full)
			if err != nil {
				return fmt.Sprintf("Error listing %s: %v", full, err), nil
			}
			var sb strings.Builder
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				sb.WriteString(name)
				sb.WriteByte('\n')
			}
			if sb.Len() == 0 {
				return "(empty directory)", nil
			}
			return CaptureOutput(cfg.OutputDir, cfg.WorkingDir, cfg.MaxOutputChars, sb.String()), nil
		})
}

// NewGlobTool matches file paths using doublestar glob patterns.
func NewGlobTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "Glob pattern (supports **)."},
			"path":    map[string]any{"type": "string", "description": "Base directory (default working directory)."},
		},
		"required": []any{"pattern"},
	}
	return NewFuncTool("Glob", "Find files matching a glob pattern.", schemaMap, true, true,
		func(_ context.Context, raw string) (string, error) {
			var in struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			base := resolvePath(cfg.WorkingDir, in.Path)
			matches, err := doublestar.Glob(os.DirFS(base), filepath.ToSlash(in.Pattern))
			if err != nil {
				return fmt.Sprintf("Error globbing %q: %v", in.Pattern, err), nil
			}
			sort.Strings(matches)
			if len(matches) == 0 {
				return "(no matches)", nil
			}
			if len(matches) > 500 {
				matches = append(matches[:500], fmt.Sprintf("... (%d more)", len(matches)-500))
			}
			return strings.Join(matches, "\n"), nil
		})
}

// NewGrepTool searches files with Go regular expressions.
func NewGrepTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "Regular expression pattern."},
			"path":    map[string]any{"type": "string", "description": "File or directory to search (default working directory)."},
			"glob":    map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. '*.js')."},
			"limit":   map[string]any{"type": "integer", "description": "Max matching lines (default 200)."},
		},
		"required": []any{"pattern"},
	}
	return NewFuncTool("Grep", "Search file contents by regular expression.", schemaMap, true, true,
		func(ctx context.Context, raw string) (string, error) {
			var in struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
				Glob    string `json:"glob"`
				Limit   int    `json:"limit"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			re, err := regexp.Compile(in.Pattern)
			if err != nil {
				return fmt.Sprintf("Error invalid regex: %v", err), nil
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 200
			}
			root := resolvePath(cfg.WorkingDir, in.Path)
			var matches []string
			scanFile := func(p string) {
				f, err := os.Open(p)
				if err != nil {
					return
				}
				defer f.Close()
				rel := p
				if cfg.WorkingDir != "" {
					if r, err := filepath.Rel(cfg.WorkingDir, p); err == nil {
						rel = filepath.ToSlash(r)
					}
				}
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 32*1024), 2*1024*1024)
				lineNo := 0
				for sc.Scan() {
					lineNo++
					line := sc.Text()
					if re.MatchString(line) {
						matches = append(matches, fmt.Sprintf("%s:%d:%s", rel, lineNo, line))
						if len(matches) >= limit {
							return
						}
					}
				}
			}

			info, err := os.Stat(root)
			if err != nil {
				return fmt.Sprintf("Error stat %s: %v", root, err), nil
			}
			if !info.IsDir() {
				scanFile(root)
			} else {
				_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
					if err != nil || ctx.Err() != nil {
						return nil
					}
					if d.IsDir() {
						name := d.Name()
						if name == ".git" || name == "node_modules" {
							return filepath.SkipDir
						}
						return nil
					}
					if len(matches) >= limit {
						return fs.SkipAll
					}
					if in.Glob != "" {
						ok, _ := doublestar.Match(in.Glob, d.Name())
						if !ok {
							return nil
						}
					}
					scanFile(p)
					return nil
				})
			}
			if len(matches) == 0 {
				return "(no matches)", nil
			}
			return CaptureOutput(cfg.OutputDir, cfg.WorkingDir, cfg.MaxOutputChars, strings.Join(matches, "\n")), nil
		})
}

// NewSleepTool pauses execution for a bounded number of seconds (context-cancellable).
func NewSleepTool() *FuncTool {
	schemaMap := map[string]any{
		"type":       "object",
		"properties": map[string]any{"seconds": map[string]any{"type": "number", "description": "Duration to sleep in seconds (max 300)."}},
		"required":   []any{"seconds"},
	}
	return NewFuncTool("Sleep", "Pause for the specified duration in seconds (cancellable).", schemaMap, true, true,
		func(ctx context.Context, raw string) (string, error) {
			var in struct {
				Seconds float64 `json:"seconds"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			if in.Seconds <= 0 {
				return "slept 0s", nil
			}
			if in.Seconds > 300 {
				in.Seconds = 300
			}
			d := time.Duration(in.Seconds * float64(time.Second))
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-t.C:
				return fmt.Sprintf("slept %s", d.Round(100*time.Millisecond)), nil
			}
		})
}
