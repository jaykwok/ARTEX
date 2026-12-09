// Package media provides bounded image validation, normalization (resize + JPEG
// compression), MCP image persistence, and Eino multimodal part builders shared
// across Read, MCP clients, chat/task uploads, and optional text-only fallbacks.
package media

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/eino/schema"
)

const (
	// MaxRawBytes caps uncompressed/encoded image file bytes read from disk or MCP.
	MaxRawBytes = 5 << 20 // 5 MiB
	// MaxPixels caps decoded image pixel count to defeat decompression bombs.
	MaxPixels = 24_000_000
	// MaxDim bounds the longest edge of normalized images sent to LLMs.
	MaxDim = 2048
	// MaxEncodedBase64Bytes caps the base64 payload size per image sent to LLMs.
	MaxEncodedBase64Bytes = 512 << 10 // 512 KiB
	// ExtraKeyPath stores the display/workspace path on multimodal image parts so
	// history pruning and text-only degradation can reference the saved image path.
	ExtraKeyPath = "path"
)

// PreparedImage holds a normalized, size-bounded JPEG image ready to attach to
// Eino UserInputMultiContent or ToolResult parts.
type PreparedImage struct {
	MIMEType     string
	JPEGBytes    []byte
	Base64       string
	Width        int
	Height       int
	SourceFormat string
	RawBytes     int
}

// DetectImageFormat sniffs magic bytes for supported image formats (png/jpeg/gif).
func DetectImageFormat(header []byte) (string, bool) {
	if len(header) >= 8 &&
		header[0] == 0x89 && header[1] == 0x50 && header[2] == 0x4e && header[3] == 0x47 &&
		header[4] == 0x0d && header[5] == 0x0a && header[6] == 0x1a && header[7] == 0x0a {
		return "png", true
	}
	if len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff {
		return "jpeg", true
	}
	if len(header) >= 6 && (string(header[:6]) == "GIF87a" || string(header[:6]) == "GIF89a") {
		return "gif", true
	}
	return "", false
}

// IsImagePath reports whether path has a supported image file extension.
func IsImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".png", ".jpg", ".jpeg", ".gif":
		return true
	default:
		return false
	}
}

// PrepareImage validates raw image bytes, composites transparency onto white,
// downscales to <=MaxDim, and encodes as JPEG whose base64 stays <=MaxEncodedBase64Bytes.
func PrepareImage(raw []byte) (PreparedImage, error) {
	if len(raw) == 0 {
		return PreparedImage{}, fmt.Errorf("image is empty")
	}
	if len(raw) > MaxRawBytes {
		return PreparedImage{}, fmt.Errorf("image exceeds 5 MiB")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return PreparedImage{}, err
	}
	switch format {
	case "png", "jpeg", "gif":
	default:
		return PreparedImage{}, fmt.Errorf("only PNG, JPEG, and GIF are supported (got %s)", format)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return PreparedImage{}, fmt.Errorf("image exceeds 24 million pixels")
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return PreparedImage{}, err
	}
	w, h := cfg.Width, cfg.Height
	if w > MaxDim || h > MaxDim {
		if w >= h {
			h = h * MaxDim / w
			w = MaxDim
		} else {
			w = w * MaxDim / h
			h = MaxDim
		}
	}
	for {
		if w < 1 {
			w = 1
		}
		if h < 1 {
			h = 1
		}
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		b := src.Bounds()
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				r, g, bb, a := src.At(b.Min.X+x*b.Dx()/w, b.Min.Y+y*b.Dy()/h).RGBA()
				dst.SetRGBA(x, y, color.RGBA{
					R: uint8((r + 65535 - a) >> 8),
					G: uint8((g + 65535 - a) >> 8),
					B: uint8((bb + 65535 - a) >> 8),
					A: 255,
				})
			}
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82}); err != nil {
			return PreparedImage{}, err
		}
		if base64.StdEncoding.EncodedLen(out.Len()) <= MaxEncodedBase64Bytes || (w == 1 && h == 1) {
			jpegBytes := out.Bytes()
			return PreparedImage{
				MIMEType:     "image/jpeg",
				JPEGBytes:    jpegBytes,
				Base64:       base64.StdEncoding.EncodeToString(jpegBytes),
				Width:        w,
				Height:       h,
				SourceFormat: format,
				RawBytes:     len(raw),
			}, nil
		}
		w = w * 3 / 4
		h = h * 3 / 4
	}
}

