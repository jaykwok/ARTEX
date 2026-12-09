package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// SearchResult is one web search match returned by WebSearchProbe or the web_search tool.
type SearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// WebSearchProbe runs a single search against the configured backend for
// connectivity testing from the settings page.
func WebSearchProbe(ctx context.Context, ws WebSearchConfig, query string, maxResults int) ([]SearchResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("query is required")
	}
	if maxResults <= 0 {
		maxResults = 3
	}
	backend := strings.ToLower(strings.TrimSpace(ws.Backend))
	if backend == "" {
		backend = "ddgs"
	}
	hc, err := buildProxyTLSHTTPClient(ws.Proxy, ws.CACert, ws.InsecureTLS, 30*time.Second)
	if err != nil {
		return nil, err
	}
	switch backend {
	case "ddgs":
		return searchDDGS(ctx, hc, q, maxResults)
	case "brave-free":
		return searchBrave(ctx, hc, ws.BraveKey, q, maxResults)
	case "tavily":
		return searchTavily(ctx, hc, ws.TavilyKey, q, maxResults)
	case "deepseek":
		text, err := searchDeepSeek(ctx, hc, ws.DeepSeekBaseURL, ws.DeepSeekAPIKey, ws.DeepSeekModel, q)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(text) == "" {
			return nil, nil
		}
		return []SearchResult{{Title: "DeepSeek Search", Snippet: text}}, nil
	default:
		return nil, fmt.Errorf("unsupported web_search backend %q", backend)
	}
}

// NewWebSearchTool creates ARTEX's 4-backend web_search Eino tool
// (ddgs, brave-free, tavily, deepseek).
func NewWebSearchTool(cfg Config) *FuncTool {
	ws := cfg.WebSearch
	sharedHC, sharedErr := buildProxyTLSHTTPClient(ws.Proxy, ws.CACert, ws.InsecureTLS, 30*time.Second)
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":       map[string]any{"type": "string", "description": "Search query string."},
			"max_results": map[string]any{"type": "integer", "description": "Maximum results to return (default 5, max 10)."},
		},
		"required": []any{"query"},
	}
	return NewFuncTool("web_search", "Search the web using the configured search backend (ddgs/brave-free/tavily/deepseek).", schemaMap, true, true,
		func(ctx context.Context, raw string) (string, error) {
			var in struct {
				Query      string `json:"query"`
				MaxResults int    `json:"max_results"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			q := strings.TrimSpace(in.Query)
			if q == "" {
				return "Error: query is required", nil
			}
			n := in.MaxResults
			if n <= 0 {
				n = 5
			}
			if n > 10 {
				n = 10
			}
			backend := strings.ToLower(strings.TrimSpace(ws.Backend))
			if backend == "" {
				backend = "ddgs"
			}
			if sharedErr != nil {
				return fmt.Sprintf("Error building search HTTP client: %v", sharedErr), nil
			}
			hc := sharedHC
			switch backend {
			case "ddgs":
				res, err := searchDDGS(ctx, hc, q, n)
				if err != nil {
					return fmt.Sprintf("Error searching ddgs: %v", err), nil
				}
				return formatSearchResults(res), nil
			case "brave-free":
				res, err := searchBrave(ctx, hc, ws.BraveKey, q, n)
				if err != nil {
					return fmt.Sprintf("Error searching brave: %v", err), nil
				}
				return formatSearchResults(res), nil
			case "tavily":
				res, err := searchTavily(ctx, hc, ws.TavilyKey, q, n)
				if err != nil {
					return fmt.Sprintf("Error searching tavily: %v", err), nil
				}
				return formatSearchResults(res), nil
			case "deepseek":
				text, err := searchDeepSeek(ctx, hc, ws.DeepSeekBaseURL, ws.DeepSeekAPIKey, ws.DeepSeekModel, q)
				if err != nil {
					return fmt.Sprintf("Error searching deepseek: %v", err), nil
				}
				return CaptureOutput(cfg.OutputDir, cfg.WorkingDir, cfg.MaxOutputChars, text), nil
			default:
				return fmt.Sprintf("Error: unsupported web_search backend %q", backend), nil
			}
		})
}

func formatSearchResults(res []SearchResult) string {
	if len(res) == 0 {
		return "(no search results)"
	}
	var sb strings.Builder
	for i, r := range res {
		fmt.Fprintf(&sb, "%d. %s\n   %s\n", i+1, r.Title, r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&sb, "   %s\n", r.Snippet)
		}
	}
	return sb.String()
}

var (
	reDDGLink    = regexp.MustCompile(`(?is)<a[^>]*class="result__a"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	reDDGSnippet = regexp.MustCompile(`(?is)<a[^>]*class="result__snippet"[^>]*>(.*?)</a>|<div[^>]*class="result__snippet"[^>]*>(.*?)</div>`)
	reHTMLTags   = regexp.MustCompile(`<[^>]+>`)
)

func stripTags(s string) string {
	return strings.TrimSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(s, "")))
}

func searchDDGS(ctx context.Context, hc *http.Client, query string, maxResults int) ([]SearchResult, error) {
	form := url.Values{"q": {query}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://html.duckduckgo.com/html/", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; ARTEX/1.0)")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	links := reDDGLink.FindAllStringSubmatch(string(body), maxResults)
	snips := reDDGSnippet.FindAllStringSubmatch(string(body), maxResults)
	out := make([]SearchResult, 0, len(links))
	for i, m := range links {
		href := html.UnescapeString(m[1])
		if u, err := url.Parse(href); err == nil {
			if uddg := u.Query().Get("uddg"); uddg != "" {
				href = uddg
			}
		}
		snip := ""
		if i < len(snips) {
			snip = stripTags(snips[i][1] + snips[i][2])
		}
		out = append(out, SearchResult{
			Title:   stripTags(m[2]),
			URL:     href,
			Snippet: snip,
		})
	}
	return out, nil
}

func searchBrave(ctx context.Context, hc *http.Client, apiKey, query string, maxResults int) ([]SearchResult, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("brave API key is required")
	}
	u := fmt.Sprintf("https://api.search.brave.com/res/v1/web/search?q=%s&count=%d", url.QueryEscape(query), maxResults)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", apiKey)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(parsed.Web.Results))
	for _, r := range parsed.Web.Results {
		out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Description})
	}
	return out, nil
}

func searchTavily(ctx context.Context, hc *http.Client, apiKey, query string, maxResults int) ([]SearchResult, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("tavily API key is required")
	}
	payload, _ := json.Marshal(map[string]any{
		"api_key":     apiKey,
		"query":       query,
		"max_results": maxResults,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return out, nil
}

func searchDeepSeek(ctx context.Context, hc *http.Client, baseURL, apiKey, modelName, query string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || strings.TrimSpace(apiKey) == "" || strings.TrimSpace(modelName) == "" {
		return "", fmt.Errorf("deepseek search requires base_url, api_key, and model")
	}
	endpoint := base + "/v1/messages"
	if strings.HasSuffix(base, "/v1") {
		endpoint = base + "/messages"
	}
	payload, _ := json.Marshal(map[string]any{
		"model":      modelName,
		"max_tokens": 2048,
		"tools": []map[string]any{{
			"type": "web_search_20250305",
			"name": "web_search",
		}},
		"messages": []map[string]any{{
			"role":    "user",
			"content": query,
		}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, b := range parsed.Content {
		if b.Type == "text" && b.Text != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(b.Text)
		}
	}
	if sb.Len() == 0 {
		return "(no search results)", nil
	}
	return sb.String(), nil
}
