package mcphttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/internal/einoruntime/media"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/jaykwok/artex/internal/tooloutput"
)

// parseMCPToolResult decodes an MCP tools/call result across both HTTP/SSE and
// stdio transports. Text blocks are bounded via tooloutput.Capture, while image
// blocks are persisted to disk (for evidence/re-reading) and attached directly
// as multimodal ToolOutputPart images unless the active model disabled vision.
func parseMCPToolResult(ctx context.Context, toolName string, raw json.RawMessage) *schema.ToolResult {
	var parsed struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MIMEType string `json:"mimeType"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return einotools.ToolResultFromText("Error: bad MCP response: " + err.Error())
	}

	rc := einotools.RunContextFrom(ctx)
	var textParts []string
	var imgParts []schema.ToolOutputPart

	for _, blk := range parsed.Content {
		switch blk.Type {
		case "image":
			dataStr := strings.TrimSpace(blk.Data)
			if dataStr == "" {
				continue
			}
			rawImg, err := base64.StdEncoding.DecodeString(dataStr)
			if err != nil {
				rawImg, err = base64.RawStdEncoding.DecodeString(dataStr)
			}
			if err != nil {
				textParts = append(textParts, fmt.Sprintf("[MCP 返回图片解码失败: %v]", err))
				continue
			}
			savedPath, persistErr := media.PersistMCPImage(rc.OutputDir, rc.WorkingDir, toolName, blk.MIMEType, rawImg)
			pathLabel := savedPath
			if pathLabel == "" {
				pathLabel = "(未落盘)"
			}
			if persistErr != nil {
				pathLabel = fmt.Sprintf("(保存失败: %v)", persistErr)
			}
			if rc.VisionDisabled {
				if rc.VisionFallback && savedPath != "" {
					textParts = append(textParts, fmt.Sprintf("[MCP 返回图片已保存: %s；当前主模型已关闭直接读图，请调用 analyze_image 识别图片内容]", savedPath))
				} else {
					textParts = append(textParts, fmt.Sprintf("[MCP 返回图片已保存: %s；当前主模型已关闭直接读图且未配置独立视觉兜底模型，如需看图请在「系统 → LLM 配置」开启「支持直接读图」或绑定视觉兜底]", pathLabel))
				}
				continue
			}
			img, prepErr := media.PrepareImage(rawImg)
			if prepErr != nil {
				textParts = append(textParts, fmt.Sprintf("[MCP 返回图片已保存: %s，但无法直接编码为多模态输入: %v]", pathLabel, prepErr))
				continue
			}
			textParts = append(textParts, fmt.Sprintf("[MCP 返回图片已直接加载并保存: %s (%dx%d)]", pathLabel, img.Width, img.Height))
			imgParts = append(imgParts, img.ToToolOutputPart(savedPath))
		default:
			if blk.Text != "" {
				textParts = append(textParts, blk.Text)
			}
		}
	}

	textOut := strings.Join(textParts, "\n")
	if textOut == "" && len(imgParts) == 0 {
		textOut = "(no output)"
	}
	if parsed.IsError && !strings.HasPrefix(textOut, "Error:") {
		textOut = "Error: " + textOut
	}
	if textOut != "" {
		textOut = tooloutput.Capture(ctx, textOut)
	}

	out := make([]schema.ToolOutputPart, 0, len(imgParts)+1)
	if textOut != "" {
		out = append(out, schema.ToolOutputPart{Type: schema.ToolPartTypeText, Text: textOut})
	}
	out = append(out, imgParts...)
	return &schema.ToolResult{Parts: out}
}
