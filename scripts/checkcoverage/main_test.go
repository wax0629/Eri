package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestEvaluateCoverageThresholds(t *testing.T) {
	t.Parallel()

	t.Run("passes when core>=80 and tools/modules/internal>=70 even if excluded packages are 0%", func(t *testing.T) {
		t.Parallel()
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 8 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 2 0",
			modulePath + "/pkg/tools/read.go:1.1,10.2 7 1",
			modulePath + "/pkg/tools/read.go:11.1,15.2 3 0",
			modulePath + "/pkg/modules/workspace/fs.go:1.1,10.2 7 1",
			modulePath + "/pkg/modules/workspace/fs.go:11.1,15.2 3 0",
			modulePath + "/internal/server/server.go:1.1,10.2 7 1",
			modulePath + "/internal/server/server.go:11.1,15.2 3 0",
			modulePath + "/internal/cli/cli.go:1.1,10.2 7 1",
			modulePath + "/internal/cli/cli.go:11.1,15.2 3 0",
			modulePath + "/internal/builtin/embed.go:1.1,10.2 7 1",
			modulePath + "/internal/builtin/embed.go:11.1,15.2 3 0",
			modulePath + "/cmd/eri/main.go:1.1,20.2 10 0",
			modulePath + "/internal/webui/embed_dev.go:1.1,10.2 5 0",
			modulePath + "/evals/harness/harness.go:1.1,15.2 12 0",
			modulePath + "/evals/agent/runner.go:1.1,20.2 15 0",
		}, "\n")

		var out bytes.Buffer
		if err := evaluate(strings.NewReader(profile), &out); err != nil {
			t.Fatalf("evaluate() unexpected error: %v\noutput:\n%s", err, out.String())
		}
	})

	t.Run("fails when pkg/core is below 80%", func(t *testing.T) {
		t.Parallel()
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 7 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 3 0",
		}, "\n")

		var out bytes.Buffer
		err := evaluate(strings.NewReader(profile), &out)
		if err == nil || !strings.Contains(err.Error(), "pkg/core/...") {
			t.Fatalf("evaluate() err = %v, want core threshold failure", err)
		}
	})

	t.Run("fails when pkg/tools is below 70%", func(t *testing.T) {
		t.Parallel()
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
			modulePath + "/pkg/tools/read.go:1.1,10.2 6 1",
			modulePath + "/pkg/tools/read.go:11.1,15.2 4 0",
		}, "\n")

		var out bytes.Buffer
		err := evaluate(strings.NewReader(profile), &out)
		if err == nil || !strings.Contains(err.Error(), "pkg/{tools,modules}") {
			t.Fatalf("evaluate() err = %v, want pkg/tools threshold failure", err)
		}
	})

	t.Run("fails when pkg/modules/* is below 70%", func(t *testing.T) {
		t.Parallel()
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
			modulePath + "/pkg/modules/workspace/fs.go:1.1,10.2 6 1",
			modulePath + "/pkg/modules/workspace/fs.go:11.1,15.2 4 0",
		}, "\n")

		var out bytes.Buffer
		err := evaluate(strings.NewReader(profile), &out)
		if err == nil || !strings.Contains(err.Error(), "pkg/{tools,modules}") {
			t.Fatalf("evaluate() err = %v, want pkg/modules threshold failure", err)
		}
	})

	t.Run("aggregates pkg/tools, pkg/modules/*, and internal/{cli,server,builtin} in the 70% tier", func(t *testing.T) {
		t.Parallel()
		// internal/server: 10/10 (100%), pkg/modules/web: 10/20 (50%) -> combined 20/30 = 66.7% < 70%.
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
			modulePath + "/internal/server/server.go:1.1,10.2 10 1",
			modulePath + "/pkg/modules/web/fetch.go:1.1,10.2 10 1",
			modulePath + "/pkg/modules/web/fetch.go:11.1,20.2 10 0",
		}, "\n")

		var out bytes.Buffer
		err := evaluate(strings.NewReader(profile), &out)
		if err == nil || !strings.Contains(err.Error(), "pkg/{tools,modules}") {
			t.Fatalf("evaluate() err = %v, want combined 70%% tier failure", err)
		}
	})

	t.Run("passes weighted tier aggregation when one package is below 70% regardless of profile order", func(t *testing.T) {
		t.Parallel()
		// internal/server: 3/10 (30.0% < 70%), pkg/modules/web: 25/25 (100.0%).
		// Weighted total = 28/35 = 80.0% >= 70% (kills per-package >=70% check and unweighted average 65.0% < 70%).
		orders := []struct {
			name  string
			lines []string
		}{
			{
				name: "server_then_web",
				lines: []string{
					"mode: atomic",
					modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
					modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
					modulePath + "/internal/server/server.go:1.1,10.2 3 1",
					modulePath + "/internal/server/server.go:11.1,20.2 7 0",
					modulePath + "/pkg/modules/web/fetch.go:1.1,30.2 25 1",
				},
			},
			{
				name: "web_then_server",
				lines: []string{
					"mode: atomic",
					modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
					modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
					modulePath + "/pkg/modules/web/fetch.go:1.1,30.2 25 1",
					modulePath + "/internal/server/server.go:1.1,10.2 3 1",
					modulePath + "/internal/server/server.go:11.1,20.2 7 0",
				},
			},
		}

		for _, ord := range orders {
			t.Run(ord.name, func(t *testing.T) {
				t.Parallel()
				var out bytes.Buffer
				if err := evaluate(strings.NewReader(strings.Join(ord.lines, "\n")), &out); err != nil {
					t.Fatalf("evaluate() unexpected error: %v\noutput:\n%s", err, out.String())
				}
				if !strings.Contains(out.String(), "80.0% (28/35)") || !strings.Contains(out.String(), "PASS") {
					t.Fatalf("output missing weighted 80.0%% (28/35) PASS summary:\n%s", out.String())
				}
			})
		}
	})

	t.Run("fails closed on unclassified package so renamed or bare root packages cannot escape coverage", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			file    string
			wantPkg string
		}{
			{
				name:    "legacy_pkg_ext",
				file:    modulePath + "/pkg/ext/coding/fs.go:1.1,10.2 10 1",
				wantPkg: "pkg/ext/coding",
			},
			{
				name:    "bare_pkg_modules_root",
				file:    modulePath + "/pkg/modules/orphan.go:1.1,5.2 5 1",
				wantPkg: "pkg/modules",
			},
			{
				name:    "evals_prefix_spoof",
				file:    modulePath + "/evals_fake/foo.go:1.1,5.2 3 1",
				wantPkg: "evals_fake",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				profile := strings.Join([]string{
					"mode: atomic",
					modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
					modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
					tc.file,
				}, "\n")

				var out bytes.Buffer
				err := evaluate(strings.NewReader(profile), &out)
				if err == nil || !strings.Contains(err.Error(), "unclassified packages") || !strings.Contains(err.Error(), tc.wantPkg) {
					t.Fatalf("evaluate() err = %v, want unclassified package error for %s", err, tc.wantPkg)
				}
			})
		}
	})
}
