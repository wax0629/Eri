package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultExaMCPEndpoint is the official Exa hosted keyless MCP endpoint (JSON-RPC over HTTP/SSE).
	DefaultExaMCPEndpoint = "https://mcp.exa.ai/mcp"
	// DefaultExaAPIEndpoint is the official Exa authenticated Search REST API endpoint.
	DefaultExaAPIEndpoint = "https://api.exa.ai/search"

	exaMCPToolWebSearch    = "web_search_exa"
	maxExaMCPObjectiveByte = 2048
	maxExaSnippetRunes     = 600
	maxExaErrorTextRunes   = 200
)

type exaSearchProvider struct {
	client   *Client
	endpoint string
	apiKey   string
	forceMCP bool
}

func (p *exaSearchProvider) usesAPIKey() bool {
	return !p.forceMCP && p.apiKey != ""
}

func (p *exaSearchProvider) Name() string {
	if p.usesAPIKey() {
		return string(SearchProviderExa)
	}
	return string(SearchProviderExaMCP)
}

func (p *exaSearchProvider) Search(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	if p.usesAPIKey() {
		return p.searchAPI(ctx, req)
	}
	return p.searchMCP(ctx, req)
}

func (p *exaSearchProvider) searchAPI(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	endpoint := cmp.Or(p.endpoint, DefaultExaAPIEndpoint)
	payload := map[string]any{
		"query":      req.Query,
		"numResults": req.MaxResults,
		"contents": map[string]any{
			"highlights": true,
		},
	}
	if len(req.AllowedDomains) > 0 {
		payload["includeDomains"] = req.AllowedDomains
	}
	if len(req.BlockedDomains) > 0 {
		payload["excludeDomains"] = req.BlockedDomains
	}
	if startDate := recencyToExaStartPublishedDate(req.Recency, p.client.nowTime()); startDate != "" {
		payload["startPublishedDate"] = startDate
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode exa search request: %w", err)
	}
	resp, err := p.client.doSearchRequest(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes), map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"x-api-key":    p.apiKey,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusAccepted {
		return nil, fmt.Errorf("%w: exa API returned unexpected 202 (%w)", ErrSearchUnavailable, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			URL:        resp.FinalURL,
		})
	}
	return parseExaAPISearchResponse(resp.Body)
}

func (p *exaSearchProvider) searchMCP(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	endpoint := cmp.Or(p.endpoint, DefaultExaMCPEndpoint)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": exaMCPToolWebSearch,
			"arguments": map[string]any{
				"query":      applySiteOperators(req.Query, req.AllowedDomains),
				"numResults": req.MaxResults,
				"objective":  buildExaMCPObjective(req),
			},
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode exa mcp search request: %w", err)
	}
	resp, err := p.client.doSearchRequest(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes), map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json, text/event-stream",
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusAccepted {
		return nil, fmt.Errorf("%w: exa mcp endpoint returned 202 (%w)", ErrSearchUnavailable, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			URL:        resp.FinalURL,
		})
	}
	return parseExaMCPResponse(resp.ContentType, resp.Body)
}

func buildExaMCPObjective(req SearchRequest) string {
	var b strings.Builder
	b.WriteString("Find authoritative web pages for: ")
	b.WriteString(req.Query)
	if len(req.AllowedDomains) > 0 {
		b.WriteString(". Restrict to domains: ")
		b.WriteString(strings.Join(req.AllowedDomains, ", "))
	}
	if len(req.BlockedDomains) > 0 {
		b.WriteString(". Exclude domains: ")
		b.WriteString(strings.Join(req.BlockedDomains, ", "))
	}
	if req.Recency != "" {
		b.WriteString(". Prefer results from the past ")
		b.WriteString(req.Recency)
	}
	b.WriteByte('.')
	return truncateUTF8Bytes(b.String(), maxExaMCPObjectiveByte)
}

func recencyToExaStartPublishedDate(recency string, now time.Time) string {
	utc := now.UTC()
	switch recency {
	case "day":
		return utc.AddDate(0, 0, -1).Format(time.RFC3339)
	case "week":
		return utc.AddDate(0, 0, -7).Format(time.RFC3339)
	case "month":
		return utc.AddDate(0, -1, 0).Format(time.RFC3339)
	case "year":
		return utc.AddDate(-1, 0, 0).Format(time.RFC3339)
	default:
		return ""
	}
}

