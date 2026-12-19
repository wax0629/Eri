package web

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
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

	exaMCPToolWebSearch  = "web_search_exa"
	exaMCPRequestID      = 1
	maxExaSnippetRunes   = 600
	maxExaErrorTextRunes = 200
)

type exaSearchProvider struct {
	transport searchTransport
	endpoint  string
	apiKey    string
	forceMCP  bool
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
	if startDate := recencyToExaStartPublishedDate(req.Recency, p.transport.client.nowTime()); startDate != "" {
		payload["startPublishedDate"] = startDate
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode exa search request: %w", err)
	}
	resp, err := p.transport.doRequest(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes), map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"x-api-key":    p.apiKey,
	})
	if err != nil {
		return nil, err
	}
	return parseExaAPISearchResponse(resp.Body)
}

func (p *exaSearchProvider) searchMCP(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	endpoint := cmp.Or(p.endpoint, DefaultExaMCPEndpoint)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      exaMCPRequestID,
		"method":  "tools/call",
		"params": map[string]any{
			"name": exaMCPToolWebSearch,
			"arguments": map[string]any{
				"query":      applySiteOperators(req.Query, req.AllowedDomains),
				"numResults": req.MaxResults,
			},
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode exa mcp search request: %w", err)
	}
	opened, err := p.transport.openStream(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes), map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json, text/event-stream",
	})
	if err != nil {
		return nil, err
	}
	defer opened.Close()

	mediaType := ""
	if opened.ContentType != "" {
		if mt, _, parseErr := mime.ParseMediaType(opened.ContentType); parseErr == nil {
			mediaType = strings.ToLower(mt)
		}
	}

	maxBytes := p.transport.client.maxBodyBytes
	var rpcResp exaMCPJSONRPCResponse
	if mediaType == "text/event-stream" {
		rpcResp, err = readExaMCPSSEStream(ctx, opened.ReqCtx, opened.Resp.Body, maxBytes, exaMCPRequestID)
		if err != nil {
			return nil, err
		}
	} else {
		body, readErr := io.ReadAll(io.LimitReader(opened.Resp.Body, maxBytes+1))
		if readErr != nil {
			return nil, classifyTransportError(ctx, opened.ReqCtx, readErr)
		}
		if int64(len(body)) > maxBytes {
			return nil, fmt.Errorf("%w: response body exceeds limit %d bytes", ErrBodyTooLarge, maxBytes)
		}
		rpcResp, err = parseExaMCPBody(body, exaMCPRequestID)
		if err != nil {
			return nil, err
		}
	}
	return extractExaMCPHits(rpcResp)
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
	Results []exaAPIHit     `json:"results"`
	Error   json.RawMessage `json:"error"`
}

func parseExaAPISearchResponse(body []byte) ([]SearchHit, error) {
	var env exaAPIEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: decode exa search JSON response: %w", errUpstreamDecode, err)
	}
	if errVal := bytes.TrimSpace(env.Error); len(errVal) > 0 && !bytes.Equal(errVal, []byte("null")) {
		return nil, fmt.Errorf("%w: exa API error response: %s", ErrSearchUnavailable, sanitizeShortErrorText(string(errVal)))
	}
	if env.Results == nil {
		return nil, fmt.Errorf("%w: exa search JSON response missing results field", errUpstreamDecode)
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
	if env.Results == nil {
		return nil, fmt.Errorf("JSON object missing results field")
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
	ID      json.RawMessage   `json:"id"`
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

func jsonRPCIDEquals(raw json.RawMessage, want int64) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] == '"' {
		return false
	}
	got, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return false
	}
	return got == want
}

func isNullJSONRPCError(resp exaMCPJSONRPCResponse) bool {
	return resp.Error != nil && resp.Result == nil && bytes.Equal(bytes.TrimSpace(resp.ID), []byte("null"))
}

