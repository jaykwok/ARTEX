package llmrec

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

type captureRoundTripper struct{ base http.RoundTripper }

func (t captureRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	capt := CaptureFrom(req.Context())
	if req.GetBody != nil {
		if rc, err := req.GetBody(); err == nil {
			b, _ := io.ReadAll(rc)
			_ = rc.Close()
			capt.SetRequest(string(b))
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	resp.Body = capt.TeeResponse(resp.StatusCode, resp.Body)
	return resp, nil
}

func TestChatModelRecorderPersistsRawBodiesAndUsage(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "eino_llmrec.sqlite")
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if err := pg.EnsureLLMRecordsTable(); err != nil {
		t.Fatal(err)
	}
	if err := pg.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}

	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_raw","usage":{"input_tokens":15,"cache_read_input_tokens":5,"output_tokens":1}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"probing"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_raw","name":"bash"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"id\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	inner, err := einomodel.NewChatModel(einomodel.Config{
		Format:     einomodel.FormatAnthropic,
		BaseURL:    srv.URL,
		APIKey:     "k",
		Model:      "claude-eino-raw",
		HTTPClient: &http.Client{Transport: captureRoundTripper{base: http.DefaultTransport}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ti, err := einomodel.ToolInfoFromMap("bash", "run shell", map[string]any{
		"type":       "object",
		"properties": map[string]any{"command": map[string]any{"type": "string"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := WrapChatModel(inner, pg, "claude-eino-raw", "raw-prof", "", "", func() bool { return true })
	bound, err := rec.WithTools([]*schema.ToolInfo{ti})
	if err != nil {
		t.Fatal(err)
	}

	session := "exp42-worker-i7"
	ctx := einomodel.WithSessionID(context.Background(), session)
	sr, err := bound.Stream(ctx, []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("go"),
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if msg.Content != "probing" || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "toolu_raw" {
		t.Fatalf("msg=%+v", msg)
	}

	// Wait briefly for the stream goroutine's finish() insert to settle.
	var id int64
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = pg.QueryRow(`SELECT id FROM llm_records WHERE session_id=$1 ORDER BY id DESC LIMIT 1`, session).Scan(&id)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("no llm_record written: %v", err)
	}
	got, err := pg.GetLLMRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.RawResponse != sse {
		t.Fatalf("RawResponse mismatch:\n got: %q\nwant: %q", got.RawResponse, sse)
	}
	if !strings.Contains(got.RawResponse, "toolu_raw") {
		t.Fatal("raw_response missing tool_use")
	}
	if strings.Contains(got.ResponseBody, "toolu_raw") {
		t.Fatal("normalized response_body should not contain raw tool_use block")
	}
	var rawReq map[string]any
	if err := json.Unmarshal([]byte(got.RawRequest), &rawReq); err != nil {
		t.Fatalf("invalid raw_request JSON: %v", err)
	}
	if tools, _ := rawReq["tools"].([]any); len(tools) != 1 {
		t.Fatalf("raw_request missing full tool schema: %v", rawReq["tools"])
	}
	if strings.Contains(got.RequestBody, "input_schema") {
		t.Fatal("normalized request_body should store tool names only")
	}

	// Early consumer close records usage once with status=error.
	profile := "cancel-" + uuid.NewString()
	rec2 := WrapChatModel(inner, pg, "claude-eino-raw", profile, "", "", func() bool { return false })
	ctx2, cancel := context.WithCancel(einomodel.WithSessionID(context.Background(), "exp0-btw-test"))
	sr2, err := rec2.Stream(ctx2, []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = sr2.Recv()
	cancel()
	sr2.Close()

	var cnt int
	var status string
	deadline = time.Now().Add(2 * time.Second)
	for {
		err = pg.QueryRow(`SELECT count(*), COALESCE(max(status),'') FROM llm_usage WHERE profile_name=$1`, profile).Scan(&cnt, &status)
		if (err == nil && cnt == 1) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || cnt != 1 || status != "error" {
		t.Fatalf("early close metering cnt=%d status=%q err=%v", cnt, status, err)
	}
}