type exaAPIHit struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Link          string   `json:"link"`
	PublishedDate string   `json:"publishedDate"`
	PubDateSnake  string   `json:"published_date"`
	PublishedAt   string   `json:"published_at"`
	Summary       string   `json:"summary"`
	Highlights    []string `json:"highlights"`
	Text          string   `json:"text"`
	Snippet       string   `json:"snippet"`
	Content       string   `json:"content"`
	Description   string   `json:"description"`
	Source        string   `json:"source"`
}

type exaAPIEnvelope struct {
	Results []exaAPIHit `json:"results"`
}

func parseExaAPISearchResponse(body []byte) ([]SearchHit, error) {
	var env exaAPIEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode exa search JSON response: %w", err)
	}
	return convertExaAPIHits(env.Results), nil
}

func parseExaJSONContent(body []byte) ([]SearchHit, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty JSON payload")
	}
	if trimmed[0] == '[' {
		var list []exaAPIHit
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, err
		}
		return convertExaAPIHits(list), nil
	}
	var env exaAPIEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, err
	}
	return convertExaAPIHits(env.Results), nil
}

func convertExaAPIHits(raw []exaAPIHit) []SearchHit {
	hits := make([]SearchHit, 0, len(raw))
	for _, item := range raw {
		hitURL := cmp.Or(strings.TrimSpace(item.URL), strings.TrimSpace(item.Link))
		if hitURL == "" {
			continue
		}
		var snippet string
		if len(item.Highlights) > 0 {
			parts := make([]string, 0, len(item.Highlights))
			for _, h := range item.Highlights {
				if trimmed := strings.TrimSpace(h); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
			snippet = strings.Join(parts, " ... ")
		}
		if snippet == "" {
			snippet = cmp.Or(
				strings.TrimSpace(item.Summary),
				strings.TrimSpace(item.Snippet),
				strings.TrimSpace(item.Content),
				strings.TrimSpace(item.Description),
				strings.TrimSpace(item.Text),
			)
		}
		published := cleanExaMetaValue(cmp.Or(
			item.PublishedDate,
			item.PubDateSnake,
			item.PublishedAt,
		))
		hits = append(hits, SearchHit{
			Title:       strings.TrimSpace(item.Title),
			URL:         hitURL,
			Snippet:     truncateSnippet(snippet, maxExaSnippetRunes),
			Source:      cleanExaMetaValue(item.Source),
			PublishedAt: published,
		})
	}
	return hits
}

type exaMCPJSONRPCResponse struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      any               `json:"id"`
	Result  *exaMCPToolResult `json:"result"`
	Error   *exaMCPRPCError   `json:"error"`
}

type exaMCPRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type exaMCPToolResult struct {
	Content []exaMCPContentBlock `json:"content"`
	IsError bool                 `json:"isError"`
}

type exaMCPContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func parseExaMCPResponse(contentType string, body []byte) ([]SearchHit, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: exa mcp returned empty response", ErrSearchUnavailable)
	}

	mediaType := ""
	if contentType != "" {
		if mt, _, err := mime.ParseMediaType(contentType); err == nil {
			mediaType = strings.ToLower(mt)
		}
	}

	var (
		rpcResp exaMCPJSONRPCResponse
		err     error
	)
	if mediaType == "text/event-stream" || trimmed[0] != '{' {
		rpcResp, err = parseExaMCPSSE(trimmed)
		if err != nil {
			return nil, err
		}
	} else {
		if err := json.Unmarshal(trimmed, &rpcResp); err != nil {
			return nil, fmt.Errorf("decode exa mcp JSON response: %w", err)
		}
	}

	if rpcResp.Error != nil {
		msg := sanitizeShortErrorText(rpcResp.Error.Message)
		if msg == "" {
			msg = "unknown error"
		}
		return nil, fmt.Errorf("%w: exa mcp error (code %d): %s", ErrSearchUnavailable, rpcResp.Error.Code, msg)
	}
	if rpcResp.Result == nil {
		return nil, fmt.Errorf("%w: exa mcp response missing result", ErrSearchUnavailable)
	}
	if rpcResp.Result.IsError {
		var errParts []string
		for _, block := range rpcResp.Result.Content {
			if txt := strings.TrimSpace(block.Text); txt != "" {
				errParts = append(errParts, txt)
			}
		}
		msg := sanitizeShortErrorText(strings.Join(errParts, " "))
		if msg == "" {
			msg = "tool call failed"
		}
		return nil, fmt.Errorf("%w: exa mcp tool error: %s", ErrSearchUnavailable, msg)
	}

	var hits []SearchHit
	for _, block := range rpcResp.Result.Content {
		if block.Type != "" && !strings.EqualFold(block.Type, "text") {
			continue
		}
		text := strings.TrimSpace(block.Text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
			if parsed, jsonErr := parseExaJSONContent([]byte(text)); jsonErr == nil {
				hits = append(hits, parsed...)
				continue
			}
		}
		hits = append(hits, parseExaMCPText(text)...)
	}
	return hits, nil
}