func isMatchingExaMCPResponse(resp exaMCPJSONRPCResponse, expectedID int64) bool {
	if resp.JSONRPC != "2.0" {
		return false
	}
	if jsonRPCIDEquals(resp.ID, expectedID) {
		return resp.Result != nil || resp.Error != nil
	}
	// Per JSON-RPC 2.0 §5, an error response may carry an explicit "id": null.
	// Notifications (missing id and Error == nil) remain ignored.
	return isNullJSONRPCError(resp)
}

func parseExaMCPBody(body []byte, expectedID int64) (exaMCPJSONRPCResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: exa mcp returned empty response", ErrSearchUnavailable)
	}
	if trimmed[0] != '{' {
		return readExaMCPSSEStream(context.Background(), context.Background(), bytes.NewReader(trimmed), int64(len(trimmed)), expectedID)
	}
	var rpcResp exaMCPJSONRPCResponse
	if err := json.Unmarshal(trimmed, &rpcResp); err != nil {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: decode exa mcp JSON response: %w", errUpstreamDecode, err)
	}
	if rpcResp.JSONRPC != "2.0" {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: exa mcp JSON-RPC version %q is not 2.0", errUpstreamDecode, rpcResp.JSONRPC)
	}
	if !jsonRPCIDEquals(rpcResp.ID, expectedID) && !isNullJSONRPCError(rpcResp) {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: exa mcp JSON-RPC response id mismatch", errUpstreamDecode)
	}
	return rpcResp, nil
}