// PrepareImageFile reads a regular image file (<=5 MiB) and normalizes it.
func PrepareImageFile(path string) (PreparedImage, error) {
	f, err := os.Open(path)
	if err != nil {
		return PreparedImage{}, err
	}
	defer f.Close()
	return PrepareImageReader(f)
}

// PrepareImageReader reads from an open *os.File (verifying regular file <=5 MiB)
// and normalizes it via PrepareImage.
func PrepareImageReader(f *os.File) (PreparedImage, error) {
	st, err := f.Stat()
	if err != nil {
		return PreparedImage{}, err
	}
	if !st.Mode().IsRegular() || st.Size() > MaxRawBytes {
		return PreparedImage{}, fmt.Errorf("image must be a regular file <=5MiB")
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxRawBytes+1))
	if err != nil {
		return PreparedImage{}, err
	}
	return PrepareImage(raw)
}

// ToToolOutputPart converts img into an Eino schema.ToolOutputPart carrying the
// base64 JPEG and optional workspace/display path metadata.
func (img PreparedImage) ToToolOutputPart(path string) schema.ToolOutputPart {
	b64 := img.Base64
	mt := img.MIMEType
	if mt == "" {
		mt = "image/jpeg"
	}
	p := schema.ToolOutputPart{
		Type: schema.ToolPartTypeImage,
		Image: &schema.ToolOutputImage{
			MessagePartCommon: schema.MessagePartCommon{
				Base64Data: &b64,
				MIMEType:   mt,
			},
		},
	}
	if path != "" {
		p.Extra = map[string]any{ExtraKeyPath: path}
	}
	return p
}

// ToMessageInputPart converts img into an Eino schema.MessageInputPart suitable
// for UserInputMultiContent on schema.User or schema.Tool messages.
func (img PreparedImage) ToMessageInputPart(path string) schema.MessageInputPart {
	b64 := img.Base64
	mt := img.MIMEType
	if mt == "" {
		mt = "image/jpeg"
	}
	p := schema.MessageInputPart{
		Type: schema.ChatMessagePartTypeImageURL,
		Image: &schema.MessageInputImage{
			MessagePartCommon: schema.MessagePartCommon{
				Base64Data: &b64,
				MIMEType:   mt,
			},
		},
	}
	if path != "" {
		p.Extra = map[string]any{ExtraKeyPath: path}
	}
	return p
}

// ImagePartPath returns the path metadata attached to a multimodal image part, if any.
func ImagePartPath(p schema.MessageInputPart) string {
	if p.Extra == nil {
		return ""
	}
	s, _ := p.Extra[ExtraKeyPath].(string)
	return strings.TrimSpace(s)
}

// PersistMCPImage saves raw image bytes returned by an MCP tool under outputDir
// (falling back to workDir/cmd-output) so the image is preserved for reports or
// later Read re-inspection. Returns a workDir-relative path when local.
func PersistMCPImage(outputDir, workDir, toolName, mimeType string, raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("empty image payload")
	}
	baseDir := strings.TrimSpace(outputDir)
	if baseDir == "" && strings.TrimSpace(workDir) != "" {
		baseDir = filepath.Join(workDir, "cmd-output")
	}
	if baseDir == "" {
		return "", nil
	}
	imgDir := filepath.Join(baseDir, "mcp-images")
	if err := os.MkdirAll(imgDir, 0o700); err != nil {
		return "", err
	}
	ext := extensionForMIME(mimeType, raw)
	prefix := sanitizeFilenamePrefix(toolName)
	f, err := os.CreateTemp(imgDir, prefix+"-*"+ext)
	if err != nil {
		return "", err
	}
	name := f.Name()
	_, wErr := f.Write(raw)
	cErr := f.Close()
	if wErr != nil {
		_ = os.Remove(name)
		return "", wErr
	}
	if cErr != nil {
		_ = os.Remove(name)
		return "", cErr
	}
	if workDir != "" {
		if rel, err := filepath.Rel(workDir, name); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel), nil
		}
	}
	return name, nil
}

func extensionForMIME(mimeType string, raw []byte) string {
	mt := strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	switch mt {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	}
	if fmtName, ok := DetectImageFormat(raw); ok {
		switch fmtName {
		case "png":
			return ".png"
		case "jpeg":
			return ".jpg"
		case "gif":
			return ".gif"
		}
	}
	return ".bin"
}

func sanitizeFilenamePrefix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "mcp-img"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	if b.Len() == 0 {
		return "mcp-img"
	}
	return b.String()
}
