package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// web_search
type webSearchTool struct{ reg *Registry }

func (t *webSearchTool) Name() string     { return "web_search" }
func (t *webSearchTool) Category() string { return "web" }
func (t *webSearchTool) Description() string {
	return "Search the internet for up-to-date information using SearXNG (or configured search backend) and return titles, URLs, and snippets."
}
func (t *webSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":       map[string]any{"type": "string", "description": "Search query string"},
			"max_results": map[string]any{"type": "integer", "description": "Maximum number of results to return (default 5, max 10)"},
			"language":    map[string]any{"type": "string", "description": "Optional language code (e.g. ru, en, all)"},
			"time_range":  map[string]any{"type": "string", "enum": []string{"day", "week", "month", "year"}, "description": "Optional freshness filter"},
		},
		"required": []string{"query"},
	}
}

type SearchResultItem struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Snippet       string `json:"snippet"`
	PublishedDate string `json:"published_date,omitempty"`
	Engine        string `json:"engine,omitempty"`
}

func (t *webSearchTool) Execute(ctx context.Context, _ RunContext, rawArgs json.RawMessage) (ToolOutput, error) {
	var args struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results"`
		Language   string `json:"language"`
		TimeRange  string `json:"time_range"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return ToolOutput{}, fmt.Errorf("invalid arguments: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return ToolOutput{}, errors.New("query is required")
	}
	if args.MaxResults <= 0 {
		args.MaxResults = 5
	}
	if args.MaxResults > 10 {
		args.MaxResults = 10
	}

	backend, hasBackend := t.reg.getBackend(ctx, "web_search")
	var (
		items  []SearchResultItem
		engine string
		err    error
	)

	if hasBackend && backend.Enabled && strings.TrimSpace(backend.BaseURL) != "" {
		lowURL := strings.ToLower(backend.BaseURL)
		cfgEngine := strings.ToLower(strings.TrimSpace(backend.Extra["engine"]))
		switch {
		case cfgEngine == "tavily" || strings.Contains(lowURL, "tavily.com"):
			engine = "tavily"
			items, err = t.reg.searchTavily(ctx, backend, query, args.MaxResults)
		case cfgEngine == "brave" || strings.Contains(lowURL, "search.brave.com"):
			engine = "brave"
			items, err = t.reg.searchBrave(ctx, backend, query, args.MaxResults)
		default:
			engine = "searxng"
			items, err = t.reg.searchSearXNG(ctx, backend, query, args.MaxResults, args.Language, args.TimeRange)
		}
	} else {
		engine = "duckduckgo"
		items, err = t.reg.searchDuckDuckGoHTML(ctx, query, args.MaxResults)
	}
	if err != nil {
		return ToolOutput{}, err
	}

	var sb strings.Builder
	if len(items) == 0 {
		sb.WriteString("No search results found.")
	} else {
		for i, it := range items {
			sb.WriteString(fmt.Sprintf("%d. %s\n   URL: %s\n", i+1, it.Title, it.URL))
			if it.PublishedDate != "" {
				sb.WriteString(fmt.Sprintf("   Date: %s\n", it.PublishedDate))
			}
			if it.Snippet != "" {
				sb.WriteString(fmt.Sprintf("   %s\n", it.Snippet))
			}
			sb.WriteByte('\n')
		}
	}
	return ToolOutput{
		Text: strings.TrimSpace(sb.String()),
		Data: map[string]any{
			"query":   query,
			"engine":  engine,
			"count":   len(items),
			"results": items,
		},
	}, nil
}

func (r *Registry) searchSearXNG(ctx context.Context, backend BackendConfig, query string, maxResults int, language, timeRange string) ([]SearchResultItem, error) {
	u, err := url.Parse(strings.TrimRight(backend.BaseURL, "/") + "/search")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("format", "json")
	if language != "" {
		q.Set("language", language)
	}
	if timeRange != "" {
		q.Set("time_range", timeRange)
	}
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cli-ai-gateway/1.0")
	if backend.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+backend.APIKey)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("searxng search failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("searxng HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Results []struct {
			Title         string `json:"title"`
			URL           string `json:"url"`
			Content       string `json:"content"`
			PublishedDate string `json:"publishedDate"`
			Engine        string `json:"engine"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse searxng JSON: %w", err)
	}

	items := make([]SearchResultItem, 0, min(maxResults, len(parsed.Results)))
	for _, r := range parsed.Results {
		if len(items) >= maxResults {
			break
		}
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		items = append(items, SearchResultItem{
			Title:         strings.TrimSpace(r.Title),
			URL:           strings.TrimSpace(r.URL),
			Snippet:       truncateRunes(strings.TrimSpace(r.Content), 500),
			PublishedDate: strings.TrimSpace(r.PublishedDate),
			Engine:        strings.TrimSpace(r.Engine),
		})
	}
	return items, nil
}

