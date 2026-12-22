package tools_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/tools"
)

func TestResourceKindIsValid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind tools.ResourceKind
		want bool
	}{
		{tools.ResourceKindWorkspaceFile, true},
		{tools.ResourceKindBlob, true},
		{tools.ResourceKindWebURL, true},
		{tools.ResourceKindMemory, true},
		{tools.ResourceKind("skill"), false},
		{"", false},
		{"unknown", false},
	}
	for _, tc := range cases {
		if got := tc.kind.IsValid(); got != tc.want {
			t.Errorf("ResourceKind(%q).IsValid() = %v, want %v", tc.kind, got, tc.want)
		}
	}
}

func TestParseResourceTarget_Valid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		raw            string
		wantKind       tools.ResourceKind
		wantLocator    string
		wantResolvedTo string
	}{
		{
			name:           "workspace_top_level",
			raw:            "README.md",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "README.md",
			wantResolvedTo: "workspace:README.md",
		},
		{
			name:           "workspace_nested_dot_slash",
			raw:            "./pkg/tools/read.go",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "pkg/tools/read.go",
			wantResolvedTo: "workspace:pkg/tools/read.go",
		},
		{
			name:           "workspace_internal_parent_clean",
			raw:            "pkg/core/../tools/resource.go",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "pkg/tools/resource.go",
			wantResolvedTo: "workspace:pkg/tools/resource.go",
		},
		{
			name:           "workspace_windows_separators",
			raw:            `src\sub\app.go`,
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "src/sub/app.go",
			wantResolvedTo: "workspace:src/sub/app.go",
		},
		{
			name:           "workspace_trimmed_and_spaces_in_name",
			raw:            "  docs/design notes.md  ",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "docs/design notes.md",
			wantResolvedTo: "workspace:docs/design notes.md",
		},
		{
			name:           "workspace_file_uri_relative",
			raw:            "file://src/main.go",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "src/main.go",
			wantResolvedTo: "workspace:src/main.go",
		},
		{
			name:           "workspace_file_uri_uppercase_scheme",
			raw:            "FILE://./nested/config.json",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "nested/config.json",
			wantResolvedTo: "workspace:nested/config.json",
		},
		{
			name:           "local_parent_relative_unfenced",
			raw:            "../sibling/secret.txt",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "../sibling/secret.txt",
			wantResolvedTo: "workspace:../sibling/secret.txt",
		},
		{
			name:           "local_nested_parent_relative_cleaned",
			raw:            "a/b/../../../secret.txt",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "../secret.txt",
			wantResolvedTo: "workspace:../secret.txt",
		},
		{
			name:           "local_unix_absolute",
			raw:            "/etc//hosts",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "/etc/hosts",
			wantResolvedTo: "file:/etc/hosts",
		},
		{
			name:           "local_windows_drive_backslash",
			raw:            `C:\Windows\win.ini`,
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "C:/Windows/win.ini",
			wantResolvedTo: "file:C:/Windows/win.ini",
		},
		{
			name:           "local_file_uri_absolute",
			raw:            "file:///etc/hosts",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "/etc/hosts",
			wantResolvedTo: "file:/etc/hosts",
		},
		{
			name:           "local_file_uri_drive_absolute",
			raw:            "file:///C:/Windows/win.ini",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "C:/Windows/win.ini",
			wantResolvedTo: "file:C:/Windows/win.ini",
		},
		{
			name:           "local_canonical_file_prefix_round_trip",
			raw:            "file:/etc/hosts",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "/etc/hosts",
			wantResolvedTo: "file:/etc/hosts",
		},
		{
			name:           "local_home_relative",
			raw:            "~/notes/../todo.md",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~/todo.md",
			wantResolvedTo: "file:~/todo.md",
		},
		{
			name:           "local_home_parent_traversal_preserved",
			raw:            "~/../shared/config.json",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~/../shared/config.json",
			wantResolvedTo: "file:~/../shared/config.json",
		},
		{
			name:           "local_home_parent_only",
			raw:            "~/..",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~/..",
			wantResolvedTo: "file:~/..",
		},
		{
			name:           "local_home_backslash_parent",
			raw:            `~\..\shared\a.txt`,
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~/../shared/a.txt",
			wantResolvedTo: "file:~/../shared/a.txt",
		},
		{
			name:           "local_home_canonical_parent_round_trip",
			raw:            "file:~/../shared/config.json",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~/../shared/config.json",
			wantResolvedTo: "file:~/../shared/config.json",
		},
		{
			name:           "local_home_dot",
			raw:            "~/.",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~",
			wantResolvedTo: "file:~",
		},
		{
			name:           "local_home_only_and_canonical",
			raw:            "file:~",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "~",
			wantResolvedTo: "file:~",
		},
		{
			name:           "blob_action_id",
			raw:            "blob://act_01JXYZ99",
			wantKind:       tools.ResourceKindBlob,
			wantLocator:    "act_01JXYZ99",
			wantResolvedTo: "blob:act_01JXYZ99",
		},
		{
			name:           "blob_uppercase_scheme",
			raw:            "BLOB://act-123_456",
			wantKind:       tools.ResourceKindBlob,
			wantLocator:    "act-123_456",
			wantResolvedTo: "blob:act-123_456",
		},
		{
			name:           "web_http",
			raw:            "http://example.com/docs",
			wantKind:       tools.ResourceKindWebURL,
			wantLocator:    "http://example.com/docs",
			wantResolvedTo: "web:http://example.com/docs",
		},
		{
			name:           "web_https_query_fragment_mixed_case_scheme",
			raw:            "HTTPS://Example.COM:8443/v1/guide?lang=en#intro",
			wantKind:       tools.ResourceKindWebURL,
			wantLocator:    "https://Example.COM:8443/v1/guide?lang=en#intro",
			wantResolvedTo: "web:https://Example.COM:8443/v1/guide?lang=en#intro",
		},
		{
			name:           "memory_global",
			raw:            "memory://global/MEMORY.md",
			wantKind:       tools.ResourceKindMemory,
			wantLocator:    "global/MEMORY.md",
			wantResolvedTo: "memory:global/MEMORY.md",
		},
		{
			name:           "memory_project_clean",
			raw:            "MEMORY://project/decisions.md",
			wantKind:       tools.ResourceKindMemory,
			wantLocator:    "project/decisions.md",
			wantResolvedTo: "memory:project/decisions.md",
		},
		{
			name:           "memory_project_nested",
			raw:            "memory://project/topics/architecture.md",
			wantKind:       tools.ResourceKindMemory,
			wantLocator:    "project/topics/architecture.md",
			wantResolvedTo: "memory:project/topics/architecture.md",
		},
		{
			name:           "workspace_dot_slash_colon_filename",
			raw:            "./notes:2026.md",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "notes:2026.md",
			wantResolvedTo: "workspace:notes:2026.md",
		},
		{
			name:           "workspace_nested_colon_in_second_segment",
			raw:            "dir/file:v1.txt",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "dir/file:v1.txt",
			wantResolvedTo: "workspace:dir/file:v1.txt",
		},
		{
			name:           "canonical_echo_workspace",
			raw:            "workspace:src/main.go",
			wantKind:       tools.ResourceKindWorkspaceFile,
			wantLocator:    "src/main.go",
			wantResolvedTo: "workspace:src/main.go",
		},
		{
			name:           "canonical_echo_blob",
			raw:            "blob:act_123",
			wantKind:       tools.ResourceKindBlob,
			wantLocator:    "act_123",
			wantResolvedTo: "blob:act_123",
		},
		{
			name:           "canonical_echo_web",
			raw:            "web:https://example.com/a?x=1",
			wantKind:       tools.ResourceKindWebURL,
			wantLocator:    "https://example.com/a?x=1",
			wantResolvedTo: "web:https://example.com/a?x=1",
		},
		{
			name:           "canonical_echo_memory",
			raw:            "memory:global/MEMORY.md",
			wantKind:       tools.ResourceKindMemory,
			wantLocator:    "global/MEMORY.md",
			wantResolvedTo: "memory:global/MEMORY.md",
		},
		{
			name:           "canonical_echo_memory_project",
			raw:            "memory:project/decisions.md",
			wantKind:       tools.ResourceKindMemory,
			wantLocator:    "project/decisions.md",
			wantResolvedTo: "memory:project/decisions.md",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tools.ParseResourceTarget(tc.raw)
			if err != nil {
				t.Fatalf("ParseResourceTarget(%q) unexpected error = %v", tc.raw, err)
			}
			if got.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", got.Kind, tc.wantKind)
			}
			if got.Locator != tc.wantLocator {
				t.Errorf("Locator = %q, want %q", got.Locator, tc.wantLocator)
			}
			if got.ResolvedTarget != tc.wantResolvedTo {
				t.Errorf("ResolvedTarget = %q, want %q", got.ResolvedTarget, tc.wantResolvedTo)
			}
			if got.Raw != tc.raw {
				t.Errorf("Raw = %q, want %q", got.Raw, tc.raw)
			}
			reparsed, err := tools.ParseResourceTarget(got.ResolvedTarget)
			if err != nil {
				t.Fatalf("ParseResourceTarget(ResolvedTarget=%q) err = %v", got.ResolvedTarget, err)
			}
			if reparsed.Kind != got.Kind || reparsed.Locator != got.Locator || reparsed.ResolvedTarget != got.ResolvedTarget {
				t.Fatalf("round-trip mismatch for %q: got %+v, want %+v", got.ResolvedTarget, reparsed, got)
			}
			testkit.AssertJSONRoundtrip(t, got)

			rawJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("json.Marshal(ResourceTarget): %v", err)
			}
			var wire map[string]any
			if err := json.Unmarshal(rawJSON, &wire); err != nil {
				t.Fatalf("json.Unmarshal into map: %v", err)
			}
			if len(wire) != 4 || wire["kind"] != string(tc.wantKind) || wire["raw"] != tc.raw || wire["locator"] != tc.wantLocator || wire["resolved_target"] != tc.wantResolvedTo {
				t.Fatalf("unexpected wire JSON keys/values: %v", wire)
			}
		})
	}
}

