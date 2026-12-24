package db

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrowserMCPSeedAndStealthCDPv070Migration(t *testing.T) {
	t.Run("fresh database seeds stealthcdp 0.7.0 extensions", func(t *testing.T) {
		d, err := Open(filepath.Join(t.TempDir(), "fresh.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		var rawArgs string
		if err := d.QueryRow(`SELECT args FROM mcp_servers WHERE name = 'browser'`).Scan(&rawArgs); err != nil {
			t.Fatal(err)
		}
		var args []string
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--extensions "+defaultBrowserMCPExtensions) {
			t.Fatalf("expected seeded --extensions flag, got %q", joined)
		}
	})

	t.Run("migrates legacy 0.2.x seed and purges obsolete cached tool names", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "legacy.sqlite")
		d, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := d.QueryRow(`SELECT id FROM mcp_servers WHERE name = 'browser'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		// Simulate a pre-0.7.0 database with proxy already attached and 0.2.5 tools cached.
		if _, err := d.Exec(`UPDATE mcp_servers SET args=$1 WHERE id=$2`,
			`["-y","stealthcdp","--headless","--preset","agent","--proxy","http://127.0.0.1:8788"]`, id); err != nil {
			t.Fatal(err)
		}
		if err := d.SaveMCPTools(id, []MCPTool{
			{Name: "browser_navigate", Description: "old"},
			{Name: "browser_observe", Description: "removed in 0.3.1"},
			{Name: "browser_devtools", Description: "removed in 0.3.1"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`DELETE FROM settings WHERE key = 'browser_mcp_stealthcdp_v070_v1'`); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}

		// Re-open triggers the one-time 0.7.0 migration.
		d2, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer d2.Close()

		var rawArgs string
		if err := d2.QueryRow(`SELECT args FROM mcp_servers WHERE id = $1`, id).Scan(&rawArgs); err != nil {
			t.Fatal(err)
		}
		var args []string
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--proxy http://127.0.0.1:8788") {
			t.Fatalf("migration lost existing --proxy flag: %q", joined)
		}
		if !strings.Contains(joined, "--extensions "+defaultBrowserMCPExtensions) {
			t.Fatalf("migration did not append --extensions: %q", joined)
		}
		tools, err := d2.MCPToolNames(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 0 {
			t.Fatalf("expected obsolete 0.2.x mcp_tools_cache cleared, got %v", tools)
		}
	})

	t.Run("preserves custom extensions, read-only mode, and non-stealthcdp servers", func(t *testing.T) {
		cases := []struct {
			name string
			args string
		}{
			{name: "custom_extensions", args: `["-y","stealthcdp","--headless","--extensions","none"]`},
			{name: "read_only", args: `["-y","stealthcdp","--headless","--read-only"]`},
			{name: "legacy_playwright", args: `["-y","@playwright/mcp@latest","--headless"]`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := filepath.Join(t.TempDir(), tc.name+".sqlite")
				d, err := Open(p)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := d.Exec(`UPDATE mcp_servers SET args=$1 WHERE name='browser'`, tc.args); err != nil {
					t.Fatal(err)
				}
				if _, err := d.Exec(`DELETE FROM settings WHERE key = 'browser_mcp_stealthcdp_v070_v1'`); err != nil {
					t.Fatal(err)
				}
				_ = d.Close()

				d2, err := Open(p)
				if err != nil {
					t.Fatal(err)
				}
				defer d2.Close()

				var got string
				if err := d2.QueryRow(`SELECT args FROM mcp_servers WHERE name='browser'`).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != tc.args {
					t.Fatalf("custom browser args mutated: got %s, want %s", got, tc.args)
				}
			})
		}
	})
}
