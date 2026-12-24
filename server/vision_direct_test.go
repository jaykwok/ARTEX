package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/agent"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

func TestDirectVisionProfileDefaultGatingAndUploads(t *testing.T) {
	t.Setenv("ARTEX_DB_PATH", filepath.Join(t.TempDir(), "vision.sqlite"))
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	td := t.TempDir()
	s := newTestServer(t, t.Context(), m, td, td, td)
	h := s.Handler()
	token, err := signTestJWT(t, s)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Creating a profile without supports_vision defaults to true.
	saveReq := httptest.NewRequest(http.MethodPost, "/api/llm/profiles", strings.NewReader(`{"name":"mm-default","format":"openai","model":"gpt-4o","api_key":"sk-test"}`))
	saveReq.Header.Set("Authorization", "Bearer "+token)
	saveRec := httptest.NewRecorder()
	h.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != 200 {
		t.Fatalf("save default vision profile failed: %d %s", saveRec.Code, saveRec.Body.String())
	}
	var saveResp struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(saveRec.Body.Bytes(), &saveResp)
	p, err := m.pg.ProfileByID(saveResp.ID)
	if err != nil || p == nil || !p.SupportsVision {
		t.Fatalf("expected supports_vision=true by default, got %+v err=%v", p, err)
	}

	// 2. Explicit supports_vision=false persists cleanly.
	saveTextReq := httptest.NewRequest(http.MethodPost, "/api/llm/profiles", strings.NewReader(`{"name":"text-only","format":"openai","model":"deepseek-r1","api_key":"sk-test","supports_vision":false}`))
	saveTextReq.Header.Set("Authorization", "Bearer "+token)
	saveTextRec := httptest.NewRecorder()
	h.ServeHTTP(saveTextRec, saveTextReq)
	if saveTextRec.Code != 200 {
		t.Fatalf("save text-only profile failed: %d %s", saveTextRec.Code, saveTextRec.Body.String())
	}
	var textResp struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(saveTextRec.Body.Bytes(), &textResp)
	pt, err := m.pg.ProfileByID(textResp.ID)
	if err != nil || pt == nil || pt.SupportsVision {
		t.Fatalf("expected supports_vision=false, got %+v err=%v", pt, err)
	}

	// 3. Even when fallback vision_profile_id is configured, analyze_image is ONLY
	// mounted when the active model has SupportsVision=false.
	if err := m.pg.SetSetting(visionProfileSetting, json.Number(string(rune('0'))).String()); err != nil {
		t.Fatal(err)
	}
	putReq := httptest.NewRequest(http.MethodPut, "/api/llm/vision", strings.NewReader(`{"profile_id":`+i64s(saveResp.ID)+`}`))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != 200 {
		t.Fatalf("bind fallback vision failed: %d %s", putRec.Code, putRec.Body.String())
	}

	hasAnalyze := func(list []einotool.BaseTool) bool {
		for _, tool := range list {
			if einotools.ToolName(tool) == "analyze_image" {
				return true
			}
		}
		return false
	}
	augment := buildAgentAugment(m.pg, s.skillDir, s.mcpSchemas, s.hostTools)

	visionExtra, _, cleanup1 := augment(agent.WithSupportsVision(context.Background(), true), "worker")
	defer cleanup1()
	if hasAnalyze(visionExtra) {
		t.Fatal("vision-capable model must not mount analyze_image indirect bypass")
	}

	textExtra, _, cleanup2 := augment(agent.WithSupportsVision(context.Background(), false), "worker")
	defer cleanup2()
	if !hasAnalyze(textExtra) {
		t.Fatal("text-only model with configured fallback must mount analyze_image")
	}

	// 4. Uploaded PNG attachment attaches inline image for vision models and degrades for text-only models.
	baseDir := t.TempDir()
	upDir := filepath.Join(baseDir, "uploads")
	if err := os.MkdirAll(upDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 12, 10)))
	if err := os.WriteFile(filepath.Join(upDir, "login.png"), pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	atts := []chatAttachment{{Name: "login.png", Path: "uploads/login.png", Size: int64(pngBuf.Len())}}

	msgVision, partsVision := composeAgentInput("看下登录页", atts, baseDir, true, false)
	if len(partsVision) != 1 || partsVision[0].Type != schema.ChatMessagePartTypeImageURL {
		t.Fatalf("expected 1 inline image part for vision model, got %+v", partsVision)
	}
	if !strings.Contains(msgVision, "已作为图片直接附给模型") {
		t.Fatalf("unexpected vision manifest: %q", msgVision)
	}

	msgText, partsText := composeAgentInput("看下登录页", atts, baseDir, false, false)
	if len(partsText) != 0 {
		t.Fatalf("text-only model must not receive inline image parts, got %d", len(partsText))
	}
	if !strings.Contains(msgText, "视觉兜底") {
		t.Fatalf("expected fallback reminder in text-only manifest, got %q", msgText)
	}
}

