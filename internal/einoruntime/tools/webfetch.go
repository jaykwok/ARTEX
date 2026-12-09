package tools

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func buildProxyTLSHTTPClient(proxyAddr, caCertPath string, insecureTLS bool, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxyAddr = strings.TrimSpace(proxyAddr)
	if proxyAddr == "" {
		tr.Proxy = nil // Explicit direct connection; do not fall back to env proxy vars.
	} else {
		u, err := url.Parse(proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy %q: %w", proxyAddr, err)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	if caCertPath != "" || insecureTLS {
		tlsCfg := &tls.Config{InsecureSkipVerify: insecureTLS}
		if caCertPath != "" {
			pemBytes, err := os.ReadFile(caCertPath)
			if err != nil {
				return nil, fmt.Errorf("read CA cert %q: %w", caCertPath, err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			pool.AppendCertsFromPEM(pemBytes)
			tlsCfg.RootCAs = pool
		}
		tr.TLSClientConfig = tlsCfg
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// NewWebFetchTool creates ARTEX's MITM-proxy-aware WebFetch Eino tool.
func NewWebFetchTool(cfg Config) *FuncTool {
	// Build the HTTP transport (proxy + CA cert pool) once per tool instance so
	// repeated fetches reuse keep-alive connections and avoid re-reading CA PEMs.
	sharedHC, sharedErr := buildProxyTLSHTTPClient(cfg.WebFetchProxy, cfg.WebFetchCACert, cfg.WebFetchInsecureTLS, 0)
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":        map[string]any{"type": "string", "description": "HTTP(S) URL to fetch."},
			"method":     map[string]any{"type": "string", "description": "HTTP method (default GET)."},
			"headers":    map[string]any{"type": "object", "description": "Optional HTTP headers map."},
			"body":       map[string]any{"type": "string", "description": "Optional request body."},
			"timeout_ms": map[string]any{"type": "integer", "description": "Optional timeout in ms (default 30000)."},
		},
		"required": []any{"url"},
	}
	return NewFuncTool("WebFetch", "Fetch an HTTP(S) URL (routed through the configured recording proxy and CA).", schemaMap, true, true,
		func(ctx context.Context, raw string) (string, error) {
			var in struct {
				URL       string            `json:"url"`
				Method    string            `json:"method"`
				Headers   map[string]string `json:"headers"`
				Body      string            `json:"body"`
				TimeoutMS int               `json:"timeout_ms"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.URL) == "" {
				return "Error: url is required", nil
			}
			method := strings.ToUpper(strings.TrimSpace(in.Method))
			if method == "" {
				method = http.MethodGet
			}
			timeout := 30 * time.Second
			if in.TimeoutMS > 0 {
				timeout = time.Duration(in.TimeoutMS) * time.Millisecond
			}
			if sharedErr != nil {
				return fmt.Sprintf("Error building HTTP client: %v", sharedErr), nil
			}
			reqCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			var bodyReader io.Reader
			if in.Body != "" {
				bodyReader = strings.NewReader(in.Body)
			}
			req, err := http.NewRequestWithContext(reqCtx, method, in.URL, bodyReader)
			if err != nil {
				return fmt.Sprintf("Error building request: %v", err), nil
			}
			for k, v := range in.Headers {
				req.Header.Set(k, v)
			}
			resp, err := sharedHC.Do(req)
			if err != nil {
				return fmt.Sprintf("Error fetching %s: %v", in.URL, err), nil
			}
			defer resp.Body.Close()

			const maxRead = 2 << 20 // 2 MiB
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxRead))
			if err != nil {
				return fmt.Sprintf("Error reading body: %v", err), nil
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "HTTP %s\n", resp.Status)
			for k, vals := range resp.Header {
				fmt.Fprintf(&sb, "%s: %s\n", k, strings.Join(vals, ", "))
			}
			sb.WriteByte('\n')
			sb.Write(body)
			return CaptureOutput(cfg.OutputDir, cfg.WorkingDir, cfg.MaxOutputChars, sb.String()), nil
		})
}
