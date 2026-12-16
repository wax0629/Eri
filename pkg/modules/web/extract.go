package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

type contentKind int

const (
	contentKindUnsupported contentKind = iota
	contentKindHTML
	contentKindJSON
	contentKindText
)

const (
	binarySniffLimit   = 8192
	maxJSONIndentBytes = 512 << 10
)

type extractedDocument struct {
	Title       string
	ContentType string
	Body        string
}

func classifyMediaType(headerVal string) (mediaType, charset string, kind contentKind, hasHeader bool) {
	trimmed := strings.TrimSpace(headerVal)
	if trimmed == "" {
		return "", "", contentKindUnsupported, false
	}
	mt, params, err := mime.ParseMediaType(trimmed)
	if err != nil {
		// Fallback to the portion before ';' when servers send malformed parameters.
		base, _, _ := strings.Cut(trimmed, ";")
		mt = strings.ToLower(strings.TrimSpace(base))
	} else {
		mt = strings.ToLower(strings.TrimSpace(mt))
		charset = strings.ToLower(strings.TrimSpace(params["charset"]))
	}
	return mt, charset, mediaTypeToKind(mt), mt != ""
}

func mediaTypeToKind(mt string) contentKind {
	switch mt {
	case "text/html", "application/xhtml+xml":
		return contentKindHTML
	case "application/json":
		return contentKindJSON
	case "text/plain", "text/markdown", "text/x-markdown", "text/csv", "text/tab-separated-values", "text/xml", "application/xml":
		return contentKindText
	}
	if strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "audio/") || strings.HasPrefix(mt, "video/") || strings.HasPrefix(mt, "font/") {
		return contentKindUnsupported
	}
	if strings.HasPrefix(mt, "application/") {
		if strings.HasSuffix(mt, "+json") {
			return contentKindJSON
		}
		if strings.HasSuffix(mt, "+xml") {
			return contentKindText
		}
		return contentKindUnsupported
	}
	return contentKindUnsupported
}

func extractDocument(headerContentType, baseURLStr string, rawBody []byte) (extractedDocument, error) {
	mt, charset, kind, hasHeader := classifyMediaType(headerContentType)
	if !hasHeader {
		sniffed := http.DetectContentType(rawBody)
		mt, charset, kind, _ = classifyMediaType(sniffed)
	}
	if kind == contentKindUnsupported {
		return extractedDocument{}, fmt.Errorf("%w: %q", ErrUnsupportedContentType, mt)
	}
	if containsBinaryNull(rawBody) {
		return extractedDocument{}, fmt.Errorf("%w: binary payload detected in %q response", ErrUnsupportedContentType, mt)
	}

	text := decodeTextBytes(rawBody, charset)
	switch kind {
	case contentKindHTML:
		title, body := extractHTML(text, baseURLStr)
		return extractedDocument{
			Title:       title,
			ContentType: mt,
			Body:        body,
		}, nil
	case contentKindJSON:
		return extractedDocument{
			ContentType: mt,
			Body:        formatJSONBody(text),
		}, nil
	default:
		return extractedDocument{
			ContentType: mt,
			Body:        normalizePlainText(text),
		}, nil
	}
}

func containsBinaryNull(b []byte) bool {
	sample := b
	if len(sample) > binarySniffLimit {
		sample = sample[:binarySniffLimit]
	}
	return bytes.IndexByte(sample, 0) >= 0
}

func decodeTextBytes(b []byte, charset string) string {
	// Strip UTF-8 BOM if present.
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	switch charset {
	case "iso-8859-1", "latin1", "latin-1", "windows-1252":
		var sb strings.Builder
		sb.Grow(len(b))
		for _, c := range b {
			sb.WriteRune(rune(c))
		}
		return sb.String()
	default:
		if utf8.Valid(b) {
			return string(b)
		}
		return strings.ToValidUTF8(string(b), "\uFFFD")
	}
}

