package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestEvaluateCoverageThresholds(t *testing.T) {
	t.Parallel()

	t.Run("passes when core>=80 and ext>=70 even if cmd is 0%", func(t *testing.T) {
		t.Parallel()
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 8 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 2 0",
			modulePath + "/internal/server/server.go:1.1,10.2 7 1",
			modulePath + "/internal/server/server.go:11.1,15.2 3 0",
			modulePath + "/cmd/eri/main.go:1.1,20.2 10 0",
			modulePath + "/internal/webui/embed_dev.go:1.1,10.2 5 0",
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

	t.Run("fails when pkg/ext is below 70%", func(t *testing.T) {
		t.Parallel()
		profile := strings.Join([]string{
			"mode: atomic",
			modulePath + "/pkg/core/runtime.go:1.1,10.2 9 1",
			modulePath + "/pkg/core/runtime.go:11.1,15.2 1 0",
			modulePath + "/pkg/ext/coding/fs.go:1.1,10.2 6 1",
			modulePath + "/pkg/ext/coding/fs.go:11.1,15.2 4 0",
		}, "\n")

		var out bytes.Buffer
		err := evaluate(strings.NewReader(profile), &out)
		if err == nil || !strings.Contains(err.Error(), "pkg/ext") {
			t.Fatalf("evaluate() err = %v, want ext threshold failure", err)
		}
	})
}