// readExaMCPSSEStream incrementally reads SSE events up to maxBodyBytes and returns as soon as
// a JSON-RPC 2.0 response matching expectedID arrives, without waiting for EOF on kept-alive streams.
func readExaMCPSSEStream(callerCtx, reqCtx context.Context, body io.Reader, maxBodyBytes int64, expectedID int64) (exaMCPJSONRPCResponse, error) {
	limited := io.LimitReader(body, maxBodyBytes+1)
	br := bufio.NewReader(limited)

	var (
		totalBytes    int64
		dataLines     []string
		sawAnyPayload bool
		lastDecodeErr error
	)

	tryDispatch := func() (exaMCPJSONRPCResponse, bool) {
		if len(dataLines) == 0 {
			return exaMCPJSONRPCResponse{}, false
		}
		joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if joined == "" || joined == "[DONE]" {
			return exaMCPJSONRPCResponse{}, false
		}
		sawAnyPayload = true
		var resp exaMCPJSONRPCResponse
		if err := json.Unmarshal([]byte(joined), &resp); err != nil {
			lastDecodeErr = err
			return exaMCPJSONRPCResponse{}, false
		}
		if isMatchingExaMCPResponse(resp, expectedID) {
			return resp, true
		}
		return exaMCPJSONRPCResponse{}, false
	}

	for {
		line, readErr := br.ReadString('\n')
		totalBytes += int64(len(line))
		if totalBytes > maxBodyBytes {
			return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: response body exceeds limit %d bytes", ErrBodyTooLarge, maxBodyBytes)
		}

		if len(line) > 0 {
			trimmedLine := strings.TrimRight(line, "\r\n")
			if trimmedLine == "" {
				if matched, ok := tryDispatch(); ok {
					return matched, nil
				}
			} else if !strings.HasPrefix(trimmedLine, ":") {
				if after, ok := strings.CutPrefix(trimmedLine, "data:"); ok {
					after = strings.TrimPrefix(after, " ")
					dataLines = append(dataLines, after)
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if matched, ok := tryDispatch(); ok {
					return matched, nil
				}
				break
			}
			return exaMCPJSONRPCResponse{}, classifyTransportError(callerCtx, reqCtx, readErr)
		}
	}

	if !sawAnyPayload {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: decode exa mcp SSE response: no data events found", errUpstreamDecode)
	}
	if lastDecodeErr != nil {
		return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: decode exa mcp SSE JSON-RPC payload: %w", errUpstreamDecode, lastDecodeErr)
	}
	return exaMCPJSONRPCResponse{}, fmt.Errorf("%w: exa mcp SSE stream contained no matching JSON-RPC 2.0 response", errUpstreamDecode)
}

func extractExaMCPHits(rpcResp exaMCPJSONRPCResponse) ([]SearchHit, error) {
	if rpcResp.Error != nil {
		msg := sanitizeShortErrorText(rpcResp.Error.Message)
		if msg == "" {
			msg = "unknown error"
		}
		return nil, fmt.Errorf("%w: exa mcp error (code %d): %s", ErrSearchUnavailable, rpcResp.Error.Code, msg)
	}
	if rpcResp.Result == nil {
		return nil, fmt.Errorf("%w: exa mcp response missing result", errUpstreamDecode)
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
	if rpcResp.Result.Content == nil {
		return nil, fmt.Errorf("%w: exa mcp result missing content field", errUpstreamDecode)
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
		hits      []SearchHit
		cur       record
		prevBlank bool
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
		if line == "" {
			prevBlank = true
			continue
		}

		// Record separator lines (e.g. "---") flush the current record when followed by
		// a new record header (Title:/URL:) or EOF, while preserving Markdown horizontal
		// rules embedded inside a highlight body.
		if isExaRecordSeparator(line) {
			if nextStartsExaRecordOrEOF(lines, i+1) {
				flush()
				prevBlank = false
				continue
			}
		}

		if cur.inBody {
			// Inside highlight/text body, only split into a new record when preceded by a blank
			// line and introducing a complete header block (Title: followed closely by URL:, or
			// URL: immediately followed by Title:). Standalone "URL: ..." lines inside prose
			// remain part of the current page's snippet so they cannot spoof source attribution.
			if prevBlank {
				if val, ok := matchExaField(line, "Title"); ok && lookaheadHasExaURL(lines, i+1, 4) {
					flush()
					cur.active = true
					cur.title = val
					prevBlank = false
					continue
				}
				if val, ok := matchExaField(line, "URL"); ok && isHTTPPrefix(val) && nextImmediateLineIsExaField(lines, i+1, "Title") {
					flush()
					cur.active = true
					cur.url = val
					prevBlank = false
					continue
				}
			}
			cur.bodyLines = append(cur.bodyLines, line)
			prevBlank = false
			continue
		}

		prevBlank = false
		switch {
		case hasExaField(line, "Title"):
			val, _ := matchExaField(line, "Title")
			if cur.active && (cur.title != "" || (cur.url != "" && lookaheadHasExaURL(lines, i+1, 4))) {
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

func isExaBodyField(line string) bool {
	return hasExaField(line, "Highlights") ||
		hasExaField(line, "Text") ||
		hasExaField(line, "Summary") ||
		hasExaField(line, "Snippet") ||
		hasExaField(line, "Content")
}

func nextStartsExaRecordOrEOF(lines []string, start int) bool {
	for i := start; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if hasExaField(line, "Title") {
			return lookaheadHasExaURL(lines, i+1, 4)
		}
		if val, ok := matchExaField(line, "URL"); ok && isHTTPPrefix(val) {
			return nextImmediateLineIsExaField(lines, i+1, "Title")
		}
		return false
	}
	return true
}

func nextImmediateLineIsExaField(lines []string, start int, label string) bool {
	if start < 0 || start >= len(lines) {
		return false
	}
	line := strings.TrimSpace(lines[start])
	if line == "" || isExaRecordSeparator(line) {
		return false
	}
	return hasExaField(line, label)
}

func lookaheadHasExaURL(lines []string, start, maxNonEmpty int) bool {
	seen := 0
	for i := start; i < len(lines) && seen < maxNonEmpty; i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || isExaRecordSeparator(line) || isExaBodyField(line) || hasExaField(line, "Title") {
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

func sanitizeShortErrorText(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	return truncateSnippet(cleaned, maxExaErrorTextRunes)
}