func formatJSONBody(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= maxJSONIndentBytes && json.Valid([]byte(trimmed)) {
		var out bytes.Buffer
		if err := json.Indent(&out, []byte(trimmed), "", "  "); err == nil {
			return out.String()
		}
	}
	return normalizePlainText(trimmed)
}

func normalizePlainText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.Trim(text, "\n")
}

// --- Pure Go stdlib HTML tokenizer & main-content extractor ---

type htmlTokenKind int

const (
	htmlTokEOF htmlTokenKind = iota
	htmlTokText
	htmlTokStartTag
	htmlTokEndTag
)

type htmlToken struct {
	kind        htmlTokenKind
	tag         string
	rawAttrs    string
	text        string
	selfClosing bool
}

type htmlScanner struct {
	src string
	pos int
}

func newHTMLScanner(src string) *htmlScanner {
	return &htmlScanner{src: src}
}

func (s *htmlScanner) next() htmlToken {
	for s.pos < len(s.src) {
		if s.src[s.pos] != '<' {
			start := s.pos
			idx := strings.IndexByte(s.src[s.pos:], '<')
			if idx < 0 {
				s.pos = len(s.src)
			} else {
				s.pos += idx
			}
			return htmlToken{kind: htmlTokText, text: s.src[start:s.pos]}
		}

		// Handle HTML comments, CDATA, DOCTYPE, and processing instructions.
		if strings.HasPrefix(s.src[s.pos:], "<!--") {
			end := strings.Index(s.src[s.pos+4:], "-->")
			if end < 0 {
				s.pos = len(s.src)
			} else {
				s.pos += 4 + end + 3
			}
			continue
		}
		if strings.HasPrefix(s.src[s.pos:], "<![CDATA[") {
			start := s.pos + 9
			end := strings.Index(s.src[start:], "]]>")
			if end < 0 {
				s.pos = len(s.src)
				return htmlToken{kind: htmlTokText, text: s.src[start:]}
			}
			s.pos = start + end + 3
			return htmlToken{kind: htmlTokText, text: s.src[start : start+end]}
		}
		if s.pos+1 < len(s.src) && (s.src[s.pos+1] == '!' || s.src[s.pos+1] == '?') {
			end := strings.IndexByte(s.src[s.pos+2:], '>')
			if end < 0 {
				s.pos = len(s.src)
			} else {
				s.pos += 2 + end + 1
			}
			continue
		}

		// End tag: </tag ...>
		if s.pos+2 < len(s.src) && s.src[s.pos+1] == '/' && isASCIILetter(s.src[s.pos+2]) {
			nameStart := s.pos + 2
			i := nameStart
			for i < len(s.src) && isTagNameChar(s.src[i]) {
				i++
			}
			tagName := strings.ToLower(s.src[nameStart:i])
			end := strings.IndexByte(s.src[i:], '>')
			if end < 0 {
				s.pos = len(s.src)
			} else {
				s.pos = i + end + 1
			}
			return htmlToken{kind: htmlTokEndTag, tag: tagName}
		}

		// Start tag: <tag ...>
		if s.pos+1 < len(s.src) && isASCIILetter(s.src[s.pos+1]) {
			nameStart := s.pos + 1
			i := nameStart
			for i < len(s.src) && isTagNameChar(s.src[i]) {
				i++
			}
			tagName := strings.ToLower(s.src[nameStart:i])
			attrStart := i
			tagEnd := findTagClose(s.src, i)
			if tagEnd < 0 {
				s.pos = len(s.src)
				return htmlToken{kind: htmlTokText, text: s.src[nameStart-1:]}
			}
			rawAttrs := strings.TrimSpace(s.src[attrStart:tagEnd])
			selfClosing := isVoidTag(tagName)
			if hasSelfClosingSlash(rawAttrs) {
				selfClosing = true
				rawAttrs = strings.TrimSpace(rawAttrs[:len(rawAttrs)-1])
			}
			s.pos = tagEnd + 1
			return htmlToken{
				kind:        htmlTokStartTag,
				tag:         tagName,
				rawAttrs:    rawAttrs,
				selfClosing: selfClosing,
			}
		}

		// Bare '<' that does not start a valid tag (e.g., "a < b").
		s.pos++
		return htmlToken{kind: htmlTokText, text: "<"}
	}
	return htmlToken{kind: htmlTokEOF}
}