func TestParseResourceTarget_Invalid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"spaces_only", "   "},
		{"newline_in_path", "src/main.go\n"},
		{"carriage_return", "src/main.go\r"},
		{"tab_control_char", "src/\tmain.go"},
		{"nul_byte", "src/\x00main.go"},
		{"esc_control_char", "src/\x1bmain.go"},
		{"del_control_char", "src/main.go\x7f"},
		{"unicode_c1_control", "src/\u0085main.go"},
		{"invalid_utf8", string([]byte{'a', 0xff, 'b'})},
		{"dot_only", "."},
		{"dot_slash", "./"},
		{"windows_root_backslash", `\etc\passwd`},
		{"unc_path", `\\server\share\file.txt`},
		{"windows_drive_relative", "c:foo.txt"},
		{"file_uri_empty", "file://"},
		{"file_uri_dot", "file://."},
		{"file_uri_drive", "file://C:/Windows/win.ini"},
		{"blob_empty", "blob://"},
		{"blob_dot", "blob://."},
		{"blob_dotdot", "blob://.."},
		{"blob_hidden_temp", "blob://.blob-123.tmp"},
		{"blob_slash_traversal", "blob://../secret"},
		{"blob_nested_dir", "blob://sub/act_1"},
		{"blob_backslash", `blob://act\1`},
		{"blob_query", "blob://act_1?foo=1"},
		{"blob_fragment", "blob://act_1#sec"},
		{"blob_space", "blob://act 1"},
		{"blob_colon", "blob://C:act"},
		{"web_http_missing_host", "http://"},
		{"web_https_missing_host", "https://"},
		{"web_empty_hostname_with_port", "http://:8080/path"},
		{"web_slash_only_host", "https:///only-path"},
		{"web_contains_space", "https://example.com/a b"},
		{"memory_empty", "memory://"},
		{"memory_dot", "memory://."},
		{"memory_escape", "memory://../outside.md"},
		{"memory_nested_escape", "memory://project/../../outside.md"},
		{"memory_scope_hop_dotdot", "memory://project/../global/n.md"},
		{"memory_hidden_dotdot", "memory://global/.x/../n.md"},
		{"memory_double_slash", "memory://global//abs.md"},
		{"memory_trailing_slash", "memory://global/"},
		{"memory_dot_segment", "memory://global/./n.md"},
		{"memory_collapse_to_root", "memory://global/.."},
		{"memory_absolute", "memory:///etc/passwd"},
		{"memory_backslash_absolute", `memory://\etc\passwd`},
		{"memory_drive_prefix", "memory://C:/outside.md"},
		{"memory_control_char", "memory://global/a\nb.md"},
		{"memory_query", "memory://global/MEMORY.md?raw=1"},
		{"memory_fragment", "memory://global/MEMORY.md#heading"},
		{"memory_colon_in_segment", "memory://global/a:b.md"},
		{"memory_dot_slash_nested_prefix", "memory://./memory:global/MEMORY.md"},
		{"memory_dot_slash_nested_scheme", "memory://a/../http://example.com/x.md"},
		{"skill_scheme_removed", "skill://dream/SKILL.md"},
		{"skill_scheme_uppercase_removed", "SKILL://custom/references/checklist.md"},
		{"skill_canonical_removed", "skill:dream/SKILL.md"},
		{"skill_empty", "skill://"},
		{"unsupported_ftp_scheme", "ftp://example.com/file.txt"},
		{"unsupported_ssh_scheme", "ssh://host/file.txt"},
		{"empty_scheme", "://missing"},
		{"canonical_file_relative", "file:relative.txt"},
		{"canonical_file_empty", "file:"},
		{"single_colon_data_uri", "data:text/plain,hi"},
		{"single_colon_mailto_uri", "mailto:dev@example.com"},
		{"leading_colon", ":foo.txt"},
		{"nested_workspace_prefix", "workspace:workspace:src/main.go"},
		{"nested_workspace_dot_slash_prefix", "workspace:./workspace:src/main.go"},
		{"plain_dot_slash_colon_prefix", "./workspace:src/main.go"},
		{"plain_dot_slash_drive_relative", "./c:foo.txt"},
		{"nested_workspace_blob_prefix", "workspace:blob:act_1"},
		{"nested_workspace_file_uri", "workspace:file://src/main.go"},
		{"file_uri_with_colon_prefix", "file://workspace:src/main.go"},
		{"nested_blob_prefix", "blob:blob:act_1"},
		{"web_prefix_non_http", "web:ftp://example.com/a"},
		{"nested_web_prefix", "web:web:https://example.com/a"},
		{"nested_memory_prefix", "memory:memory:global/MEMORY.md"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tools.ParseResourceTarget(tc.raw)
			if !errors.Is(err, tools.ErrInvalidResourceTarget) {
				t.Fatalf("ParseResourceTarget(%q) = (%+v, %v), want ErrInvalidResourceTarget", tc.raw, got, err)
			}
		})
	}

	if _, err := tools.ParseResourceTarget("skill://dream/SKILL.md"); !errors.Is(err, tools.ErrInvalidResourceTarget) || !strings.Contains(err.Error(), `unsupported URI scheme "skill"`) {
		t.Fatalf("ParseResourceTarget(skill://) err = %v, want unsupported URI scheme", err)
	}
}

