package media

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareImageBoundsAndAlpha(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 2400, 1200))
	img.SetNRGBA(0, 0, color.NRGBA{0, 0, 0, 0})
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		t.Fatal(err)
	}
	out, err := PrepareImage(raw.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if out.MIMEType != "image/jpeg" {
		t.Fatalf("mime: want image/jpeg, got %q", out.MIMEType)
	}
	if out.Width != 2048 || out.Height != 1024 {
		t.Fatalf("unexpected dimensions: %dx%d", out.Width, out.Height)
	}
	if len(out.Base64) > MaxEncodedBase64Bytes {
		t.Fatalf("encoded image too large: %d", len(out.Base64))
	}
	dec, _, err := image.Decode(bytes.NewReader(out.JPEGBytes))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := dec.At(0, 0).RGBA()
	if r>>8 < 240 || g>>8 < 240 || b>>8 < 240 {
		t.Fatalf("transparent pixel not composited over white: %d %d %d", r>>8, g>>8, b>>8)
	}
	if _, err := PrepareImage(make([]byte, MaxRawBytes+1)); err == nil {
		t.Fatal("oversized image accepted")
	}
	if _, err := PrepareImage([]byte("not an image")); err == nil {
		t.Fatal("invalid image accepted")
	}
}

func TestPrepareImageGIFAndMagicDetection(t *testing.T) {
	pal := image.NewPaletted(image.Rect(0, 0, 16, 12), color.Palette{color.White, color.Black})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, pal, nil); err != nil {
		t.Fatal(err)
	}
	if kind, ok := DetectImageFormat(buf.Bytes()); !ok || kind != "gif" {
		t.Fatalf("DetectImageFormat(gif) = (%q, %v)", kind, ok)
	}
	out, err := PrepareImage(buf.Bytes())
	if err != nil {
		t.Fatalf("PrepareImage(gif): %v", err)
	}
	if out.SourceFormat != "gif" || out.Width != 16 || out.Height != 12 {
		t.Fatalf("unexpected gif output: %+v", out)
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Base64)
	if err != nil || !bytes.Equal(decoded, out.JPEGBytes) {
		t.Fatalf("base64 mismatch")
	}
}

func TestPersistMCPImageReturnsRelativePath(t *testing.T) {
	work := t.TempDir()
	outDir := filepath.Join(work, "cmd-output")
	var raw bytes.Buffer
	_ = png.Encode(&raw, image.NewRGBA(image.Rect(0, 0, 8, 8)))

	rel, err := PersistMCPImage(outDir, work, "mcp__browser__screenshot", "image/png", raw.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rel, "cmd-output/mcp-images/mcp__browser__screenshot-") || !strings.HasSuffix(rel, ".png") {
		t.Fatalf("unexpected relative path: %q", rel)
	}
	got, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(rel)))
	if err != nil || !bytes.Equal(got, raw.Bytes()) {
		t.Fatalf("persisted image content mismatch: err=%v", err)
	}
}