// skipRawTextElement advances past raw-text tags like <script> and <style> until the
// matching closing tag, ignoring '<' characters inside JavaScript or CSS source.
func (s *htmlScanner) skipRawTextElement(tag string) {
	needle := "</" + tag
	for s.pos < len(s.src) {
		idx := indexFold(s.src[s.pos:], needle)
		if idx < 0 {
			s.pos = len(s.src)
			return
		}
		after := s.pos + idx + len(needle)
		if after >= len(s.src) {
			s.pos = len(s.src)
			return
		}
		nextCh := s.src[after]
		if nextCh == '>' || nextCh == '/' || nextCh == ' ' || nextCh == '\t' || nextCh == '\n' || nextCh == '\r' {
			closeIdx := strings.IndexByte(s.src[after:], '>')
			if closeIdx < 0 {
				s.pos = len(s.src)
			} else {
				s.pos = after + closeIdx + 1
			}
			return
		}
		s.pos = after
	}
}

func indexFold(haystack, lowerNeedle string) int {
	nLen := len(lowerNeedle)
	if nLen == 0 || len(haystack) < nLen {
		return -1
	}
	first := lowerNeedle[0]
	for i := 0; i <= len(haystack)-nLen; i++ {
		if toLowerASCII(haystack[i]) != first {
			continue
		}
		match := true
		for j := 1; j < nLen; j++ {
			if toLowerASCII(haystack[i+j]) != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func findTagClose(src string, start int) int {
	var quote byte
	for i := start; i < len(src); i++ {
		ch := src[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '>' {
			return i
		}
	}
	return -1
}

func hasSelfClosingSlash(rawAttrs string) bool {
	n := len(rawAttrs)
	if n == 0 || rawAttrs[n-1] != '/' {
		return false
	}
	if n == 1 {
		return true
	}
	prev := rawAttrs[n-2]
	return prev == ' ' || prev == '\t' || prev == '\n' || prev == '\r' || prev == '"' || prev == '\''
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isTagNameChar(b byte) bool {
	return isASCIILetter(b) || (b >= '0' && b <= '9') || b == '-' || b == ':' || b == '_'
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isVoidTag(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

func isNoiseContainerTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "template", "svg", "nav", "footer", "aside", "iframe", "canvas":
		return true
	default:
		return false
	}
}

func parseHTMLAttr(rawAttrs, wantName string) string {
	want := strings.ToLower(wantName)
	i := 0
	n := len(rawAttrs)
	for i < n {
		for i < n && (rawAttrs[i] == ' ' || rawAttrs[i] == '\t' || rawAttrs[i] == '\n' || rawAttrs[i] == '\r' || rawAttrs[i] == '/') {
			i++
		}
		if i >= n {
			break
		}
		nameStart := i
		for i < n && rawAttrs[i] != '=' && rawAttrs[i] != ' ' && rawAttrs[i] != '\t' && rawAttrs[i] != '\n' && rawAttrs[i] != '\r' {
			i++
		}
		attrName := strings.ToLower(rawAttrs[nameStart:i])
		for i < n && (rawAttrs[i] == ' ' || rawAttrs[i] == '\t' || rawAttrs[i] == '\n' || rawAttrs[i] == '\r') {
			i++
		}
		var attrVal string
		if i < n && rawAttrs[i] == '=' {
			i++
			for i < n && (rawAttrs[i] == ' ' || rawAttrs[i] == '\t' || rawAttrs[i] == '\n' || rawAttrs[i] == '\r') {
				i++
			}
			if i < n && (rawAttrs[i] == '"' || rawAttrs[i] == '\'') {
				q := rawAttrs[i]
				i++
				valStart := i
				for i < n && rawAttrs[i] != q {
					i++
				}
				attrVal = rawAttrs[valStart:i]
				if i < n {
					i++
				}
			} else {
				valStart := i
				for i < n && rawAttrs[i] != ' ' && rawAttrs[i] != '\t' && rawAttrs[i] != '\n' && rawAttrs[i] != '\r' {
					i++
				}
				attrVal = rawAttrs[valStart:i]
			}
		}
		if attrName == want {
			return html.UnescapeString(attrVal)
		}
	}
	return ""
}

func hasHTMLClass(rawAttrs, className string) bool {
	classVal := parseHTMLAttr(rawAttrs, "class")
	if classVal == "" {
		return false
	}
	for _, f := range strings.Fields(classVal) {
		if f == className {
			return true
		}
	}
	return false
}

type openAnchor struct {
	href     string
	startPos int
}

type htmlTextWriter struct {
	buf          strings.Builder
	pendingSpace bool
	atLineStart  bool
	trailingNL   int
}

func newHTMLTextWriter() *htmlTextWriter {
	return &htmlTextWriter{atLineStart: true, trailingNL: 2}
}

func (w *htmlTextWriter) writeLiteral(s string) {
	if s == "" {
		return
	}
	w.pendingSpace = false
	w.buf.WriteString(s)
	if strings.HasSuffix(s, "\n") {
		w.atLineStart = true
		w.trailingNL = countTrailingNewlines(w.buf.String())
	} else {
		w.atLineStart = false
		w.trailingNL = 0
	}
}

func (w *htmlTextWriter) ensureNewline() {
	w.pendingSpace = false
	if w.buf.Len() == 0 {
		w.atLineStart = true
		w.trailingNL = 2
		return
	}
	if w.trailingNL < 1 {
		w.buf.WriteByte('\n')
		w.trailingNL = 1
	}
	w.atLineStart = true
}

func (w *htmlTextWriter) ensureBlankLine() {
	w.pendingSpace = false
	if w.buf.Len() == 0 {
		w.atLineStart = true
		w.trailingNL = 2
		return
	}
	for w.trailingNL < 2 {
		w.buf.WriteByte('\n')
		w.trailingNL++
	}
	w.atLineStart = true
}

func (w *htmlTextWriter) writeInlineText(raw string) {
	unescaped := html.UnescapeString(raw)
	for _, r := range unescaped {
		if r == '\u00a0' || unicode.IsSpace(r) {
			if !w.atLineStart && w.buf.Len() > 0 {
				w.pendingSpace = true
			}
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		if w.pendingSpace && !w.atLineStart && w.buf.Len() > 0 {
			w.buf.WriteByte(' ')
		}
		w.pendingSpace = false
		w.buf.WriteRune(r)
		w.atLineStart = false
		w.trailingNL = 0
	}
}

func (w *htmlTextWriter) writePreText(raw string) {
	unescaped := html.UnescapeString(raw)
	unescaped = strings.ReplaceAll(unescaped, "\r\n", "\n")
	unescaped = strings.ReplaceAll(unescaped, "\r", "\n")
	w.pendingSpace = false
	w.buf.WriteString(unescaped)
	if strings.HasSuffix(unescaped, "\n") {
		w.atLineStart = true
		w.trailingNL = countTrailingNewlines(w.buf.String())
	} else if unescaped != "" {
		w.atLineStart = false
		w.trailingNL = 0
	}
}

func (w *htmlTextWriter) String() string {
	return strings.TrimSpace(w.buf.String())
}

func countTrailingNewlines(s string) int {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\n'; i-- {
		n++
	}
	return n
}

func extractHTML(raw, baseURLStr string) (title, body string) {
	sc := newHTMLScanner(raw)
	w := newHTMLTextWriter()
	var baseURL *url.URL
	if strings.TrimSpace(baseURLStr) != "" {
		if parsed, err := url.Parse(baseURLStr); err == nil {
			scheme := strings.ToLower(parsed.Scheme)
			if (scheme == "http" || scheme == "https") && parsed.Hostname() != "" {
				baseURL = parsed
			}
		}
	}

	var (
		skipStack    []string
		headDepth    int
		inTitle      bool
		titleBuilder strings.Builder
		inPreDepth   int
		listDepth    int
		rowCellCount int
		anchors      []openAnchor
	)

	for {
		tok := sc.next()
		if tok.kind == htmlTokEOF {
			break
		}

		// When inside a skipped noise subtree, only watch for matching closing tags.
		if len(skipStack) > 0 {
			switch tok.kind {
			case htmlTokStartTag:
				if !tok.selfClosing && isNoiseContainerTag(tok.tag) {
					if tok.tag == "script" || tok.tag == "style" {
						sc.skipRawTextElement(tok.tag)
					} else {
						skipStack = append(skipStack, tok.tag)
					}
				}
			case htmlTokEndTag:
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == tok.tag {
						skipStack = skipStack[:i]
						break
					}
				}
			}
			continue
		}

		if inTitle {
			switch tok.kind {
			case htmlTokText:
				titleBuilder.WriteString(tok.text)
			case htmlTokEndTag:
				if tok.tag == "title" {
					inTitle = false
					if title == "" {
						title = cleanSingleLineHTMLText(titleBuilder.String())
					}
					titleBuilder.Reset()
				}
			}
			continue
		}

		switch tok.kind {
		case htmlTokText:
			if headDepth > 0 {
				continue
			}
			if inPreDepth > 0 {
				w.writePreText(tok.text)
			} else {
				w.writeInlineText(tok.text)
			}

		case htmlTokStartTag:
			if tok.tag == "title" && !tok.selfClosing {
				inTitle = true
				titleBuilder.Reset()
				continue
			}
			if tok.tag == "head" && !tok.selfClosing {
				headDepth++
				continue
			}
			if isNoiseContainerTag(tok.tag) {
				if !tok.selfClosing {
					if tok.tag == "script" || tok.tag == "style" {
						sc.skipRawTextElement(tok.tag)
					} else {
						skipStack = append(skipStack, tok.tag)
					}
				}
				continue
			}
			if headDepth > 0 {
				continue
			}

			switch tok.tag {
			case "h1", "h2", "h3", "h4", "h5", "h6":
				level := int(tok.tag[1] - '0')
				w.ensureBlankLine()
				w.writeLiteral(strings.Repeat("#", level) + " ")
				w.atLineStart = true
			case "p", "blockquote", "section", "article", "main", "figure", "figcaption", "header", "dl", "table":
				w.ensureBlankLine()
			case "ul", "ol":
				if listDepth == 0 {
					w.ensureBlankLine()
				} else {
					w.ensureNewline()
				}
				if !tok.selfClosing {
					listDepth++
				}
			case "li":
				w.ensureNewline()
				if listDepth > 1 {
					w.writeLiteral(strings.Repeat("  ", min(listDepth-1, 4)))
				}
				w.writeLiteral("- ")
				w.atLineStart = true
			case "div", "dt", "dd":
				w.ensureNewline()
			case "tr":
				w.ensureNewline()
				rowCellCount = 0
			case "td", "th":
				if rowCellCount > 0 {
					w.writeLiteral(" | ")
					w.atLineStart = true
				}
				rowCellCount++
			case "br":
				w.writeLiteral("\n")
			case "hr":
				w.ensureBlankLine()
				w.writeLiteral("---")
				w.ensureBlankLine()
			case "pre":
				w.ensureBlankLine()
				if inPreDepth == 0 {
					w.writeLiteral("```\n")
				}
				if !tok.selfClosing {
					inPreDepth++
				}
			case "code":
				if inPreDepth == 0 && !tok.selfClosing {
					if w.pendingSpace && !w.atLineStart && w.buf.Len() > 0 {
						w.buf.WriteByte(' ')
						w.pendingSpace = false
					}
					w.buf.WriteByte('`')
					w.atLineStart = false
					w.trailingNL = 0
				}
			case "a":
				if inPreDepth == 0 && !tok.selfClosing {
					href := resolveHTTPHref(parseHTMLAttr(tok.rawAttrs, "href"), baseURL)
					if href != "" {
						anchors = append(anchors, openAnchor{href: href, startPos: w.buf.Len()})
					} else {
						anchors = append(anchors, openAnchor{})
					}
				}
			}

		case htmlTokEndTag:
			if tok.tag == "head" {
				if headDepth > 0 {
					headDepth--
				}
				continue
			}
			if headDepth > 0 {
				continue
			}

			switch tok.tag {
			case "h1", "h2", "h3", "h4", "h5", "h6", "p", "blockquote", "section", "article", "main", "figure", "figcaption", "header", "dl", "table":
				w.ensureBlankLine()
			case "ul", "ol":
				if listDepth > 0 {
					listDepth--
				}
				if listDepth == 0 {
					w.ensureBlankLine()
				} else {
					w.ensureNewline()
				}
			case "li", "div", "tr", "dt", "dd":
				w.ensureNewline()
			case "pre":
				if inPreDepth > 0 {
					inPreDepth--
					if inPreDepth == 0 {
						w.ensureNewline()
						w.writeLiteral("```")
						w.ensureBlankLine()
					}
				}
			case "code":
				if inPreDepth == 0 {
					w.pendingSpace = false
					w.buf.WriteByte('`')
					w.atLineStart = false
					w.trailingNL = 0
				}
			case "a":
				if len(anchors) > 0 {
					top := anchors[len(anchors)-1]
					anchors = anchors[:len(anchors)-1]
					if top.href != "" && top.startPos <= w.buf.Len() {
						linkText := strings.TrimSpace(w.buf.String()[top.startPos:])
						if linkText != "" && !strings.Contains(linkText, "\n") && !strings.Contains(linkText, top.href) {
							w.pendingSpace = false
							w.buf.WriteString(" (")
							w.buf.WriteString(top.href)
							w.buf.WriteByte(')')
							w.atLineStart = false
							w.trailingNL = 0
						}
					}
				}
			}
		}
	}

	if title == "" && inTitle {
		title = cleanSingleLineHTMLText(titleBuilder.String())
	}
	if inPreDepth > 0 {
		w.ensureNewline()
		w.writeLiteral("```")
	}

	return title, cleanupExtractedMarkdown(w.String())
}

func resolveHTTPHref(rawHref string, baseURL *url.URL) string {
	href := strings.TrimSpace(rawHref)
	if href == "" || strings.HasPrefix(href, "#") {
		return ""
	}
	for _, r := range href {
		if unicode.IsControl(r) {
			return ""
		}
	}
	ref, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if ref.Scheme != "" {
		scheme := strings.ToLower(ref.Scheme)
		if (scheme != "http" && scheme != "https") || ref.Hostname() == "" || ref.User != nil {
			return ""
		}
		ref.Scheme = scheme
		return ref.String()
	}
	if baseURL == nil {
		return ""
	}
	resolved := baseURL.ResolveReference(ref)
	scheme := strings.ToLower(resolved.Scheme)
	if (scheme != "http" && scheme != "https") || resolved.Hostname() == "" || resolved.User != nil {
		return ""
	}
	resolved.Scheme = scheme
	return resolved.String()
}

func cleanSingleLineHTMLText(raw string) string {
	unescaped := html.UnescapeString(raw)
	unescaped = strings.ReplaceAll(unescaped, "\u00a0", " ")
	return strings.Join(strings.Fields(unescaped), " ")
}

func cleanupExtractedMarkdown(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	blankRun := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			blankRun = 0
			out = append(out, trimmed)
			continue
		}
		if inFence {
			out = append(out, strings.TrimRight(line, " \t"))
			continue
		}
		cleaned := strings.TrimRight(line, " \t")
		if cleaned == "" {
			if len(out) == 0 {
				continue
			}
			blankRun++
			if blankRun <= 1 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		out = append(out, cleaned)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}