func TestMeterToolPreservesEnhancedInvokableTool(t *testing.T) {
	called := false
	base := einotools.NewEnhancedFuncTool("Read", "read", nil, true, true, func(context.Context, string) (*schema.ToolResult, error) {
		called = true
		return einotools.ToolResultFromText("ok"), nil
	})
	rec := &recordingToolUsage{}
	wrapped := meterTool(base, rec, "Read", "worker", agent.RunInfo{})
	enh, ok := wrapped.(einotool.EnhancedInvokableTool)
	if !ok {
		t.Fatal("meterTool stripped EnhancedInvokableTool interface")
	}
	if ro, ok := wrapped.(einotools.ReadOnlyTool); !ok || !ro.ReadOnly() {
		t.Fatal("meterTool stripped ReadOnlyTool on enhanced tool")
	}
	if cs, ok := wrapped.(einotools.ConcurrencySafeTool); !ok || !cs.ConcurrencySafe() {
		t.Fatal("meterTool stripped ConcurrencySafeTool on enhanced tool")
	}
	res, err := enh.InvokableRun(context.Background(), &schema.ToolArgument{Text: `{}`})
	if err != nil || !called || einotools.ToolResultText(res) != "ok" {
		t.Fatalf("enhanced invocation failed: called=%v res=%v err=%v", called, res, err)
	}
	if len(rec.rows) != 1 || rec.rows[0].ToolKey != "Read" {
		t.Fatalf("expected 1 tool usage row, got %+v", rec.rows)
	}
}

func TestSyncBrowserMCPProxyStealthCDPAndLegacy(t *testing.T) {
	t.Setenv("ARTEX_DB_PATH", filepath.Join(t.TempDir(), "browser-proxy.sqlite"))
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	// Default seeded browser MCP uses StealthCDP and should receive --proxy when global proxy is set.
	if err := m.SetGlobalProxy("http://127.0.0.1:8788"); err != nil {
		t.Fatal(err)
	}
	m.syncBrowserMCPProxy()

	list, err := m.pg.ListMCP()
	if err != nil {
		t.Fatal(err)
	}
	var browserArgs []string
	for _, s := range list {
		if s.Name == browserMCPName {
			browserArgs = decodeStrSlice(s.Args)
			break
		}
	}
	joined := strings.Join(browserArgs, " ")
	if !strings.Contains(joined, "stealthcdp") {
		t.Fatalf("expected seeded stealthcdp browser MCP, got %v", browserArgs)
	}
	if !strings.Contains(joined, "--proxy http://127.0.0.1:8788") {
		t.Fatalf("expected --proxy flag for stealthcdp, got %v", browserArgs)
	}
	if !strings.Contains(joined, "--extensions downloads,evaluate,network,console,admin") {
		t.Fatalf("expected --extensions preserved alongside --proxy, got %v", browserArgs)
	}

	// Clearing proxy removes --proxy cleanly while preserving StealthCDP --extensions.
	if err := m.SetGlobalProxy(""); err != nil {
		t.Fatal(err)
	}
	m.syncBrowserMCPProxy()
	list, _ = m.pg.ListMCP()
	for _, s := range list {
		if s.Name == browserMCPName {
			after := strings.Join(decodeStrSlice(s.Args), " ")
			if strings.Contains(after, "--proxy") {
				t.Fatalf("expected --proxy stripped, got %s", string(s.Args))
			}
			if !strings.Contains(after, "--extensions downloads,evaluate,network,console,admin") {
				t.Fatalf("expected --extensions preserved after stripping proxy, got %s", string(s.Args))
			}
		}
	}

	// Verify stripProxyArgs removes both StealthCDP --proxy and legacy --proxy-server forms.
	cleaned := stripProxyArgs([]string{"-y", "stealthcdp", "--proxy", "http://1.2.3.4:8080", "--proxy=http://x", "--proxy-server", "http://y", "--proxy-bypass=a", "--headless"})
	if got := strings.Join(cleaned, " "); got != "-y stealthcdp --headless" {
		t.Fatalf("unexpected stripProxyArgs result: %q", got)
	}
}
