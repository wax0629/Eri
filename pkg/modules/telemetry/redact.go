package telemetry

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var (
	urlUserInfoRegex = regexp.MustCompile(`(?i)(https?://)([^/@\s]+)@`)
	querySecretRegex = regexp.MustCompile(`(?i)([?&](?:key|api[-_]?key|apikey|token|access[-_]?token|refresh[-_]?token|id[-_]?token|secret|auth|sig|signature|password|passwd)=)([^&\s#"'<>]+)`)
	kvSecretRegex    = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|x-api-key|x-goog-api-key|api[-_]?key|apikey|x-auth-token|x-access-token|x-secret-key|x-session-token|access[-_]?token|refresh[-_]?token|auth[-_]?token|id[-_]?token|session[-_]?token|client[-_]?secret|api[-_]?secret|password|passwd|cookie|set-cookie)\s*([:=])\s*(?:(?:bearer|basic|token)\s+)?([^\s,;"'&<>]+)|\b(secret|token)\s*=\s*([^\s,;"'&<>]+)`)
	bearerRegex      = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/=-]{6,})`)
	basicCredRegex   = regexp.MustCompile(`(?i)\bBasic\s+([A-Za-z0-9+/]{12,}={0,2})`)
	headerSchemeRe   = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+([^\s,;"'<>]+)`)
	tokenPrefixRegex = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[0-9A-Za-z_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})`)
	pemKeyRegex      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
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

func sanitizeHeaders(src http.Header, secrets []string) (http.Header, []RedactionNote) {
	if len(src) == 0 {
		return http.Header{}, nil
	}
	// Group values under canonical keys in deterministic key order.
	rawKeys := make([]string, 0, len(src))
	for k := range src {
		rawKeys = append(rawKeys, k)
	}
	slices.Sort(rawKeys)

	grouped := make(map[string][]string, len(src))
	canonKeys := make([]string, 0, len(src))
	for _, rawKey := range rawKeys {
		trimmedKey := strings.TrimSpace(rawKey)
		if trimmedKey == "" {
			continue
		}
		canon := http.CanonicalHeaderKey(trimmedKey)
		if _, exists := grouped[canon]; !exists {
			canonKeys = append(canonKeys, canon)
		}
		grouped[canon] = append(grouped[canon], src[rawKey]...)
	}
	slices.Sort(canonKeys)

	dst := make(http.Header, len(canonKeys))
	var notes []RedactionNote

	for _, canon := range canonKeys {
		vals := grouped[canon]
		if isSensitiveHeaderKey(canon) {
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

			if isSensitiveQueryKey(key) {
				trimmedVal := strings.TrimSpace(val)
				switch trimmedVal {
				case "":
					cleanPairs = append(cleanPairs, rawKey+"="+MissingAnnotation)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + key,
						Status:   RedactionStatusMissing,
						Reason:   "missing_or_omitted",
					})
				case MissingAnnotation:
					cleanPairs = append(cleanPairs, rawKey+"="+MissingAnnotation)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + key,
						Status:   RedactionStatusMissing,
						Reason:   "omitted_by_caller",
					})
				case RedactedValue:
					cleanPairs = append(cleanPairs, rawKey+"="+RedactedValue)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + key,
						Status:   RedactionStatusRedacted,
						Reason:   "pre_redacted",
					})
				default:
					cleanPairs = append(cleanPairs, rawKey+"="+RedactedValue)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + key,
						Status:   RedactionStatusRedacted,
						Reason:   "sensitive_query_param",
					})
				}
				continue
			}

			if hasEq {
				if _, changed := scrubHeaderValue(val, secrets); changed {
					cleanPairs = append(cleanPairs, rawKey+"="+RedactedValue)
					notes = append(notes, RedactionNote{
						Location: "url.query:" + key,
						Status:   RedactionStatusRedacted,
						Reason:   "secret_value",
					})
					continue
				}
			}
			cleanPairs = append(cleanPairs, pair)
		}
		u.RawQuery = strings.Join(cleanPairs, "&")
	}

	if u.Fragment != "" {
		if _, changed := scrubHeaderValue(u.Fragment, secrets); changed || containsSensitiveToken(strings.ToLower(u.Fragment)) {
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
		if isSensitiveMetadataKey(k) {
			trimmed := strings.TrimSpace(v)
			switch trimmed {
			case "":
				dst[k] = MissingAnnotation
				notes = append(notes, RedactionNote{
					Location: "metadata:" + k,
					Status:   RedactionStatusMissing,
					Reason:   "missing_or_omitted",
				})
			case MissingAnnotation:
				dst[k] = MissingAnnotation
				notes = append(notes, RedactionNote{
					Location: "metadata:" + k,
					Status:   RedactionStatusMissing,
					Reason:   "omitted_by_caller",
				})
			case RedactedValue:
				dst[k] = RedactedValue
				notes = append(notes, RedactionNote{
					Location: "metadata:" + k,
					Status:   RedactionStatusRedacted,
					Reason:   "pre_redacted",
				})
			default:
				dst[k] = RedactedValue
				notes = append(notes, RedactionNote{
					Location: "metadata:" + k,
					Status:   RedactionStatusRedacted,
					Reason:   "sensitive_metadata",
				})
			}
			continue
		}
		clean, changed := scrubHeaderValue(v, secrets)
		dst[k] = clean
		if changed {
			notes = append(notes, RedactionNote{
				Location: "metadata:" + k,
				Status:   RedactionStatusRedacted,
				Reason:   "secret_value",
			})
		}
	}
	return dst, notes
}

func sanitizeBody(body []byte, secrets []string) ([]byte, []RedactionNote) {
	if len(body) == 0 {
		return nil, nil
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(body) {
		redacted, changed := sanitizeJSONStringsInPlace(body, secrets)
		if changed {
			// Final safety sweep in case an explicit secret spanned syntax boundaries.
			if len(secrets) > 0 {
				redacted = scrubExplicitSecretsBytes(redacted, secrets)
			}
			return redacted, []RedactionNote{{
				Location: "body",
				Status:   RedactionStatusRedacted,
				Reason:   "secret_pattern",
			}}
		}
		if len(secrets) > 0 {
			swept := scrubExplicitSecretsBytes(body, secrets)
			if !bytes.Equal(swept, body) {
				return swept, []RedactionNote{{
					Location: "body",
					Status:   RedactionStatusRedacted,
					Reason:   "explicit_secret",
				}}
			}
		}
		return bytes.Clone(body), nil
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

// sanitizeJSONStringsInPlace scans JSON string tokens and scrubs only those whose decoded
// contents match a secret pattern or explicit secret, leaving all untouched bytes verbatim.
func sanitizeJSONStringsInPlace(body []byte, secrets []string) ([]byte, bool) {
	var out bytes.Buffer
	lastFlush := 0
	changed := false

	for i := 0; i < len(body); {
		if body[i] != '"' {
			i++
			continue
		}
		end, hasEscape := scanJSONStringEnd(body, i)
		if end <= i {
			break
		}
		rawToken := body[i:end]
		var decoded string
		if !hasEscape {
			decoded = string(body[i+1 : end-1])
		} else if err := json.Unmarshal(rawToken, &decoded); err != nil {
			i = end
			continue
		}

		scrubbed, tokenChanged := scrubBodyText(decoded, secrets)
		if tokenChanged {
			if !changed {
				out.Grow(len(body))
				changed = true
			}
			out.Write(body[lastFlush:i])
			out.Write(marshalJSONStringNoEscapeHTML(scrubbed))
			lastFlush = end
		}
		i = end
	}

	if !changed {
		return body, false
	}
	out.Write(body[lastFlush:])
	return out.Bytes(), true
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

func scrubHeaderValue(val string, secrets []string) (string, bool) {
	if val == "" || val == RedactedValue || val == MissingAnnotation {
		return val, false
	}
	out, changed := scrubBodyText(val, secrets)
	replaced := headerSchemeRe.ReplaceAllStringFunc(out, func(match string) string {
		if strings.Contains(match, RedactedValue) {
			return match
		}
		idx := strings.IndexAny(match, " \t")
		if idx < 0 {
			return RedactedValue
		}
		return match[:idx] + " " + RedactedValue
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
	out = kvSecretRegex.ReplaceAllStringFunc(out, func(match string) string {
		sepIdx := strings.IndexAny(match, ":=")
		if sepIdx < 0 {
			return RedactedValue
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
			return RedactedValue
		}
		return match[:idx] + " " + RedactedValue
	})
	out = basicCredRegex.ReplaceAllStringFunc(out, func(match string) string {
		if strings.Contains(match, RedactedValue) {
			return match
		}
		idx := strings.IndexAny(match, " \t")
		if idx < 0 {
			return RedactedValue
		}
		return match[:idx] + " " + RedactedValue
	})
	out = tokenPrefixRegex.ReplaceAllString(out, RedactedValue)
	return out, out != msg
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

func scrubExplicitSecretsBytes(data []byte, secrets []string) []byte {
	out := data
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		needle := []byte(sec)
		if bytes.Contains(out, needle) {
			out = bytes.ReplaceAll(out, needle, []byte(RedactedValue))
		}
	}
	return out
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
	return containsSensitiveToken(lower)
}

func isSensitiveMetadataKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "key" {
		return true
	}
	return containsSensitiveToken(lower)
}

func isSensitiveQueryKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "key", "sig", "signature":
		return true
	}
	return isSensitiveMetadataKey(lower)
}

func containsSensitiveToken(lower string) bool {
	for _, substr := range []string{
		"apikey", "api_key", "api-key",
		"accesstoken", "authtoken", "refreshtoken", "idtoken", "sessiontoken",
		"accesskey", "access_key", "access-key",
		"apisecret", "clientsecret", "secretkey",
	} {
		if strings.Contains(lower, substr) {
			return true
		}
	}
	segments := strings.FieldsFunc(lower, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == '/' || r == ' '
	})
	for _, seg := range segments {
		switch seg {
		case "auth", "authorization", "secret", "token", "password", "passwd", "credential", "credentials", "cookie":
			return true
		}
	}
	return false
}
