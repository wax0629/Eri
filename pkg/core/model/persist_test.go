package model_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
)

func TestConcurrentFirstInitNeverClobbersPersistedConfigIssue90(t *testing.T) {
	t.Parallel()

	t.Run("models_registry", func(t *testing.T) {
		t.Parallel()
		for round := range 10 {
			path := filepath.Join(t.TempDir(), "models.json")
			const callers = 8
			start := make(chan struct{})
			var wg sync.WaitGroup
			errCh := make(chan error, callers+1)

			// One writer immediately initializes and persists a real provider.
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				reg, err := model.OpenModelRegistry(path)
				if err != nil {
					errCh <- fmt.Errorf("writer open: %w", err)
					return
				}
				if err := reg.UpsertProvider("openai", model.ProviderConfig{
					WireAPI: model.WireAPIOpenAIResponses,
					Models:  []model.ModelConfig{{ID: "gpt-5.2"}},
				}); err != nil {
					errCh <- fmt.Errorf("writer upsert: %w", err)
				}
			}()

			// Concurrent first-time openers must never overwrite persisted config with an empty v1 file.
			for range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if _, err := model.OpenModelRegistry(path); err != nil {
						errCh <- fmt.Errorf("reader open: %w", err)
					}
				}()
			}

			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("round %d concurrent OpenModelRegistry error: %v", round, err)
			}

			finalReg, err := model.OpenModelRegistry(path)
			if err != nil {
				t.Fatalf("round %d final OpenModelRegistry: %v", round, err)
			}
			if _, ok := finalReg.Model("openai", "gpt-5.2"); !ok {
				t.Fatalf("round %d: persisted provider openai/gpt-5.2 was clobbered by concurrent first init", round)
			}
		}
	})

	t.Run("auth_store", func(t *testing.T) {
		t.Parallel()
		for round := range 10 {
			path := filepath.Join(t.TempDir(), "auth.json")
			const callers = 8
			start := make(chan struct{})
			var wg sync.WaitGroup
			errCh := make(chan error, callers+1)

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, err := model.OpenAuthStore(path)
				if err != nil {
					errCh <- fmt.Errorf("writer open: %w", err)
					return
				}
				if err := st.SetCredential("anthropic", model.AuthCredential{
					Type: model.AuthTypeAPIKey,
					Key:  "sk-ant-concurrent-secret-9999",
				}); err != nil {
					errCh <- fmt.Errorf("writer set_credential: %w", err)
				}
			}()

			for range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if _, err := model.OpenAuthStore(path); err != nil {
						errCh <- fmt.Errorf("reader open: %w", err)
					}
				}()
			}

			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("round %d concurrent OpenAuthStore error: %v", round, err)
			}

			finalStore, err := model.OpenAuthStore(path)
			if err != nil {
				t.Fatalf("round %d final OpenAuthStore: %v", round, err)
			}
			cred, err := finalStore.Resolve("anthropic")
			if err != nil || cred.Secret != "sk-ant-concurrent-secret-9999" {
				t.Fatalf("round %d: persisted auth credential was clobbered: (%+v, %v)", round, cred, err)
			}
			if runtime.GOOS != "windows" {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("round %d: lstat auth.json: %v", round, err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("round %d: auth.json perm = %04o, want 0600", round, info.Mode().Perm())
				}
			}
		}
	})
}
