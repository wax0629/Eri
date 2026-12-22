package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// CapabilityModule is the runtime capability identifier declared by pkg/modules/knowledge.
const CapabilityModule = "pkg/modules/knowledge"

var (
	// ErrInvalidConfig indicates an invalid Module, FileMemoryStore, or ModuleOption configuration.
	ErrInvalidConfig = errors.New("knowledge: invalid configuration")
	// ErrInvalidInput indicates a missing, malformed, or out-of-range request argument.
	ErrInvalidInput = errors.New("knowledge: invalid input")
	// ErrInvalidPath indicates a memory path violates .md, relative, hidden, or traversal rules.
	ErrInvalidPath = errors.New("knowledge: invalid memory path")
	// ErrNoProject indicates project-scoped memory was requested without an associated project_id.
	ErrNoProject = errors.New("knowledge: session has no associated project; use memory://global/... instead")
	// ErrNotFound indicates the requested memory file does not exist.
	ErrNotFound = errors.New("knowledge: memory file not found")
	// ErrAlreadyExists indicates a create-only write targeted an existing memory file.
	ErrAlreadyExists = errors.New("knowledge: memory file already exists")
	// ErrVersionConflict indicates an optimistic-lock expected_version mismatch (#5 §3.2 #8).
	ErrVersionConflict = errors.New("knowledge: memory version conflict")
	// ErrEditTargetNotFound indicates Edit could not locate OldText in the target memory file.
	ErrEditTargetNotFound = errors.New("knowledge: edit target text not found")
	// ErrEditTargetAmbiguous indicates Edit matched OldText multiple times without ReplaceAll.
	ErrEditTargetAmbiguous = errors.New("knowledge: edit target text matched multiple locations")
	// ErrSecretDetected indicates memory content matched a plaintext secret pattern or known key.
	ErrSecretDetected = errors.New("knowledge: plaintext secret detected in memory content")
)

// VersionConflictError wraps ErrVersionConflict with current on-disk state and optional conflict draft path.
type VersionConflictError struct {
	Scope                                                                       MemoryScope
	RelPath, ExpectedVersion, CurrentVersion, CurrentContent, ConflictDraftPath string
	Missing                                                                     bool
}

// Error formats a human-readable version conflict message without echoing file content.
func (e *VersionConflictError) Error() string {
	if e == nil {
		return ErrVersionConflict.Error()
	}
	target := e.RelPath
	if e.Scope != "" && target != "" {
		target = FormatMemoryURI(e.Scope, target)
	}
	switch {
	case e.Missing && e.ExpectedVersion != "":
		return fmt.Sprintf("%s: %s does not exist (expected %s)", ErrVersionConflict, target, e.ExpectedVersion)
	case e.ExpectedVersion == "" && e.CurrentVersion != "":
		return fmt.Sprintf("%s: %s already exists (expected_version required, current %s)", ErrVersionConflict, target, e.CurrentVersion)
	case e.ExpectedVersion != "" && e.CurrentVersion != "":
		return fmt.Sprintf("%s: %s version mismatch (expected %s, current %s)", ErrVersionConflict, target, e.ExpectedVersion, e.CurrentVersion)
	default:
		return fmt.Sprintf("%s: %s", ErrVersionConflict, target)
	}
}

// Unwrap allows errors.Is(err, ErrVersionConflict) to match VersionConflictError.
func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

// SecretDetectedError wraps ErrSecretDetected with the matched rule name and never echoes plaintext secrets.
type SecretDetectedError struct{ Rule string }

// Error formats a redacted error message naming only the matched rule.
func (e *SecretDetectedError) Error() string {
	if e == nil || strings.TrimSpace(e.Rule) == "" {
		return ErrSecretDetected.Error()
	}
	return fmt.Sprintf("%s (rule=%s): store environment variable names instead of plaintext credentials", ErrSecretDetected, e.Rule)
}

// Unwrap allows errors.Is(err, ErrSecretDetected) to match SecretDetectedError.
func (e *SecretDetectedError) Unwrap() error { return ErrSecretDetected }

// ContentVersion returns the canonical "sha256:<hex>" version fingerprint for data.
func ContentVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// KnownSecretsFunc returns known real provider secrets for exact literal matching.
type KnownSecretsFunc func() []string

var builtinSecretRules = []struct {
	name    string
	pattern *regexp.Regexp
}{
	{"private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"provider_sk_key", regexp.MustCompile(`sk-(?:ant|proj|live|test)-[A-Za-z0-9_-]{16,}`)},
	{"github_token", regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`)},
	{"github_pat", regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)},
	{"google_api_key", regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`)},
	{"aws_access_key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"bearer_token", regexp.MustCompile(`(?i)authorization\s*:\s*bearer\s+[A-Za-z0-9._-]{20,}`)},
	{"url_credentials", regexp.MustCompile(`https?://[^/\s:@]+:[^/\s@]+@`)},
}

const minKnownSecretLen = 8

type secretDetector struct {
	staticSecrets []string
	dynamicFn     KnownSecretsFunc
}

func normalizeKnownSecret(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < minKnownSecretLen || (strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && !strings.Contains(s[2:len(s)-1], "}")) {
		return "", false
	}
	return s, true
}

func newSecretDetector(staticSecrets []string, dynamicFn KnownSecretsFunc) *secretDetector {
	var cleaned []string
	for _, s := range staticSecrets {
		if norm, ok := normalizeKnownSecret(s); ok {
			cleaned = append(cleaned, norm)
		}
	}
	return &secretDetector{staticSecrets: cleaned, dynamicFn: dynamicFn}
}

func (d *secretDetector) check(content string) error {
	if content == "" {
		return nil
	}
	for _, rule := range builtinSecretRules {
		if rule.pattern.MatchString(content) {
			return &SecretDetectedError{Rule: rule.name}
		}
	}
	if d == nil {
		return nil
	}
	for _, s := range d.staticSecrets {
		if strings.Contains(content, s) {
			return &SecretDetectedError{Rule: "known_secret"}
		}
	}
	if d.dynamicFn != nil {
		for _, s := range d.dynamicFn() {
			if norm, ok := normalizeKnownSecret(s); ok && strings.Contains(content, norm) {
				return &SecretDetectedError{Rule: "known_secret"}
			}
		}
	}
	return nil
}
