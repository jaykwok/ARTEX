package main

import (
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/jaykwok/artex/selfupdate"
)

// browserURL converts a listen address (e.g. ":8787", "0.0.0.0:8787", "[::]:8787")
// into a local loopback HTTP URL suitable for opening in a desktop browser.
func browserURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		return ""
	}
	switch strings.TrimSpace(host) {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// shouldAutoOpenBrowser decides whether this startup should launch the default
// desktop browser. Skips explicit opt-out (-open=false / ARTEX_NO_OPEN=1), CI,
// self-update/rollback restarts (where the page already reloads itself), and
// headless Linux sessions without a display server.
func shouldAutoOpenBrowser(openFlag bool, upState selfupdate.State) bool {
	if !openFlag {
		return false
	}
	if upState.Pending || upState.RolledBack {
		return false
	}
	if os.Getenv("CI") != "" || os.Getenv("ARTEX_NO_OPEN") == "1" {
		return false
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	return true
}

// openBrowser launches url in the OS default browser without blocking.
func openBrowser(url string) {
	if url == "" {
		return
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("[ui] 自动打开浏览器失败（请手动访问 %s）: %v", url, err)
		return
	}
	go func() { _ = cmd.Wait() }()
}
