package mcpframework

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type progressKey struct{}

type progress struct {
	session  *mcp.ServerSession
	token    any
	interval time.Duration
}

func withProgress(ctx context.Context, req *mcp.CallToolRequest, interval time.Duration) context.Context {
	if token := req.Params.GetProgressToken(); token != nil {
		return context.WithValue(ctx, progressKey{}, &progress{session: req.Session, token: token, interval: interval})
	}
	return ctx
}

func progressFrom(ctx context.Context) *progress {
	p, _ := ctx.Value(progressKey{}).(*progress)
	return p
}

// KeepAlive sends a progress notification with message every Options.ProgressInterval until stop is called, if the
// client sent a progress token with the call. Tool handlers use it while they wait for something slow.
func KeepAlive(ctx context.Context, message string) (stop func()) {
	p := progressFrom(ctx)
	if p == nil {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()
		for n := 1; ; n++ {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = p.session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: p.token, Progress: float64(n), Message: message})
			}
		}
	}()
	// waiting for the goroutine keeps it from writing a notification after the result
	return func() {
		close(done)
		<-finished
	}
}
