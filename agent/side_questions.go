package agent

import (
	"context"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/internal/einoruntime/runner"
	"github.com/Autumn-27/artex/sidequestion"
)

func attachSideCapture(ctx context.Context, opts *runner.Options) context.Context {
	ri := RunInfoFrom(ctx)
	p := sidequestion.Parent{TaskID: ri.TaskID, ExplorationID: ri.ExplorationID, IntentID: ri.IntentID}
	if strings.HasPrefix(ri.SessionID, "conv-") {
		p.ConversationID, _ = strconv.ParseInt(strings.TrimPrefix(ri.SessionID, "conv-"), 10, 64)
	}
	if p.ConversationID == 0 && (p.TaskID == 0 || p.ExplorationID == 0) {
		return ctx
	}
	ctx, mw := sidequestion.Attach(ctx, p)
	if mw != nil {
		opts.ExtraMiddlewares = append(opts.ExtraMiddlewares, mw)
	}
	return ctx
}
