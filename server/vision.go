package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/media"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

const visionProfileSetting = "vision_profile_id"

var visionFallbackSlots = make(chan struct{}, 4)

// visionScopedTool exposes the optional analyze_image fallback to execution/chat
// agents (never planner) while preserving ReadOnly and ConcurrencySafe traits.
// buildAgentAugment further gates it so vision-capable models never mount it.
type visionScopedTool struct{ einotools.ToolDecorator }

func (*visionScopedTool) AllowedAgent(agentKey string) bool {
	return agentKey != "planner" && agentKey != "goals"
}

func (s *Server) visionProfileID() int64 {
	v, _, _ := s.m.pg.GetSetting(visionProfileSetting)
	id, _ := strconv.ParseInt(v, 10, 64)
	return id
}

func (s *Server) getVision(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"profile_id": s.visionProfileID()})
}

func (s *Server) setVision(w http.ResponseWriter, r *http.Request) {
	var a struct {
		ProfileID int64 `json:"profile_id"`
	}
	if decode(r, &a) != nil || a.ProfileID < 0 {
		writeErr(w, 400, "invalid profile_id")
		return
	}
	if a.ProfileID > 0 {
		if p, e := s.m.pg.ProfileByID(a.ProfileID); e != nil || p == nil {
			writeErr(w, 400, "profile not found")
			return
		}
	}
	if err := s.m.pg.SetSetting(visionProfileSetting, strconv.FormatInt(a.ProfileID, 10)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.getVision(w, r)
}

// visionTool builds the opt-in analyze_image fallback for text-only profiles
// (supports_vision=false). It reuses ARTEX's standard media.PrepareImageReader
// and einomodel.ChatModel instead of maintaining a separate HTTP vision stack.
func (s *Server) visionTool() einotool.InvokableTool {
	return einotools.NewFuncTool(
		"analyze_image",
		"纯文本主模型的图片识别兜底工具：使用已绑定的独立多模态模型读取当前运行目录内的 PNG/JPEG/GIF（<=5MiB）并返回文字分析。仅在当前主模型关闭直接读图时启用。",
		objSchema(map[string]any{
			"image_path": strParam("当前运行目录内的图片路径"),
			"question":   strParam("需要识别的页面或图片信息"),
		}, "image_path", "question"),
		true, true,
		func(ctx context.Context, rawArgs string) (string, error) {
			var a struct {
				Path     string `json:"image_path"`
				Question string `json:"question"`
			}
			rc := einotools.RunContextFrom(ctx)
			if json.Unmarshal([]byte(rawArgs), &a) != nil || rc.WorkingDir == "" {
				return toolErr("invalid image arguments or working directory")
			}
			question := strings.TrimSpace(a.Question)
			if question == "" || len(question) > 8000 {
				return toolErr("question (<=8000 bytes) is required")
			}
			id := s.visionProfileID()
			if id <= 0 {
				return toolErr("未绑定视觉兜底模型，请在「系统 → LLM 配置 → 视觉兜底」中选择")
			}
			cfg, ok := s.loadProfileConfig(id)
			if !ok {
				return toolErr("视觉兜底模型配置不可用")
			}
			// Always allow multimodal payloads on the explicitly bound fallback model.
			cfg.DisableVision = false

			path := a.Path
			if filepath.IsAbs(path) {
				var err error
				path, err = filepath.Rel(rc.WorkingDir, path)
				if err != nil {
					return toolErr(err.Error())
				}
			}
			if !filepath.IsLocal(path) || strings.Contains(path, ":") {
				return toolErr("image must be inside this run directory")
			}
			root, err := os.OpenRoot(rc.WorkingDir)
			if err != nil {
				return toolErr(err.Error())
			}
			defer root.Close()
			f, err := root.Open(path)
			if err != nil {
				return toolErr(err.Error())
			}
			defer f.Close()

			img, err := media.PrepareImageReader(f)
			if err != nil {
				return toolErr(err.Error())
			}

			select {
			case visionFallbackSlots <- struct{}{}:
				defer func() { <-visionFallbackSlots }()
			case <-ctx.Done():
				return toolErr(ctx.Err().Error())
			}

			cm, err := cfg.NewChatModel()
			if err != nil {
				return toolErr(err.Error())
			}
			started := time.Now()
			callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			msg := &schema.Message{
				Role: schema.User,
				UserInputMultiContent: []schema.MessageInputPart{
					{Type: schema.ChatMessagePartTypeText, Text: question},
					img.ToMessageInputPart(path),
				},
			}
			resp, err := cm.Generate(callCtx, []*schema.Message{msg}, model.WithMaxTokens(2048), einomodel.WithNonStreaming(true))
			info := agent.RunInfoFrom(ctx)
			status := "ok"
			var inTok, outTok int
			if err != nil {
				status = "error"
			} else if resp != nil && resp.ResponseMeta != nil && resp.ResponseMeta.Usage != nil {
				inTok = resp.ResponseMeta.Usage.PromptTokens
				outTok = resp.ResponseMeta.Usage.CompletionTokens
			}
			profileName := ""
			if p, e := s.m.pg.ProfileByID(id); e == nil && p != nil {
				profileName = p.Name
			}
			if e := s.m.pg.InsertLLMUsage(&db.LLMUsage{
				TaskID:        strconv.FormatInt(info.TaskID, 10),
				ExplorationID: info.ExplorationID,
				Worker:        "vision",
				Model:         cfg.Model,
				ProfileName:   profileName,
				LatencyMs:     int(time.Since(started).Milliseconds()),
				InputTokens:   inTok,
				OutputTokens:  outTok,
				Status:        status,
			}); e != nil {
				log.Printf("[vision] usage: %v", e)
			}
			if err != nil {
				return toolErr(err.Error())
			}
			text := strings.TrimSpace(einotools.MessageDisplayText(resp))
			if text == "" {
				return toolErr("empty vision response")
			}
			return text, nil
		})
}