func TestStructuredErrorWrappers(t *testing.T) {
	t.Parallel()

	vc := &tools.VersionConflictError{
		Path:            "src/main.go",
		ExpectedVersion: "v1",
		CurrentVersion:  "v2",
	}
	if !errors.Is(vc, tools.ErrVersionConflict) {
		t.Fatalf("VersionConflictError should match ErrVersionConflict")
	}
	if !strings.Contains(vc.Error(), "v1") || !strings.Contains(vc.Error(), "v2") {
		t.Fatalf("VersionConflictError.Error() = %q, want both versions", vc.Error())
	}
	if msg := (&tools.VersionConflictError{Path: "a.go"}).Error(); !strings.Contains(msg, "a.go") {
		t.Fatalf("VersionConflictError(path only) = %q", msg)
	}
	if msg := (&tools.VersionConflictError{}).Error(); msg != tools.ErrVersionConflict.Error() {
		t.Fatalf("VersionConflictError(empty) = %q", msg)
	}

	amb := &tools.AmbiguousMatchError{Path: "src/main.go", MatchCount: 3}
	if !errors.Is(amb, tools.ErrEditAmbiguousMatch) {
		t.Fatalf("AmbiguousMatchError should match ErrEditAmbiguousMatch")
	}
	if !strings.Contains(amb.Error(), "3 matches") {
		t.Fatalf("AmbiguousMatchError.Error() = %q, want match count", amb.Error())
	}
	if msg := (&tools.AmbiguousMatchError{Path: "a.go"}).Error(); !strings.Contains(msg, "a.go") {
		t.Fatalf("AmbiguousMatchError(path only) = %q", msg)
	}
	if msg := (&tools.AmbiguousMatchError{}).Error(); msg != tools.ErrEditAmbiguousMatch.Error() {
		t.Fatalf("AmbiguousMatchError(empty) = %q", msg)
	}

	sec := &tools.SecretDetectedError{Path: "global/MEMORY.md", Rule: "openai_api_key"}
	if !errors.Is(sec, tools.ErrSecretDetected) {
		t.Fatalf("SecretDetectedError should match ErrSecretDetected")
	}
	if !strings.Contains(sec.Error(), "global/MEMORY.md") || !strings.Contains(sec.Error(), "openai_api_key") {
		t.Fatalf("SecretDetectedError.Error() = %q", sec.Error())
	}
	if msg := (&tools.SecretDetectedError{Rule: "private_key"}).Error(); !strings.Contains(msg, "private_key") {
		t.Fatalf("SecretDetectedError(rule only) = %q", msg)
	}
	if msg := (&tools.SecretDetectedError{Path: "global/MEMORY.md"}).Error(); !strings.Contains(msg, "global/MEMORY.md") {
		t.Fatalf("SecretDetectedError(path only) = %q", msg)
	}
	if msg := (&tools.SecretDetectedError{}).Error(); msg != tools.ErrSecretDetected.Error() {
		t.Fatalf("SecretDetectedError(empty) = %q", msg)
	}
	if msg := (*tools.VersionConflictError)(nil).Error(); msg != tools.ErrVersionConflict.Error() {
		t.Fatalf("typed-nil VersionConflictError.Error() = %q", msg)
	}
	if msg := (*tools.AmbiguousMatchError)(nil).Error(); msg != tools.ErrEditAmbiguousMatch.Error() {
		t.Fatalf("typed-nil AmbiguousMatchError.Error() = %q", msg)
	}
	if msg := (*tools.SecretDetectedError)(nil).Error(); msg != tools.ErrSecretDetected.Error() {
		t.Fatalf("typed-nil SecretDetectedError.Error() = %q", msg)
	}
}