func parseExaMCPSSE(body []byte) (exaMCPJSONRPCResponse, error) {
	payloads := extractSSEDataPayloads(body)
	if len(payloads) == 0 {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: decode exa mcp SSE response: no data events found", ErrSearchUnavailable)
	}

	var lastDecodeErr error
	for _, payload := range payloads {
		var resp exaMCPJSONRPCResponse
		if err := json.Unmarshal([]byte(payload), &resp); err != nil {
			lastDecodeErr = err
			continue
		}
		if resp.Error != nil || resp.Result != nil {
			return resp, nil
		}
	}
	if lastDecodeErr != nil {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("decode exa mcp SSE JSON-RPC payload: %w", lastDecodeErr)
	}
	return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: exa mcp SSE stream contained no JSON-RPC result", ErrSearchUnavailable)
}

func extractSSEDataPayloads(body []byte) []string {
	normalized := strings.ReplaceAll(string(body), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	var (
		payloads []string
		dataBuf  []string
	)
	flush := func() {
		if len(dataBuf) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(dataBuf, "\n"))
		dataBuf = dataBuf[:0]
		if joined != "" && joined != "[DONE]" {
			payloads = append(payloads, joined)
		}
	}

	for _, line := range lines {
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			after = strings.TrimPrefix(after, " ")
			dataBuf = append(dataBuf, after)
		}
	}
	flush()
	return payloads
}

