// Package tooloutput preserves large remote results with a bounded UTF-8 preview.
package tooloutput

import (
	"context"

	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

// Capture bounds s using the RunContext attached to ctx (or defaults when absent).
func Capture(ctx context.Context, s string) string {
	return CaptureWith(einotools.RunContextFrom(ctx), s)
}

// CaptureWith bounds s to rc.MaxOutputChars (default 30000) and spills the full
// content into rc.OutputDir when configured.
func CaptureWith(rc einotools.RunContext, s string) string {
	return einotools.CaptureOutputWithOptions(einotools.CaptureOptions{
		OutputDir:            rc.OutputDir,
		WorkDir:              rc.WorkingDir,
		MaxChars:             rc.MaxOutputChars,
		FilePattern:          "mcp-*.log",
		IgnoreExistingMarker: true,
	}, s)
}