func (r *Registry) searchTavily(ctx context.Context, backend BackendConfig, query string, maxResults int) ([]SearchResultItem, error) {
	endpoint := strings.TrimRight(backend.BaseURL, "/")
	if !strings.HasSuffix(endpoint, "/search") {
		endpoint += "/search"
	}
	bodyBytes, _ := json.Marshal(map[string]any{
		"api_key":     backend.APIKey,
		"query":       query,
		"max_results": maxResults,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tavily search failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tavily HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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
	items := make([]SearchResultItem, 0, len(parsed.Results))
	for _, it := range parsed.Results {
		items = append(items, SearchResultItem{
			Title:   strings.TrimSpace(it.Title),
			URL:     strings.TrimSpace(it.URL),
			Snippet: truncateRunes(strings.TrimSpace(it.Content), 500),
			Engine:  "tavily",
		})
	}
	return items, nil
}

func (r *Registry) searchBrave(ctx context.Context, backend BackendConfig, query string, maxResults int) ([]SearchResultItem, error) {
	endpoint := strings.TrimRight(backend.BaseURL, "/")
	if !strings.Contains(endpoint, "/web/search") {
		endpoint += "/res/v1/web/search"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", fmt.Sprintf("%d", maxResults))
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if backend.APIKey != "" {
		req.Header.Set("X-Subscription-Token", backend.APIKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("brave search failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("brave HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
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
	items := make([]SearchResultItem, 0, len(parsed.Web.Results))
	for _, it := range parsed.Web.Results {
		items = append(items, SearchResultItem{
			Title:   strings.TrimSpace(it.Title),
			URL:     strings.TrimSpace(it.URL),
			Snippet: truncateRunes(strings.TrimSpace(it.Description), 500),
			Engine:  "brave",
		})
	}
	return items, nil
}

var (
	reDDGResult = regexp.MustCompile(`(?is)<a[^>]*class="result__a"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	reDDGSnip   = regexp.MustCompile(`(?is)<a[^>]*class="result__snippet"[^>]*>(.*?)</a>`)
)

func (r *Registry) searchDuckDuckGoHTML(ctx context.Context, query string, maxResults int) ([]SearchResultItem, error) {
	u := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(query)
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; cli-ai-gateway/1.0)")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("duckduckgo fallback search failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("duckduckgo returned HTTP %d", resp.StatusCode)
	}
	body := string(raw)
	links := reDDGResult.FindAllStringSubmatch(body, maxResults)
	snips := reDDGSnip.FindAllStringSubmatch(body, maxResults)

	items := make([]SearchResultItem, 0, len(links))
	for i, m := range links {
		rawHref := html.UnescapeString(m[1])
		if parsed, err := url.Parse(rawHref); err == nil {
			if uddg := parsed.Query().Get("uddg"); uddg != "" {
				rawHref = uddg
			}
		}
		snip := ""
		if i < len(snips) {
			snip = cleanHTMLText(snips[i][1])
		}
		items = append(items, SearchResultItem{
			Title:   cleanHTMLText(m[2]),
			URL:     rawHref,
			Snippet: truncateRunes(snip, 400),
			Engine:  "duckduckgo",
		})
	}
	return items, nil
}

// web_fetch
type webFetchTool struct{ reg *Registry }

func (t *webFetchTool) Name() string     { return "web_fetch" }
func (t *webFetchTool) Category() string { return "web" }
func (t *webFetchTool) Description() string {
	return "Fetch a public HTTP/HTTPS web page and extract its readable text content (blocks private/local network addresses)."
}
func (t *webFetchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":       map[string]any{"type": "string", "description": "Public http:// or https:// URL to fetch"},
			"max_chars": map[string]any{"type": "integer", "description": "Maximum characters to return (default 12000, max 40000)"},
		},
		"required": []string{"url"},
	}
}

func (t *webFetchTool) Execute(ctx context.Context, _ RunContext, rawArgs json.RawMessage) (ToolOutput, error) {
	var args struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return ToolOutput{}, fmt.Errorf("invalid arguments: %w", err)
	}
	rawURL := strings.TrimSpace(args.URL)
	if rawURL == "" {
		return ToolOutput{}, errors.New("url is required")
	}
	if args.MaxChars <= 0 {
		args.MaxChars = 12000
	}
	if args.MaxChars > 40000 {
		args.MaxChars = 40000
	}

	if err := validatePublicURLSchemeAndHost(rawURL); err != nil {
		return ToolOutput{}, err
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	safeTransport := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, splitErr
			}
			ip, checkErr := resolveAndValidatePublicIP(dctx, host)
			if checkErr != nil {
				return nil, checkErr
			}
			return dialer.DialContext(dctx, network, net.JoinHostPort(ip.String(), port))
		},
	}
	defer safeTransport.CloseIdleConnections()

	fetchClient := &http.Client{
		Timeout:   15 * time.Second,
		Transport: safeTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return validatePublicURLSchemeAndHost(req.URL.String())
		},
	}

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return ToolOutput{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; cli-ai-gateway/1.0)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9,*/*;q=0.5")

	resp, err := fetchClient.Do(req)
	if err != nil {
		return ToolOutput{}, fmt.Errorf("web_fetch failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return ToolOutput{}, fmt.Errorf("web_fetch HTTP %d for %s", resp.StatusCode, rawURL)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return ToolOutput{}, err
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var text string
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		text = cleanHTMLText(string(raw))
	} else {
		text = strings.TrimSpace(string(raw))
	}
	truncated := false
	if len([]rune(text)) > args.MaxChars {
		text = truncateRunes(text, args.MaxChars)
		truncated = true
	}

	return ToolOutput{
		Text: text,
		Data: map[string]any{
			"url":          resp.Request.URL.String(),
			"status":       resp.StatusCode,
			"content_type": ct,
			"chars":        len([]rune(text)),
			"truncated":    truncated,
		},
	}, nil
}

var cgnatCIDR = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

func validatePublicURLSchemeAndHost(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported url scheme %q (only http/https allowed)", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return errors.New("url hostname is required")
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".local") || strings.HasSuffix(lowerHost, ".internal") {
		return fmt.Errorf("access to local hostname %q is blocked", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("access to private/internal IP %s is blocked", ip.String())
		}
	}
	return nil
}

func resolveAndValidatePublicIP(ctx context.Context, host string) (net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return nil, fmt.Errorf("access to private/internal IP %s is blocked", ip.String())
		}
		return ip, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("host %q resolved to no IPs", host)
	}
	for _, ipAddr := range ips {
		if isBlockedIP(ipAddr.IP) {
			return nil, fmt.Errorf("access to private/internal IP %s (%s) is blocked", ipAddr.IP.String(), host)
		}
	}
	return ips[0].IP, nil
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if cgnatCIDR != nil && cgnatCIDR.Contains(ip) {
		return true
	}
	return false
}

var (
	reStripBlocks = regexp.MustCompile(`(?is)<(script|style|noscript|svg|head)[^>]*>.*?</(script|style|noscript|svg|head)>`)
	reHTMLTag     = regexp.MustCompile(`(?s)<[^>]+>`)
	reMultiSpace  = regexp.MustCompile(`[ \t\r]+`)
	reMultiNL     = regexp.MustCompile(`\n{3,}`)
)

func cleanHTMLText(s string) string {
	s = reStripBlocks.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "</p>", "\n")
	s = strings.ReplaceAll(s, "</div>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "</li>", "\n")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	var cleaned []string
	for _, ln := range lines {
		ln = strings.TrimSpace(reMultiSpace.ReplaceAllString(ln, " "))
		if ln != "" {
			cleaned = append(cleaned, ln)
		}
	}
	out := strings.Join(cleaned, "\n")
	out = reMultiNL.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

func truncateRunes(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + "…"
}
