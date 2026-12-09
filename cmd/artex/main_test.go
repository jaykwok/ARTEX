package main

import (
	"context"
	"testing"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/selfupdate"
)

func TestShutdownContextPreservesNamedCause(t *testing.T) {
	signalCtx, signalCancel := context.WithCancel(context.Background())
	ctx, shutdown := shutdownContext(signalCtx)
	defer shutdown(nil)
	signalCancel()
	<-ctx.Done()
	if code, _, _, ok := agent.AbortReason(ctx); !ok || code != "shutdown" {
		t.Fatalf("code=%q ok=%v, want shutdown", code, ok)
	}
}

func TestBrowserURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{":8787", "http://127.0.0.1:8787"},
		{"0.0.0.0:9000", "http://127.0.0.1:9000"},
		{"[::]:8787", "http://127.0.0.1:8787"},
		{"127.0.0.1:18787", "http://127.0.0.1:18787"},
		{"[::1]:8787", "http://[::1]:8787"},
		{"localhost:8787", "http://localhost:8787"},
		{"invalid", ""},
	}
	for _, tc := range cases {
		if got := browserURL(tc.in); got != tc.want {
			t.Errorf("browserURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestShouldAutoOpenBrowser(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("ARTEX_NO_OPEN", "")
	if shouldAutoOpenBrowser(false, selfupdate.State{}) {
		t.Fatal("should not open when flag is false")
	}
	if shouldAutoOpenBrowser(true, selfupdate.State{Pending: true}) {
		t.Fatal("should not open on pending self-update restart")
	}
	if shouldAutoOpenBrowser(true, selfupdate.State{RolledBack: true}) {
		t.Fatal("should not open on rollback restart")
	}
	t.Setenv("CI", "true")
	if shouldAutoOpenBrowser(true, selfupdate.State{}) {
		t.Fatal("should not open in CI")
	}
	t.Setenv("CI", "")
	t.Setenv("ARTEX_NO_OPEN", "1")
	if shouldAutoOpenBrowser(true, selfupdate.State{}) {
		t.Fatal("should not open when ARTEX_NO_OPEN=1")
	}
}