// parseExaMCPText parses structured Exa MCP text blocks (Title/URL/Published/Author/Highlights/Text).
func parseExaMCPText(raw string) []SearchHit {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	type record struct {
		title     string
		url       string
		published string
		source    string
		bodyLines []string
		inBody    bool
		active    bool
	}

	var (
		hits []SearchHit
		cur  record
	)
	flush := func() {
		if !cur.active {
			return
		}
		if trimmedURL := strings.TrimSpace(cur.url); trimmedURL != "" {
			snippet := truncateSnippet(strings.Join(cur.bodyLines, "\n"), maxExaSnippetRunes)
			hits = append(hits, SearchHit{
				Title:       strings.TrimSpace(cur.title),
				URL:         trimmedURL,
				Snippet:     snippet,
				Source:      cleanExaMetaValue(cur.source),
				PublishedAt: cleanExaMetaValue(cur.published),
			})
		}
		cur = record{}
	}

	for i, rawLine := range lines {
		line := strings.TrimSpace(rawLine)

		// Record separator lines (e.g. "---") flush the current record when followed by
		// a new record header (Title:/URL:) or EOF, while preserving Markdown horizontal
		// rules embedded inside a highlight body.
		if isExaRecordSeparator(line) {
			if nextStartsExaRecordOrEOF(lines, i+1) {
				flush()
				continue
			}
		}

		if cur.inBody {
			if val, ok := matchExaField(line, "Title"); ok && lookaheadHasExaURL(lines, i+1, 6) {
				flush()
				cur.active = true
				cur.title = val
				continue
			}
			if val, ok := matchExaField(line, "URL"); ok && isHTTPPrefix(val) && cur.url != "" {
				flush()
				cur.active = true
				cur.url = val
				continue
			}
			if line != "" {
				cur.bodyLines = append(cur.bodyLines, line)
			}
			continue
		}

		if line == "" {
			continue
		}

		switch {
		case hasExaField(line, "Title"):
			val, _ := matchExaField(line, "Title")
			if cur.active && (cur.title != "" || (cur.url != "" && lookaheadHasExaURL(lines, i+1, 6))) {
				flush()
			}
			cur.active = true
			cur.title = val
		case hasExaField(line, "URL"):
			val, _ := matchExaField(line, "URL")
			if cur.active && cur.url != "" {
				flush()
			}
			cur.active = true
			cur.url = val
		case hasExaField(line, "Published Date"):
			val, _ := matchExaField(line, "Published Date")
			cur.active = true
			cur.published = val
		case hasExaField(line, "Published"):
			val, _ := matchExaField(line, "Published")
			cur.active = true
			cur.published = val
		case hasExaField(line, "Date"):
			val, _ := matchExaField(line, "Date")
			cur.active = true
			if cur.published == "" {
				cur.published = val
			}
		case hasExaField(line, "Source"):
			val, _ := matchExaField(line, "Source")
			cur.active = true
			cur.source = val
		case hasExaField(line, "Author"):
			// Author metadata is intentionally skipped so Source falls back to the canonical host.
			cur.active = true
		case hasExaField(line, "Highlights"):
			val, _ := matchExaField(line, "Highlights")
			cur.active = true
			cur.inBody = true
			if val != "" {
				cur.bodyLines = append(cur.bodyLines, val)
			}
		case hasExaField(line, "Text"):
			val, _ := matchExaField(line, "Text")
			cur.active = true
			cur.inBody = true
			if val != "" {
				cur.bodyLines = append(cur.bodyLines, val)
			}
		case hasExaField(line, "Summary"):
			val, _ := matchExaField(line, "Summary")
			cur.active = true
			cur.inBody = true
			if val != "" {
				cur.bodyLines = append(cur.bodyLines, val)
			}
		case hasExaField(line, "Snippet"):
			val, _ := matchExaField(line, "Snippet")
			cur.active = true
			cur.inBody = true
			if val != "" {
				cur.bodyLines = append(cur.bodyLines, val)
			}
		case hasExaField(line, "Content"):
			val, _ := matchExaField(line, "Content")
			cur.active = true
			cur.inBody = true
			if val != "" {
				cur.bodyLines = append(cur.bodyLines, val)
			}
		default:
			if cur.active && cur.url != "" {
				cur.inBody = true
				cur.bodyLines = append(cur.bodyLines, line)
			}
		}
	}
	flush()
	return hits
}

func hasExaField(line, label string) bool {
	_, ok := matchExaField(line, label)
	return ok
}

func matchExaField(line, label string) (string, bool) {
	if len(line) <= len(label) {
		return "", false
	}
	if !strings.EqualFold(line[:len(label)], label) || line[len(label)] != ':' {
		return "", false
	}
	return strings.TrimSpace(line[len(label)+1:]), true
}

func isHTTPPrefix(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func isExaRecordSeparator(line string) bool {
	if len(line) < 3 {
		return false
	}
	ch := line[0]
	if ch != '-' && ch != '=' {
		return false
	}
	for i := 1; i < len(line); i++ {
		if line[i] != ch {
			return false
		}
	}
	return true
}

func nextStartsExaRecordOrEOF(lines []string, start int) bool {
	for i := start; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		return hasExaField(line, "Title") || hasExaField(line, "URL")
	}
	return true
}

func lookaheadHasExaURL(lines []string, start, maxNonEmpty int) bool {
	seen := 0
	for i := start; i < len(lines) && seen < maxNonEmpty; i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if isExaRecordSeparator(line) {
			return false
		}
		seen++
		if val, ok := matchExaField(line, "URL"); ok && isHTTPPrefix(val) {
			return true
		}
	}
	return false
}

func cleanExaMetaValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "", "n/a", "na", "none", "null", "unknown", "-":
		return ""
	default:
		return trimmed
	}
}

func truncateSnippet(raw string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	cut := maxRunes - 3
	// Prefer breaking at the last space within the final 25% window for readability.
	minBreak := cut - cut/4
	for i := cut; i >= minBreak; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	return strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace) + "..."
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func sanitizeShortErrorText(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	return truncateSnippet(cleaned, maxExaErrorTextRunes)
}
