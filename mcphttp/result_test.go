package mcphttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

func TestParseMCPToolResultImageDirectAndFallback(t *testing.T) {
	var rawPNG bytes.Buffer
	if err := png.Encode(&rawPNG, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": "screenshot captured"},
			{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(rawPNG.Bytes())},
		},
	})

	t.Run("direct vision returns multimodal image part and persists screenshot", func(t *testing.T) {
		work := t.TempDir()
		outDir := filepath.Join(work, "cmd-output")
		ctx := einotools.WithRunContext(context.Background(), einotools.RunContext{
			WorkingDir: work,
			OutputDir:  outDir,
		})
		res := parseMCPToolResult(ctx, "mcp__browser__browser_take_screenshot", payload)
		if res == nil || len(res.Parts) != 2 {
			t.Fatalf("want 2 parts (text+image), got %+v", res)
		}
		if res.Parts[0].Type != schema.ToolPartTypeText || !strings.Contains(res.Parts[0].Text, "screenshot captured") || !strings.Contains(res.Parts[0].Text, "cmd-output/mcp-images/") {
			t.Fatalf("unexpected text part: %+v", res.Parts[0])
		}
		if res.Parts[1].Type != schema.ToolPartTypeImage || res.Parts[1].Image == nil || res.Parts[1].Image.Base64Data == nil || *res.Parts[1].Image.Base64Data == "" {
			t.Fatalf("expected inline image part, got %+v", res.Parts[1])
		}
		savedRel, _ := res.Parts[1].Extra["path"].(string)
		if savedRel == "" {
			t.Fatalf("expected saved path metadata in image part Extra")
		}
		if _, err := os.Stat(filepath.Join(work, filepath.FromSlash(savedRel))); err != nil {
			t.Fatalf("persisted MCP screenshot missing: %v", err)
		}
	})

	t.Run("text-only model strips image part and emits guidance", func(t *testing.T) {
		work := t.TempDir()
		outDir := filepath.Join(work, "cmd-output")
		ctx := einotools.WithRunContext(context.Background(), einotools.RunContext{
			WorkingDir:     work,
			OutputDir:      outDir,
			VisionDisabled: true,
			VisionFallback: true,
		})
		res := parseMCPToolResult(ctx, "mcp__browser__browser_take_screenshot", payload)
		if res == nil || len(res.Parts) != 1 {
			t.Fatalf("text-only model must not receive image parts, got %+v", res)
		}
		if !strings.Contains(res.Parts[0].Text, "analyze_image") {
			t.Fatalf("expected analyze_image guidance, got %q", res.Parts[0].Text)
		}
	})

	t.Run("stealthcdp 0.5.2+ default jpeg preview screenshot works end-to-end", func(t *testing.T) {
		var rawJPEG bytes.Buffer
		if err := jpeg.Encode(&rawJPEG, image.NewRGBA(image.Rect(0, 0, 24, 16)), &jpeg.Options{Quality: 80}); err != nil {
			t.Fatal(err)
		}
		jpegPayload, _ := json.Marshal(map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": `{"tabId":"t1","mimeType":"image/jpeg","width":24,"height":16}`},
				{"type": "image", "mimeType": "image/jpeg", "data": base64.StdEncoding.EncodeToString(rawJPEG.Bytes())},
			},
		})
		work := t.TempDir()
		outDir := filepath.Join(work, "cmd-output")
		ctx := einotools.WithRunContext(context.Background(), einotools.RunContext{
			WorkingDir: work,
			OutputDir:  outDir,
		})
		res := parseMCPToolResult(ctx, "mcp__browser__browser_screenshot", jpegPayload)
		if res == nil || len(res.Parts) != 2 {
			t.Fatalf("want 2 parts (text+image), got %+v", res)
		}
		savedRel, _ := res.Parts[1].Extra["path"].(string)
		if !strings.HasSuffix(savedRel, ".jpg") {
			t.Fatalf("expected .jpg persisted screenshot, got %q", savedRel)
		}
		if _, err := os.Stat(filepath.Join(work, filepath.FromSlash(savedRel))); err != nil {
			t.Fatalf("persisted JPEG screenshot missing: %v", err)
		}
	})
}
