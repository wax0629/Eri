package telemetry

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const maxNestedJSONDepth = 8

const (
	kvPrefixPat = `(?:[A-Za-z0-9]+[_-])*`
	kvStrictPat = `(?:authorization|proxy-authorization|` + kvPrefixPat + `(?:api[-_]?key|apikey|access[-_]?key|secret[-_]?key|private[-_]?key|signing[-_]?key|encryption[-_]?key|auth[-_]?token|access[-_]?token|refresh[-_]?token|id[-_]?token|session[-_]?token|bearer[-_]?token|csrf[-_]?token|xsrf[-_]?token|oauth[-_]?token|bot[-_]?token|jwt[-_]?token|client[-_]?secret|api[-_]?secret|webhook[-_]?secret|password|passwd))`
	kvEqPat     = `(?:` + kvPrefixPat + `(?:secret|token|sid|sessionid|jsessionid|phpsessid))`
)

var (
	urlUserInfoRegex     = regexp.MustCompile(`(?i)(https?://)([^/@\s]+)@`)
	querySecretRegex     = regexp.MustCompile(`(?i)([?&](?:key|api[-_]?key|apikey|token|access[-_]?token|refresh[-_]?token|id[-_]?token|secret|auth|sig|signature|password|passwd)=)([^&\s#"'<>]+)`)
	cookieHeaderRe       = regexp.MustCompile(`(?i)\b(cookie|set-cookie)\s*([:=])\s*([^\r\n]+)`)
	kvDoubleQuoteRe      = regexp.MustCompile(`(?i)\b(` + kvStrictPat + `)\s*([:=])\s*"([^"\r\n]+)"|\b(` + kvEqPat + `)\s*=\s*"([^"\r\n]+)"`)
	kvSingleQuoteRe      = regexp.MustCompile(`(?i)\b(` + kvStrictPat + `)\s*([:=])\s*'([^'\r\n]+)'|\b(` + kvEqPat + `)\s*=\s*'([^'\r\n]+)'`)
	kvSecretRegex        = regexp.MustCompile(`(?i)\b(` + kvStrictPat + `)\s*([:=])\s*(?:(?:bearer|basic|token)\s+)?([^\s,;"'&<>]+)|\b(` + kvEqPat + `)\s*=\s*([^\s,;"'&<>]+)`)
	bearerRegex          = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/=-]{6,})`)
	basicCredRegex       = regexp.MustCompile(`(?i)\bBasic\s+([A-Za-z0-9+/=_-]{8,})`)
	headerSchemeRe       = regexp.MustCompile(`(?i)^\s*(bearer|basic)\s+([^\s,;"'<>]+)`)
	tokenPrefixRegex     = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[0-9A-Za-z_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})`)
	tokenPrefixFoldRegex = regexp.MustCompile(`(?i)\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[0-9A-Za-z_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})`)
	pemKeyRegex          = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
)

func prepareSecrets(base, extra []string) []string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	add := func(list []string) {
		for _, s := range list {
			if s == "" || s == RedactedValue || s == MissingAnnotation {
				continue
			}
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	add(base)
	add(extra)
	slices.SortFunc(out, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return out
}

func validateNoSecretInIdentifiers(secrets []string, id, sessionID, runID string) error {
	for _, pair := range []struct {
		name string
		val  string
	}{
		{name: "id", val: id},
		{name: "session_id", val: sessionID},
		{name: "run_id", val: runID},
	} {
		if pair.val == "" {
			continue
		}
		if containsExplicitSecret(pair.val, secrets) || tokenPrefixRegex.MatchString(pair.val) || pemKeyRegex.MatchString(pair.val) {
			return fmt.Errorf("%w: %s contains sensitive credential material", ErrInvalidInput, pair.name)
		}
	}
	return nil
}

func sanitizeTextField(fieldName, val string, secrets []string) (string, []RedactionNote) {
	if val == "" {
		return "", nil
	}
	clean, changed := scrubBodyText(val, secrets)
	if !changed {
		return val, nil
	}
	return clean, []RedactionNote{{
		Location: "field:" + fieldName,
		Status:   RedactionStatusRedacted,
		Reason:   "secret_value",
	}}
}

func sanitizeMethod(raw string, secrets []string) (string, []RedactionNote) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return http.MethodPost, nil
	}
	clean, changed := scrubBodyText(trimmed, secrets)
	folded := scrubExplicitSecretsFold(clean, secrets)
	if folded != clean {
		clean = folded
		changed = true
	}
	upper := uppercasePreservingRedacted(clean)
	if !changed {
		return upper, nil
	}
	return upper, []RedactionNote{{
		Location: "field:method",
		Status:   RedactionStatusRedacted,
		Reason:   "secret_value",
	}}
}

func uppercasePreservingRedacted(s string) string {
	if !strings.Contains(s, RedactedValue) {
		return strings.ToUpper(s)
	}
	parts := strings.Split(s, RedactedValue)
	for i := range parts {
		parts[i] = strings.ToUpper(parts[i])
	}
	return strings.Join(parts, RedactedValue)
}

func canonicalizeHeaderPreservingRedacted(s string) string {
	if !strings.Contains(s, RedactedValue) {
		return http.CanonicalHeaderKey(s)
	}
	parts := strings.Split(s, RedactedValue)
	for i, p := range parts {
		if p != "" {
			parts[i] = http.CanonicalHeaderKey(p)
		}
	}
	return strings.Join(parts, RedactedValue)
}

func scrubHeaderKey(rawKey string, secrets []string) (string, bool) {
	out := scrubExplicitSecrets(rawKey, secrets)
	out = scrubExplicitSecretsFold(out, secrets)
	out = pemKeyRegex.ReplaceAllString(out, RedactedValue)
	out = tokenPrefixFoldRegex.ReplaceAllString(out, RedactedValue)
	if out == rawKey {
		return http.CanonicalHeaderKey(rawKey), false
	}
	return canonicalizeHeaderPreservingRedacted(out), true
}

func sanitizeHeaders(src http.Header, secrets []string) (http.Header, []RedactionNote) {
	if len(src) == 0 {
		return http.Header{}, nil
	}
	rawKeys := make([]string, 0, len(src))
	for k := range src {
		rawKeys = append(rawKeys, k)
	}
	slices.Sort(rawKeys)

	grouped := make(map[string][]string, len(src))
	keySensitive := make(map[string]bool, len(src))
	canonKeys := make([]string, 0, len(src))
	var notes []RedactionNote

	for _, rawKey := range rawKeys {
		trimmedKey := strings.TrimSpace(rawKey)
		if trimmedKey == "" {
			continue
		}
		cleanKey, keyChanged := scrubHeaderKey(trimmedKey, secrets)
		if keyChanged {
			notes = append(notes, RedactionNote{
				Location: "header.key:" + cleanKey,
				Status:   RedactionStatusRedacted,
				Reason:   "explicit_secret",
			})
		}
		if _, exists := grouped[cleanKey]; !exists {
			canonKeys = append(canonKeys, cleanKey)
		}
		grouped[cleanKey] = append(grouped[cleanKey], src[rawKey]...)
		if isSensitiveHeaderKey(trimmedKey) || isSensitiveHeaderKey(cleanKey) {
			keySensitive[cleanKey] = true
		}
	}
	slices.Sort(canonKeys)

	dst := make(http.Header, len(canonKeys))
	for _, canon := range canonKeys {
		vals := grouped[canon]
		if keySensitive[canon] {
			sanitizedVal, note := redactSensitiveHeaderValues(canon, vals)
			dst[canon] = []string{sanitizedVal}
			notes = append(notes, note)
			continue
		}
		cleanVals := make([]string, len(vals))
		anyChanged := false
		for i, v := range vals {
			clean, changed := scrubHeaderValue(v, secrets)
			cleanVals[i] = clean
			if changed {
				anyChanged = true
			}
		}
		dst[canon] = cleanVals
		if anyChanged {
			notes = append(notes, RedactionNote{
				Location: "header:" + canon,
				Status:   RedactionStatusRedacted,
				Reason:   "secret_value",
			})
		}
	}

	return dst, notes
}

func redactSensitiveHeaderValues(canon string, vals []string) (string, RedactionNote) {
	hasNonEmpty := false
	allMissing := true
	allPreRedacted := true
	for _, v := range vals {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		hasNonEmpty = true
		if trimmed != MissingAnnotation {
			allMissing = false
		}
		if trimmed != RedactedValue {
			allPreRedacted = false
		}
	}
	if !hasNonEmpty {
		return MissingAnnotation, RedactionNote{
			Location: "header:" + canon,
			Status:   RedactionStatusMissing,
			Reason:   "missing_or_omitted",
		}
	}
	if allMissing {
		return MissingAnnotation, RedactionNote{
			Location: "header:" + canon,
			Status:   RedactionStatusMissing,
			Reason:   "omitted_by_caller",
		}
	}
	if allPreRedacted {
		return RedactedValue, RedactionNote{
			Location: "header:" + canon,
			Status:   RedactionStatusRedacted,
			Reason:   "pre_redacted",
		}
	}
	return RedactedValue, RedactionNote{
		Location: "header:" + canon,
		Status:   RedactionStatusRedacted,
		Reason:   "sensitive_header",
	}
}

func sanitizeURL(raw string, secrets []string) (string, []RedactionNote) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		cleaned, changed := scrubHeaderValue(trimmed, secrets)
		if changed {
			return cleaned, []RedactionNote{{
				Location: "url",
				Status:   RedactionStatusRedacted,
				Reason:   "secret_pattern",
			}}
		}
		return trimmed, nil
	}

	var notes []RedactionNote
	userinfoRedacted := false
	if u.User != nil {
		u.User = nil
		userinfoRedacted = true
		notes = append(notes, RedactionNote{
			Location: "url.userinfo",
			Status:   RedactionStatusRedacted,
			Reason:   "url_userinfo",
		})
	}

	if u.Host != "" {
		cleanedHost, changed := scrubIdentifierText(u.Host, secrets)
		if changed {
			u.Host = cleanedHost
			notes = append(notes, RedactionNote{
				Location: "url.host",
				Status:   RedactionStatusRedacted,
				Reason:   "explicit_secret",
			})
		}
	}

	if u.Path != "" {
		cleanedPath, changed := scrubBodyText(u.Path, secrets)
		if changed {
			u.Path = cleanedPath
			u.RawPath = ""
			notes = append(notes, RedactionNote{
				Location: "url.path",
				Status:   RedactionStatusRedacted,
				Reason:   "secret_value",
			})
		}
	}

	if u.RawQuery != "" {
		pairs := strings.Split(u.RawQuery, "&")
		cleanPairs := make([]string, 0, len(pairs))
		for _, pair := range pairs {
			if pair == "" {
				continue
			}
			rawKey, rawVal, hasEq := strings.Cut(pair, "=")
			key, err := url.QueryUnescape(rawKey)
			if err != nil {
				key = rawKey
			}
			val, err := url.QueryUnescape(rawVal)
			if err != nil {
				val = rawVal
			}

			cleanKey, keyChanged := scrubIdentifierText(key, secrets)
			outRawKey := rawKey
			if keyChanged {
				outRawKey = cleanKey
				notes = append(notes, RedactionNote{
					Location: "url.query.key:" + cleanKey,
					Status:   RedactionStatusRedacted,
					Reason:   "explicit_secret",
				})
			}

			if isSensitiveQueryKey(key) || isSensitiveQueryKey(cleanKey) {
				trimmedVal := strings.TrimSpace(val)
				switch trimmedVal {
				case "":
					cleanPairs = append(cleanPairs, outRawKey+"="+MissingAnnotation)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + cleanKey,
						Status:   RedactionStatusMissing,
						Reason:   "missing_or_omitted",
					})
				case MissingAnnotation:
					cleanPairs = append(cleanPairs, outRawKey+"="+MissingAnnotation)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + cleanKey,
						Status:   RedactionStatusMissing,
						Reason:   "omitted_by_caller",
					})
				case RedactedValue:
					cleanPairs = append(cleanPairs, outRawKey+"="+RedactedValue)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + cleanKey,
						Status:   RedactionStatusRedacted,
						Reason:   "pre_redacted",
					})
				default:
					cleanPairs = append(cleanPairs, outRawKey+"="+RedactedValue)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + cleanKey,
						Status:   RedactionStatusRedacted,
						Reason:   "sensitive_query_param",
					})
				}
				continue
			}

			if hasEq {
				if _, changed := scrubHeaderValue(val, secrets); changed {
					cleanPairs = append(cleanPairs, outRawKey+"="+RedactedValue)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + cleanKey,
						Status:   RedactionStatusRedacted,
						Reason:   "secret_value",
					})
					continue
				}
				if keyChanged {
					cleanPairs = append(cleanPairs, outRawKey+"="+rawVal)
					continue
				}
			} else if keyChanged {
				cleanPairs = append(cleanPairs, outRawKey)
				continue
			}
			cleanPairs = append(cleanPairs, pair)
		}
		u.RawQuery = strings.Join(cleanPairs, "&")
	}

	if u.Fragment != "" {
		if _, changed := scrubHeaderValue(u.Fragment, secrets); changed || containsSensitiveToken(u.Fragment) {
			u.Fragment = RedactedValue
			notes = append(notes, RedactionNote{
				Location: "url.fragment",
				Status:   RedactionStatusRedacted,
				Reason:   "secret_value",
			})
		}
	}

	built := u.String()
	if userinfoRedacted && u.Scheme != "" && u.Host != "" {
		prefix := u.Scheme + "://"
		if strings.HasPrefix(built, prefix) {
			built = prefix + RedactedValue + "@" + strings.TrimPrefix(built, prefix)
		}
	}
	if len(secrets) > 0 {
		scrubbed := scrubExplicitSecrets(built, secrets)
		if scrubbed != built {
			built = scrubbed
			notes = append(notes, RedactionNote{
				Location: "url",
				Status:   RedactionStatusRedacted,
				Reason:   "explicit_secret",
			})
		}
	}
	return built, notes
}

func sanitizeMetadata(src map[string]string, secrets []string) (map[string]string, []RedactionNote) {
	if len(src) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	dst := make(map[string]string, len(src))
	var notes []RedactionNote
	for _, k := range keys {
		v := src[k]
		cleanKey, keyChanged := scrubIdentifierText(k, secrets)
		if keyChanged {
			notes = append(notes, RedactionNote{
				Location: "metadata.key:" + cleanKey,
				Status:   RedactionStatusRedacted,
				Reason:   "explicit_secret",
			})
		}
		if isSensitiveMetadataKey(k) || isSensitiveMetadataKey(cleanKey) {
			trimmed := strings.TrimSpace(v)
			switch trimmed {
			case "":
				dst[cleanKey] = MissingAnnotation
				notes = append(notes, RedactionNote{
					Location: "metadata:" + cleanKey,
					Status:   RedactionStatusMissing,
					Reason:   "missing_or_omitted",
				})
			case MissingAnnotation:
				dst[cleanKey] = MissingAnnotation
				notes = append(notes, RedactionNote{
					Location: "metadata:" + cleanKey,
					Status:   RedactionStatusMissing,
					Reason:   "omitted_by_caller",
				})
			case RedactedValue:
				dst[cleanKey] = RedactedValue
				notes = append(notes, RedactionNote{
					Location: "metadata:" + cleanKey,
					Status:   RedactionStatusRedacted,
					Reason:   "pre_redacted",
				})
			default:
				dst[cleanKey] = RedactedValue
				notes = append(notes, RedactionNote{
					Location: "metadata:" + cleanKey,
					Status:   RedactionStatusRedacted,
					Reason:   "sensitive_metadata",
				})
			}
			continue
		}
		clean, changed := scrubHeaderValue(v, secrets)
		dst[cleanKey] = clean
		if changed {
			notes = append(notes, RedactionNote{
				Location: "metadata:" + cleanKey,
				Status:   RedactionStatusRedacted,
				Reason:   "secret_value",
			})
		}
	}
	return dst, notes
}

func sanitizeLayerHints(hints *LayerHints, secrets []string) *LayerHints {
	if hints == nil {
		return nil
	}
	cp := hints.Clone()
	for i, txt := range cp.SummaryTexts {
		if cleaned, changed := scrubBodyText(txt, secrets); changed {
			cp.SummaryTexts[i] = cleaned
		}
	}
	for i, txt := range cp.DynamicTailTexts {
		if cleaned, changed := scrubBodyText(txt, secrets); changed {
			cp.DynamicTailTexts[i] = cleaned
		}
	}
	return cp
}

func sanitizeBody(body []byte, secrets []string) ([]byte, []RedactionNote) {
	if len(body) == 0 {
		return nil, nil
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(body) {
		redacted, notes, changed := sanitizeJSONBytes(body, secrets, 0, "body")
		if changed {
			return redacted, notes
		}
		return bytes.Clone(body), notes
	}

	cleaned, changed := scrubBodyText(string(body), secrets)
	if changed {
		return []byte(cleaned), []RedactionNote{{
			Location: "body",
			Status:   RedactionStatusRedacted,
			Reason:   "secret_pattern",
		}}
	}
	return bytes.Clone(body), nil
}

type jsonSanitizeContext int

const (
	jsonCtxNormal jsonSanitizeContext = iota
	jsonCtxHeaders
	jsonCtxQuery
	jsonCtxToolsRoot
	jsonCtxToolSchema
	jsonCtxSchemaProperties
	jsonCtxSchemaPropDef
)

type byteEdit struct {
	start int
	end   int
	repl  []byte
}

type jsonSanitizer struct {
	data        []byte
	secrets     []string
	nestedDepth int
	edits       []byteEdit
	notes       []RedactionNote
}

func sanitizeJSONBytes(body []byte, secrets []string, nestedDepth int, rootPath string) ([]byte, []RedactionNote, bool) {
	start := skipJSONWhitespace(body, 0)
	if start >= len(body) {
		return bytes.Clone(body), nil, false
	}
	s := &jsonSanitizer{
		data:        body,
		secrets:     secrets,
		nestedDepth: nestedDepth,
	}
	if _, ok := s.scanValue(start, 0, jsonCtxNormal, rootPath, false, false); !ok {
		cleaned, changed := scrubBodyText(string(body), secrets)
		if !changed {
			return bytes.Clone(body), nil, false
		}
		return []byte(cleaned), []RedactionNote{{
			Location: rootPath,
			Status:   RedactionStatusRedacted,
			Reason:   "secret_pattern",
		}}, true
	}
	if len(s.edits) == 0 {
		return bytes.Clone(body), s.notes, false
	}
	return applyByteEdits(body, s.edits), s.notes, true
}

func applyByteEdits(src []byte, edits []byteEdit) []byte {
	var out bytes.Buffer
	out.Grow(len(src))
	last := 0
	for _, e := range edits {
		if e.start < last || e.end < e.start || e.end > len(src) {
			continue
		}
		out.Write(src[last:e.start])
		out.Write(e.repl)
		last = e.end
	}
	out.Write(src[last:])
	return out.Bytes()
}

func (s *jsonSanitizer) addEdit(start, end int, repl []byte) {
	s.edits = append(s.edits, byteEdit{start: start, end: end, repl: repl})
}

func (s *jsonSanitizer) addNote(loc string, status RedactionStatus, reason string) {
	cleanLoc, _ := scrubIdentifierText(loc, s.secrets)
	s.notes = append(s.notes, RedactionNote{
		Location: cleanLoc,
		Status:   status,
		Reason:   reason,
	})
}

func (s *jsonSanitizer) scanValue(start, depth int, ctxKind jsonSanitizeContext, path string, forceRedact, schemaPropSensitive bool) (int, bool) {
	if depth > maxJSONScanDepth || start >= len(s.data) {
		return -1, false
	}
	switch s.data[start] {
	case '{':
		return s.scanObject(start, depth, ctxKind, path, forceRedact, schemaPropSensitive)
	case '[':
		return s.scanArray(start, depth, ctxKind, path, forceRedact, schemaPropSensitive)
	case '"':
		return s.scanString(start, path, forceRedact)
	default:
		end, ok := scanJSONValue(s.data, start, depth)
		if !ok {
			return -1, false
		}
		rawToken := string(s.data[start:end])
		if rawToken == "null" {
			return end, true
		}
		if forceRedact {
			s.addEdit(start, end, marshalJSONStringNoEscapeHTML(RedactedValue))
			s.addNote(path, RedactionStatusRedacted, "sensitive_json_field")
			return end, true
		}
		if containsExplicitSecret(rawToken, s.secrets) {
			s.addEdit(start, end, marshalJSONStringNoEscapeHTML(RedactedValue))
			s.addNote(path, RedactionStatusRedacted, "explicit_secret")
		}
		return end, true
	}
}

func (s *jsonSanitizer) scanObject(start, depth int, ctxKind jsonSanitizeContext, path string, forceRedact, schemaPropSensitive bool) (int, bool) {
	pos := skipJSONWhitespace(s.data, start+1)
	if pos < len(s.data) && s.data[pos] == '}' {
		return pos + 1, true
	}
	for pos < len(s.data) {
		if s.data[pos] != '"' {
			return -1, false
		}
		keyStart := pos
		keyEnd, hasEscape := scanJSONStringEnd(s.data, keyStart)
		if keyEnd <= keyStart {
			return -1, false
		}
		key, ok := decodeJSONString(s.data[keyStart:keyEnd], hasEscape)
		if !ok {
			return -1, false
		}
		cleanKey, keyChanged := scrubIdentifierText(key, s.secrets)
		if keyChanged {
			s.addEdit(keyStart, keyEnd, marshalJSONStringNoEscapeHTML(cleanKey))
			s.addNote(joinJSONPath(path, cleanKey), RedactionStatusRedacted, "explicit_secret")
		}

		pos = skipJSONWhitespace(s.data, keyEnd)
		if pos >= len(s.data) || s.data[pos] != ':' {
			return -1, false
		}
		valStart := skipJSONWhitespace(s.data, pos+1)
		childPath := joinJSONPath(path, cleanKey)

		childCtx, childForce, childSchemaPropSensitive := transitionJSONMemberContext(
			ctxKind, key, cleanKey, forceRedact, schemaPropSensitive,
		)

		valEnd, ok := s.scanValue(valStart, depth+1, childCtx, childPath, childForce, childSchemaPropSensitive)
		if !ok {
			return -1, false
		}
		pos = skipJSONWhitespace(s.data, valEnd)
		if pos >= len(s.data) {
			return -1, false
		}
		switch s.data[pos] {
		case ',':
			pos = skipJSONWhitespace(s.data, pos+1)
		case '}':
			return pos + 1, true
		default:
			return -1, false
		}
	}
	return -1, false
}

func transitionJSONMemberContext(
	ctxKind jsonSanitizeContext,
	rawKey, cleanKey string,
	forceRedact, schemaPropSensitive bool,
) (jsonSanitizeContext, bool, bool) {
	lower := strings.ToLower(strings.TrimSpace(rawKey))

	switch ctxKind {
	case jsonCtxToolsRoot:
		switch lower {
		case "input_schema", "parameters", "parametersjsonschema", "parameters_json_schema", "schema":
			return jsonCtxToolSchema, forceRedact, false
		default:
			return jsonCtxToolsRoot, forceRedact, false
		}

	case jsonCtxSchemaProperties:
		// Property names inside a tool JSON Schema are parameter declarations, not credential payloads.
		// Preserve schema metadata ("type", "description", etc.) while flagging sensitive property names
		// so literal "default" / "const" / "example" values inside them are still redacted.
		propSensitive := isSensitiveJSONKey(rawKey) || isSensitiveJSONKey(cleanKey)
		return jsonCtxSchemaPropDef, forceRedact, propSensitive

	case jsonCtxToolSchema, jsonCtxSchemaPropDef:
		switch lower {
		case "properties", "patternproperties", "$defs", "definitions":
			return jsonCtxSchemaProperties, forceRedact, false
		case "items", "additionalproperties", "anyof", "oneof", "allof", "not":
			return jsonCtxToolSchema, forceRedact, false
		case "default", "const", "example", "examples":
			return jsonCtxNormal, forceRedact || schemaPropSensitive, false
		default:
			return ctxKind, forceRedact, schemaPropSensitive
		}

	default:
		if ctxKind == jsonCtxNormal && lower == "tools" {
			return jsonCtxToolsRoot, forceRedact, false
		}
		childForce := forceRedact ||
			isSensitiveJSONKeyForContext(rawKey, ctxKind) ||
			isSensitiveJSONKeyForContext(cleanKey, ctxKind)
		return childJSONContext(rawKey, ctxKind), childForce, false
	}
}

func (s *jsonSanitizer) scanArray(start, depth int, ctxKind jsonSanitizeContext, path string, forceRedact, schemaPropSensitive bool) (int, bool) {
	pos := skipJSONWhitespace(s.data, start+1)
	if pos < len(s.data) && s.data[pos] == ']' {
		return pos + 1, true
	}
	idx := 0
	for pos < len(s.data) {
		elemPath := fmt.Sprintf("%s[%d]", path, idx)
		elemEnd, ok := s.scanValue(pos, depth+1, ctxKind, elemPath, forceRedact, schemaPropSensitive)
		if !ok {
			return -1, false
		}
		idx++
		pos = skipJSONWhitespace(s.data, elemEnd)
		if pos >= len(s.data) {
			return -1, false
		}
		switch s.data[pos] {
		case ',':
			pos = skipJSONWhitespace(s.data, pos+1)
		case ']':
			return pos + 1, true
		default:
			return -1, false
		}
	}
	return -1, false
}

func (s *jsonSanitizer) scanString(start int, path string, forceRedact bool) (int, bool) {
	end, hasEscape := scanJSONStringEnd(s.data, start)
	if end <= start {
		return -1, false
	}
	decoded, ok := decodeJSONString(s.data[start:end], hasEscape)
	if !ok {
		return end, true
	}

	if forceRedact {
		trimmed := strings.TrimSpace(decoded)
		switch trimmed {
		case "":
			return end, true
		case MissingAnnotation:
			s.addNote(path, RedactionStatusMissing, "omitted_by_caller")
			return end, true
		case RedactedValue:
			s.addNote(path, RedactionStatusRedacted, "pre_redacted")
			return end, true
		default:
			s.addEdit(start, end, marshalJSONStringNoEscapeHTML(RedactedValue))
			s.addNote(path, RedactionStatusRedacted, "sensitive_json_field")
			return end, true
		}
	}

	// Recursively sanitize stringified JSON payloads (common in tool arguments and tool outputs).
	if s.nestedDepth < maxNestedJSONDepth {
		trimmed := strings.TrimSpace(decoded)
		if len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid([]byte(decoded)) {
			nestedCleaned, nestedNotes, nestedChanged := sanitizeJSONBytes([]byte(decoded), s.secrets, s.nestedDepth+1, path)
			outStr := string(nestedCleaned)
			swept := scrubExplicitSecrets(outStr, s.secrets)
			if swept != outStr {
				outStr = swept
				nestedChanged = true
				nestedNotes = append(nestedNotes, RedactionNote{
					Location: path,
					Status:   RedactionStatusRedacted,
					Reason:   "explicit_secret",
				})
			}
			if len(nestedNotes) > 0 {
				s.notes = append(s.notes, nestedNotes...)
			}
			if nestedChanged {
				s.addEdit(start, end, marshalJSONStringNoEscapeHTML(outStr))
			}
			return end, true
		}
	}

	scrubbed, changed := scrubBodyText(decoded, s.secrets)
	if changed {
		s.addEdit(start, end, marshalJSONStringNoEscapeHTML(scrubbed))
		s.addNote(path, RedactionStatusRedacted, "secret_pattern")
	}
	return end, true
}

func decodeJSONString(rawToken []byte, hasEscape bool) (string, bool) {
	if len(rawToken) < 2 {
		return "", false
	}
	if !hasEscape {
		return string(rawToken[1 : len(rawToken)-1]), true
	}
	var decoded string
	if err := json.Unmarshal(rawToken, &decoded); err != nil {
		return "", false
	}
	return decoded, true
}

func joinJSONPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

func childJSONContext(key string, current jsonSanitizeContext) jsonSanitizeContext {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "headers", "header", "http_headers", "request_headers", "response_headers":
		return jsonCtxHeaders
	case "query", "query_params", "query_parameters":
		return jsonCtxQuery
	default:
		return current
	}
}

func scanJSONStringEnd(data []byte, start int) (int, bool) {
	hasEscape := false
	for i := start + 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			hasEscape = true
			i++ // skip escaped byte
		case '"':
			return i + 1, hasEscape
		}
	}
	return -1, hasEscape
}

func marshalJSONStringNoEscapeHTML(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func scrubIdentifierText(val string, secrets []string) (string, bool) {
	if val == "" {
		return "", false
	}
	out := scrubExplicitSecrets(val, secrets)
	out = pemKeyRegex.ReplaceAllString(out, RedactedValue)
	out = tokenPrefixRegex.ReplaceAllString(out, RedactedValue)
	return out, out != val
}

func scrubHeaderValue(val string, secrets []string) (string, bool) {
	if val == "" || val == RedactedValue || val == MissingAnnotation {
		return val, false
	}
	out, changed := scrubBodyText(val, secrets)
	replaced := headerSchemeRe.ReplaceAllStringFunc(out, func(match string) string {
		if strings.Contains(match, RedactedValue) {
			return match
		}
		trimmed := strings.TrimSpace(match)
		idx := strings.IndexAny(trimmed, " \t")
		if idx < 0 {
			return RedactedValue
		}
		scheme := trimmed[:idx]
		cand := strings.TrimSpace(trimmed[idx+1:])
		if cand == "" || cand == RedactedValue || cand == MissingAnnotation {
			return match
		}
		if strings.EqualFold(scheme, "basic") && !looksLikeBasicCredential(cand) && !strings.ContainsAny(cand, "0123456789+/=") {
			return match
		}
		return scheme + " " + RedactedValue
	})
	if replaced != out {
		out = replaced
		changed = true
	}
	return out, changed
}

func scrubBodyText(msg string, secrets []string) (string, bool) {
	if msg == "" {
		return "", false
	}
	out := scrubExplicitSecrets(msg, secrets)
	out = pemKeyRegex.ReplaceAllString(out, RedactedValue)
	out = urlUserInfoRegex.ReplaceAllStringFunc(out, func(match string) string {
		if strings.Contains(match, RedactedValue+"@") {
			return match
		}
		return urlUserInfoRegex.ReplaceAllString(match, "${1}"+RedactedValue+"@")
	})
	out = querySecretRegex.ReplaceAllStringFunc(out, func(match string) string {
		eqIdx := strings.IndexByte(match, '=')
		if eqIdx < 0 {
			return match
		}
		if match[eqIdx+1:] == RedactedValue || match[eqIdx+1:] == MissingAnnotation {
			return match
		}
		return match[:eqIdx+1] + RedactedValue
	})
	out = cookieHeaderRe.ReplaceAllStringFunc(out, func(match string) string {
		sepIdx := strings.IndexAny(match, ":=")
		if sepIdx < 0 {
			return RedactedValue
		}
		rest := strings.TrimSpace(match[sepIdx+1:])
		if rest == RedactedValue || rest == MissingAnnotation {
			return match
		}
		if match[sepIdx] == ':' {
			return match[:sepIdx+1] + " " + RedactedValue
		}
		return match[:sepIdx+1] + RedactedValue
	})
	out = kvDoubleQuoteRe.ReplaceAllStringFunc(out, func(match string) string {
		return replaceQuotedKVMatch(match, '"')
	})
	out = kvSingleQuoteRe.ReplaceAllStringFunc(out, func(match string) string {
		return replaceQuotedKVMatch(match, '\'')
	})
	out = kvSecretRegex.ReplaceAllStringFunc(out, func(match string) string {
		sepIdx := strings.IndexAny(match, ":=")
		if sepIdx < 0 {
			return RedactedValue
		}
		keyName := strings.TrimSpace(match[:sepIdx])
		if isBenignKVKey(keyName) {
			return match
		}
		rest := strings.TrimSpace(match[sepIdx+1:])
		if rest == RedactedValue || rest == MissingAnnotation {
			return match
		}
		return match[:sepIdx+1] + RedactedValue
	})
	out = bearerRegex.ReplaceAllStringFunc(out, func(match string) string {
		if strings.Contains(match, RedactedValue) {
			return match
		}
		idx := strings.IndexAny(match, " \t")
		if idx < 0 {
			return match
		}
		cand, trailing := splitTrailingSentencePunct(strings.TrimSpace(match[idx+1:]))
		if !looksLikeBearerCredential(cand) {
			return match
		}
		return match[:idx] + " " + RedactedValue + trailing
	})
	out = basicCredRegex.ReplaceAllStringFunc(out, func(match string) string {
		if strings.Contains(match, RedactedValue) {
			return match
		}
		idx := strings.IndexAny(match, " \t")
		if idx < 0 {
			return match
		}
		cand, trailing := splitTrailingSentencePunct(strings.TrimSpace(match[idx+1:]))
		if !looksLikeBasicCredential(cand) {
			return match
		}
		return match[:idx] + " " + RedactedValue + trailing
	})
	out = tokenPrefixRegex.ReplaceAllString(out, RedactedValue)
	return out, out != msg
}

func isBenignKVKey(keyName string) bool {
	lower := strings.ToLower(strings.TrimSpace(keyName))
	if lower == "sid" || lower == "sessionid" || lower == "jsessionid" || lower == "phpsessid" {
		return false
	}
	return !isSensitiveJSONKey(keyName)
}

func splitTrailingSentencePunct(s string) (string, string) {
	end := len(s)
	for end > 0 {
		switch s[end-1] {
		case '.', ',', ';', ':', '!', '?':
			end--
		default:
			return s[:end], s[end:]
		}
	}
	return "", s
}

func replaceQuotedKVMatch(match string, quote byte) string {
	sepIdx := strings.IndexAny(match, ":=")
	if sepIdx < 0 {
		return RedactedValue
	}
	keyName := strings.TrimSpace(match[:sepIdx])
	if isBenignKVKey(keyName) {
		return match
	}
	qStart := strings.IndexByte(match[sepIdx+1:], quote)
	if qStart < 0 {
		return match
	}
	absQStart := sepIdx + 1 + qStart
	inner := strings.TrimSpace(match[absQStart+1 : len(match)-1])
	if inner == RedactedValue || inner == MissingAnnotation {
		return match
	}
	return match[:absQStart+1] + RedactedValue + string(quote)
}

func looksLikeBearerCredential(cand string) bool {
	if len(cand) < 6 || cand == RedactedValue || cand == MissingAnnotation {
		return false
	}
	hasDigit := false
	hasSymbol := false
	hasUpper := false
	hasLower := false
	for _, r := range cand {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		default:
			hasSymbol = true
		}
	}
	if hasDigit || hasSymbol {
		return true
	}
	return hasUpper && hasLower && len(cand) >= 16
}

func looksLikeBasicCredential(cand string) bool {
	if len(cand) < 8 || cand == RedactedValue || cand == MissingAnnotation {
		return false
	}
	if decoded, ok := decodeBase64Candidate(cand); ok && bytes.IndexByte(decoded, ':') > 0 {
		printable := 0
		for _, b := range decoded {
			if b >= 0x20 && b <= 0x7e {
				printable++
			}
		}
		if len(decoded) > 0 && printable*10 >= len(decoded)*9 {
			return true
		}
	}
	hasDigit := false
	hasB64Sym := false
	hasUpper := false
	hasLower := false
	for _, r := range cand {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == '+' || r == '/' || r == '=':
			hasB64Sym = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case !unicode.IsLetter(r):
			return false
		}
	}
	return len(cand) >= 12 && (hasDigit || hasB64Sym) && (hasUpper || hasLower || hasDigit)
}

func decodeBase64Candidate(cand string) ([]byte, bool) {
	if decoded, err := base64.StdEncoding.DecodeString(cand); err == nil && len(decoded) > 0 {
		return decoded, true
	}
	if !strings.ContainsRune(cand, '=') {
		if decoded, err := base64.RawStdEncoding.DecodeString(cand); err == nil && len(decoded) > 0 {
			return decoded, true
		}
	}
	return nil, false
}

func containsExplicitSecret(s string, secrets []string) bool {
	if s == "" || len(secrets) == 0 {
		return false
	}
	for _, sec := range secrets {
		if sec != "" && strings.Contains(s, sec) {
			return true
		}
	}
	return false
}

func containsExplicitSecretFold(s string, secrets []string) bool {
	if s == "" || len(secrets) == 0 {
		return false
	}
	lowerS := strings.ToLower(s)
	for _, sec := range secrets {
		if sec != "" && strings.Contains(lowerS, strings.ToLower(sec)) {
			return true
		}
	}
	return false
}

func containsExplicitSecretBytes(data []byte, secrets []string) bool {
	if len(data) == 0 || len(secrets) == 0 {
		return false
	}
	for _, sec := range secrets {
		if sec != "" && bytes.Contains(data, []byte(sec)) {
			return true
		}
	}
	return false
}

func scrubExplicitSecrets(s string, secrets []string) string {
	out := s
	for _, sec := range secrets {
		if sec != "" && strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, RedactedValue)
		}
	}
	return out
}

func scrubExplicitSecretsFold(s string, secrets []string) string {
	out := s
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		out = replaceAllFold(out, sec, RedactedValue)
	}
	return out
}

func replaceAllFold(s, old, repl string) string {
	if old == "" || s == "" {
		return s
	}
	sRunes := []rune(s)
	oRunes := []rune(strings.ToLower(old))
	if len(oRunes) == 0 || len(oRunes) > len(sRunes) {
		return s
	}
	lRunes := make([]rune, len(sRunes))
	for i, r := range sRunes {
		lRunes[i] = unicode.ToLower(r)
	}
	var out strings.Builder
	matched := false
	for i := 0; i < len(sRunes); {
		if i+len(oRunes) <= len(sRunes) && slices.Equal(lRunes[i:i+len(oRunes)], oRunes) {
			if !matched {
				out.Grow(len(s))
				out.WriteString(string(sRunes[:i]))
				matched = true
			}
			out.WriteString(repl)
			i += len(oRunes)
			continue
		}
		if matched {
			out.WriteRune(sRunes[i])
		}
		i++
	}
	if !matched {
		return s
	}
	return out.String()
}

func isSensitiveHeaderKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "set-cookie",
		"x-api-key", "x-goog-api-key", "api-key", "apikey",
		"x-auth-token", "x-access-token", "x-secret-key", "x-session-token", "x-csrf-token":
		return true
	}
	for _, suffix := range []string{"-key", "_key", "-token", "_token", "-secret", "_secret"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return containsSensitiveToken(key)
}

func isSensitiveMetadataKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "key" {
		return true
	}
	return containsSensitiveToken(key)
}

func isSensitiveQueryKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "key", "sig", "signature":
		return true
	}
	return isSensitiveMetadataKey(key)
}

func isSensitiveJSONKeyForContext(key string, ctxKind jsonSanitizeContext) bool {
	switch ctxKind {
	case jsonCtxHeaders:
		return isSensitiveHeaderKey(key)
	case jsonCtxQuery:
		return isSensitiveQueryKey(key)
	default:
		return isSensitiveJSONKey(key)
	}
}

func isSensitiveJSONKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	lower := strings.ToLower(trimmed)
	if lower == "" {
		return false
	}
	switch lower {
	case "authorization", "proxy-authorization", "proxy_authorization",
		"cookie", "set-cookie", "set_cookie",
		"api_key", "api-key", "apikey",
		"x-api-key", "x_api_key", "x-goog-api-key", "x_goog_api_key",
		"access_token", "access-token", "accesstoken",
		"refresh_token", "refresh-token", "refreshtoken",
		"id_token", "id-token", "idtoken",
		"auth_token", "auth-token", "authtoken",
		"session_token", "session-token", "sessiontoken",
		"bearer_token", "bearer-token", "bearertoken",
		"oauth_token", "oauth-token", "oauthtoken",
		"csrf_token", "csrf-token", "xsrf_token", "xsrf-token",
		"x-auth-token", "x-access-token", "x-secret-key", "x-session-token", "x-csrf-token",
		"client_secret", "client-secret", "clientsecret",
		"api_secret", "api-secret", "apisecret",
		"secret_key", "secret-key", "secretkey",
		"private_key", "private-key", "privatekey",
		"access_key", "access-key", "accesskey",
		"secret", "password", "passwd", "pwd",
		"credential", "credentials", "token", "auth", "bearer":
		return true
	}

	for _, substr := range []string{
		"apikey", "api_key", "api-key",
		"accesstoken", "authtoken", "refreshtoken", "idtoken", "sessiontoken",
		"accesskey", "access_key", "access-key",
		"apisecret", "clientsecret", "secretkey", "privatekey",
	} {
		if strings.Contains(lower, substr) {
			return true
		}
	}

	segments := splitKeySegments(trimmed)
	if len(segments) == 0 {
		return false
	}
	for _, seg := range segments {
		switch seg {
		case "authorization", "secret", "password", "passwd", "credential", "credentials", "cookie":
			return true
		}
	}

	last := segments[len(segments)-1]
	if last == "key" && len(segments) >= 2 {
		for _, prev := range segments[:len(segments)-1] {
			switch prev {
			case "api", "access", "secret", "private", "auth", "signing", "encryption",
				"master", "client", "session", "goog", "google", "openai", "anthropic", "gemini", "x":
				return true
			}
		}
	}
	if last == "token" && len(segments) >= 2 {
		// Explicit credential modifiers take precedence over benign prefixes (e.g. cached_auth_token).
		for _, prev := range segments[:len(segments)-1] {
			switch prev {
			case "auth", "access", "refresh", "id", "session", "bearer", "oauth",
				"csrf", "xsrf", "bot", "jwt", "api", "client", "secret", "github", "gitlab", "slack", "webhook":
				return true
			}
		}
		for _, prev := range segments[:len(segments)-1] {
			switch prev {
			case "max", "min", "budget", "input", "output", "total", "prompt", "completion",
				"cache", "cached", "reasoning", "thought", "estimated", "next", "page", "cursor", "continuation":
				return false
			}
		}
		return true
	}
	return false
}

func containsSensitiveToken(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	for _, substr := range []string{
		"apikey", "api_key", "api-key",
		"accesstoken", "authtoken", "refreshtoken", "idtoken", "sessiontoken",
		"accesskey", "access_key", "access-key",
		"apisecret", "clientsecret", "secretkey", "privatekey",
	} {
		if strings.Contains(lower, substr) {
			return true
		}
	}
	for _, seg := range splitKeySegments(trimmed) {
		switch seg {
		case "auth", "authorization", "secret", "token", "password", "passwd", "credential", "credentials", "cookie":
			return true
		}
	}
	return false
}

// splitKeySegments splits a key on punctuation separators and camelCase boundaries before lowercasing.
func splitKeySegments(raw string) []string {
	runes := []rune(strings.TrimSpace(raw))
	if len(runes) == 0 {
		return nil
	}
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if r == '-' || r == '_' || r == '.' || r == '/' || r == ' ' {
			flush()
			continue
		}
		if i > 0 && len(cur) > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextIsLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}
