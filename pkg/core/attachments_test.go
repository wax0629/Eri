package core_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

var (
	samplePNG  = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("png-payload-1")...)
	sampleJPEG = append([]byte{0xff, 0xd8, 0xff, 0xe0}, []byte("jpeg-payload-1")...)
	sampleWebP = append([]byte("RIFF\x24\x00\x00\x00WEBP"), []byte("webp-payload-1")...)
	sampleGIF  = append([]byte("GIF89a"), []byte("gif-payload-1")...)
)

type chunkedReader struct {
	data  []byte
	chunk int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.chunk, len(c.data))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

type repeatingReader struct {
	prefix    []byte
	remaining int64
	readTotal atomic.Int64
}

func (r *repeatingReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		r.remaining -= int64(n)
		r.readTotal.Add(int64(n))
		return n, nil
	}
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), r.remaining)
	clear(p[:n])
	r.remaining -= n
	r.readTotal.Add(n)
	return int(n), nil
}

type countingAttachmentReader struct {
	inner core.AttachmentReader
	reads atomic.Int32
}

func (c *countingAttachmentReader) Read(ctx context.Context, id string) ([]byte, core.AttachmentMeta, error) {
	c.reads.Add(1)
	return c.inner.Read(ctx, id)
}

func mustNewAttachmentStore(t *testing.T, dir string) *core.AttachmentStore {
	t.Helper()
	as, err := core.NewAttachmentStore(dir)
	if err != nil {
		t.Fatalf("NewAttachmentStore(%q): %v", dir, err)
	}
	return as
}

func mustSaveAttachment(t *testing.T, as *core.AttachmentStore, r io.Reader, declaredMIME string) core.AttachmentMeta {
	t.Helper()
	meta, err := as.Save(context.Background(), r, declaredMIME)
	if err != nil {
		t.Fatalf("AttachmentStore.Save(%q): %v", declaredMIME, err)
	}
	return meta
}

func TestAttachmentURIHelpers(t *testing.T) {
	t.Parallel()

	validID := strings.Repeat("a", 64)
	uri, err := core.FormatAttachmentURI(validID)
	if err != nil || uri != core.AttachmentURIPrefix+validID {
		t.Fatalf("FormatAttachmentURI = (%q, %v)", uri, err)
	}
	if parsed, err := core.ParseAttachmentURI(uri); err != nil || parsed != validID {
		t.Fatalf("ParseAttachmentURI = (%q, %v), want %q", parsed, err, validID)
	}

	for _, id := range []string{"", strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("A", 64), strings.Repeat("g", 64), "../" + strings.Repeat("a", 61)} {
		if core.IsValidAttachmentID(id) {
			t.Fatalf("IsValidAttachmentID(%q) = true, want false", id)
		}
		if _, err := core.FormatAttachmentURI(id); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("FormatAttachmentURI(%q) err = %v, want ErrInvalidInput", id, err)
		}
	}
	for _, raw := range []string{"", "https://example.com/" + validID, "ERI-ATTACHMENT://" + validID, " " + uri, uri + " ", uri + ".png", uri + "/extra", core.AttachmentURIPrefix + strings.Repeat("A", 64), core.AttachmentURIPrefix + "../secret"} {
		if _, err := core.ParseAttachmentURI(raw); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ParseAttachmentURI(%q) err = %v, want ErrInvalidInput", raw, err)
		}
	}
}

func TestAttachmentStoreSaveReadAndPermissions(t *testing.T) {
	t.Parallel()

	if _, err := core.NewAttachmentStore("   "); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("NewAttachmentStore(blank) err = %v, want ErrInvalidConfig", err)
	}

	dir := filepath.Join(t.TempDir(), "attachments")
	as := mustNewAttachmentStore(t, dir)
	ctx := context.Background()

	if _, err := as.Stat(ctx, strings.Repeat("0", 64)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat before first Save err = %v, want ErrNotFound", err)
	}

	cases := []struct {
		name     string
		payload  []byte
		declared string
		wantMIME string
		wantExt  string
	}{
		{name: "png with declared mime", payload: samplePNG, declared: "image/png", wantMIME: "image/png", wantExt: ".png"},
		{name: "jpeg with uppercase and params", payload: sampleJPEG, declared: "IMAGE/JPEG; charset=binary", wantMIME: "image/jpeg", wantExt: ".jpg"},
		{name: "webp with empty declared mime", payload: sampleWebP, declared: "", wantMIME: "image/webp", wantExt: ".webp"},
		{name: "gif89a via 1-byte chunked reader", payload: sampleGIF, declared: "image/gif", wantMIME: "image/gif", wantExt: ".gif"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var r io.Reader = bytes.NewReader(tc.payload)
			if tc.wantExt == ".gif" {
				r = &chunkedReader{data: tc.payload, chunk: 1}
			}
			meta := mustSaveAttachment(t, as, r, tc.declared)
			sum := sha256.Sum256(tc.payload)
			wantID := hex.EncodeToString(sum[:])
			if meta.ID != wantID || meta.URL != core.AttachmentURIPrefix+wantID || meta.MIME != tc.wantMIME || meta.SizeBytes != int64(len(tc.payload)) {
				t.Fatalf("meta = %+v", meta)
			}
			info, err := os.Stat(filepath.Join(dir, wantID+tc.wantExt))
			if err != nil {
				t.Fatalf("os.Stat: %v", err)
			}
			if runtime.GOOS != "windows" {
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("file perm = %o, want 0600", info.Mode().Perm())
				}
				if dirInfo, err := os.Stat(dir); err != nil || dirInfo.Mode().Perm() != 0o700 {
					t.Fatalf("dir stat = (%v, %v), want 0700", dirInfo, err)
				}
			}
			if statMeta, err := as.Stat(ctx, wantID); err != nil || statMeta != meta {
				t.Fatalf("Stat = (%+v, %v), want %+v", statMeta, err, meta)
			}
			gotBytes, readMeta, err := as.Read(ctx, wantID)
			if err != nil || readMeta != meta || !bytes.Equal(gotBytes, tc.payload) {
				t.Fatalf("Read = (%d bytes, %+v, %v)", len(gotBytes), readMeta, err)
			}
		})
	}
}

func TestAttachmentStoreMagicAndSpoofRejection(t *testing.T) {
	t.Parallel()

	as := mustNewAttachmentStore(t, filepath.Join(t.TempDir(), "attachments"))
	ctx := context.Background()
	cases := []struct {
		name     string
		payload  []byte
		declared string
	}{
		{name: "empty file", payload: nil, declared: "image/png"},
		{name: "svg disguised as png", payload: []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), declared: "image/png"},
		{name: "svg declared as svg", payload: []byte(`<svg></svg>`), declared: "image/svg+xml"},
		{name: "html disguised as jpeg", payload: []byte(`<!DOCTYPE html><html><script>alert(1)</script></html>`), declared: "image/jpeg"},
		{name: "pdf disguised as webp", payload: []byte("%PDF-1.7\n%binary"), declared: "image/webp"},
		{name: "bmp rejected", payload: []byte("BM\x36\x00\x00\x00\x00\x00\x00\x00")},
		{name: "tiff little endian rejected", payload: []byte{'I', 'I', 0x2a, 0x00, 0x08, 0x00}},
		{name: "tiff big endian rejected", payload: []byte{'M', 'M', 0x00, 0x2a, 0x00, 0x08}},
		{name: "riff wav is not webp", payload: []byte("RIFF\x24\x00\x00\x00WAVEfmt "), declared: "image/webp"},
		{name: "jpeg bytes declared as png", payload: sampleJPEG, declared: "image/png"},
		{name: "png bytes declared as gif", payload: samplePNG, declared: "image/gif"},
		{name: "truncated jpeg header", payload: []byte{0xff, 0xd8}, declared: "image/jpeg"},
		{name: "malformed content type", payload: samplePNG, declared: "image/png; bad="},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := as.Save(ctx, bytes.NewReader(tc.payload), tc.declared); !errors.Is(err, core.ErrUnsupportedMediaFormat) {
				t.Fatalf("Save err = %v, want ErrUnsupportedMediaFormat", err)
			}
		})
	}
}

func TestAttachmentStoreSizeLimitAndStreamingCutoff(t *testing.T) {
	t.Parallel()

	as := mustNewAttachmentStore(t, filepath.Join(t.TempDir(), "attachments"))
	ctx := context.Background()

	meta := mustSaveAttachment(t, as, &repeatingReader{prefix: samplePNG[:8], remaining: core.MaxAttachmentBytes}, "image/png")
	if meta.SizeBytes != core.MaxAttachmentBytes {
		t.Fatalf("SizeBytes = %d, want %d", meta.SizeBytes, core.MaxAttachmentBytes)
	}
	if _, err := as.Save(ctx, &repeatingReader{prefix: samplePNG[:8], remaining: core.MaxAttachmentBytes + 1}, "image/png"); !errors.Is(err, core.ErrAttachmentTooLarge) {
		t.Fatalf("Save(10 MiB + 1) err = %v, want ErrAttachmentTooLarge", err)
	}
	huge := &repeatingReader{prefix: samplePNG[:8], remaining: 100 * 1024 * 1024}
	if _, err := as.Save(ctx, huge, "image/png"); !errors.Is(err, core.ErrAttachmentTooLarge) {
		t.Fatalf("Save(100 MiB) err = %v, want ErrAttachmentTooLarge", err)
	}
	if read := huge.readTotal.Load(); read > core.MaxAttachmentBytes+64*1024 {
		t.Fatalf("streaming cutoff read %d bytes from 100 MiB source", read)
	}
	if entries, err := os.ReadDir(as.Dir()); err != nil || len(entries) != 1 {
		t.Fatalf("ReadDir = (%d, %v), want 1 file", len(entries), err)
	}
}

func TestAttachmentStoreIdempotentDedupConcurrent(t *testing.T) {
	t.Parallel()

	as := mustNewAttachmentStore(t, filepath.Join(t.TempDir(), "attachments"))
	ctx := context.Background()

	const workers = 12
	metas := make([]core.AttachmentMeta, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			metas[idx], errs[idx] = as.Save(ctx, bytes.NewReader(samplePNG), "image/png")
		}(i)
	}
	wg.Wait()
	for i := range workers {
		if errs[i] != nil || metas[i] != metas[0] {
			t.Fatalf("worker[%d] = (%+v, %v), want %+v", i, metas[i], errs[i], metas[0])
		}
	}
	if entries, err := os.ReadDir(as.Dir()); err != nil || len(entries) != 1 {
		t.Fatalf("ReadDir = (%d, %v), want 1 deduplicated file", len(entries), err)
	}
}

func TestAttachmentStoreSymlinkProtection(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	base := t.TempDir()
	outsideFile := filepath.Join(base, "secret.png")
	if err := os.WriteFile(outsideFile, samplePNG, 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	dir := filepath.Join(base, "attachments")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir attachments: %v", err)
	}

	sum := sha256.Sum256(samplePNG)
	id := hex.EncodeToString(sum[:])
	if err := os.Symlink(outsideFile, filepath.Join(dir, id+".png")); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}

	as := mustNewAttachmentStore(t, dir)
	ctx := context.Background()
	if _, err := as.Stat(ctx, id); err == nil {
		t.Fatalf("Stat(symlink) = nil, want error")
	}
	if _, _, err := as.Open(ctx, id); err == nil {
		t.Fatalf("Open(symlink) = nil, want error")
	}
	if _, _, err := as.Read(ctx, id); err == nil {
		t.Fatalf("Read(symlink) = nil, want error")
	}
	if _, err := as.Save(ctx, bytes.NewReader(samplePNG), "image/png"); err == nil {
		t.Fatalf("Save(over existing symlink) = nil, want error")
	}
	if _, err := as.Stat(ctx, strings.Repeat("0", 64)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat(missing) err = %v, want ErrNotFound", err)
	}
}

func TestRuntimeMediaQuotaAttachmentCheckAndTextOnlyBlock(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	customAttachments := mustNewAttachmentStore(t, filepath.Join(home, "custom-attachments"))
	if _, err := core.New(core.WithHome(home), core.WithAttachmentStore(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("WithAttachmentStore(nil) err = %v, want ErrInvalidConfig", err)
	}

	visionSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	visionSpec.Inputs = []string{"text", "image"}
	textSpec := testkit.Spec("deepseek", model.WireAPIOpenAICompletions, "deepseek-chat")
	textSpec.Inputs = []string{"text"}
	stubSpec := testkit.Spec("stub", model.WireAPIOpenAICompletions, "stub-default")

	rt, err := core.New(
		core.WithHome(home),
		core.WithAttachmentStore(customAttachments),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", visionSpec),
		core.WithModelSpec("deepseek/deepseek-chat", textSpec),
		core.WithModelSpec("stub/stub-default", stubSpec),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if rt.Attachments() != customAttachments {
		t.Fatalf("Runtime.Attachments() mismatch")
	}

	ctx := context.Background()
	defaultRT, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithDefaultModel("deepseek/deepseek-chat"),
		core.WithModelSpec("deepseek/deepseek-chat", textSpec),
	)
	if err != nil {
		t.Fatalf("core.New(default): %v", err)
	}
	t.Cleanup(func() { _ = defaultRT.Close() })
	if want := filepath.Join(defaultRT.HomeDir(), "attachments"); defaultRT.Attachments() == nil || defaultRT.Attachments().Dir() != want {
		t.Fatalf("default Attachments().Dir() = %v, want %q", defaultRT.Attachments(), want)
	}
	fallbackSess, err := defaultRT.Store().CreateSession(ctx, store.Session{Title: "default-text-fallback"})
	if err != nil {
		t.Fatalf("CreateSession(fallback): %v", err)
	}
	if _, _, err := defaultRT.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "fallback-text-only", SessionID: fallbackSess.ID,
		Blocks: []model.ContentBlock{{Type: model.BlockTypeMedia, Media: &model.Media{MIME: "image/png", Data: samplePNG}}},
	}); !errors.Is(err, core.ErrImageInputUnsupported) {
		t.Fatalf("default text-only fallback err = %v, want ErrImageInputUnsupported", err)
	}

	meta := mustSaveAttachment(t, rt.Attachments(), bytes.NewReader(samplePNG), "image/png")
	validBlock := model.ContentBlock{Type: model.BlockTypeMedia, Media: &model.Media{URL: meta.URL, MIME: meta.MIME}}
	fiveMedia := []model.ContentBlock{validBlock, validBlock, validBlock, validBlock, validBlock}
	sixMedia := append(append([]model.ContentBlock{}, fiveMedia...), validBlock)
	missingBlock := model.ContentBlock{Type: model.BlockTypeMedia, Media: &model.Media{URL: core.AttachmentURIPrefix + strings.Repeat("f", 64), MIME: "image/png"}}
	badURIBlock := model.ContentBlock{Type: model.BlockTypeMedia, Media: &model.Media{URL: "eri-attachment://not-hex", MIME: "image/png"}}

	visionSess, err := rt.Store().CreateSession(ctx, store.Session{Title: "vision", ActiveModel: "anthropic/claude-sonnet-4-5"})
	if err != nil {
		t.Fatalf("CreateSession(vision): %v", err)
	}
	textSess, err := rt.Store().CreateSession(ctx, store.Session{Title: "text", ActiveModel: "deepseek/deepseek-chat"})
	if err != nil {
		t.Fatalf("CreateSession(text): %v", err)
	}
	stubSess, err := rt.Store().CreateSession(ctx, store.Session{Title: "stub", ActiveModel: "stub/stub-default"})
	if err != nil {
		t.Fatalf("CreateSession(stub): %v", err)
	}

	t.Run("SendUserMessage enforces quota, URI validation, existence, and text-only rejection", func(t *testing.T) {
		for _, tc := range []struct {
			key, sessID string
			blocks      []model.ContentBlock
			wantErr     error
		}{
			{key: "msg-6", sessID: visionSess.ID, blocks: sixMedia, wantErr: store.ErrInvalidInput},
			{key: "msg-bad-uri", sessID: visionSess.ID, blocks: []model.ContentBlock{badURIBlock}, wantErr: store.ErrInvalidInput},
			{key: "msg-missing", sessID: visionSess.ID, blocks: []model.ContentBlock{missingBlock}, wantErr: store.ErrNotFound},
			{key: "msg-text-only", sessID: textSess.ID, blocks: []model.ContentBlock{validBlock}, wantErr: core.ErrImageInputUnsupported},
		} {
			if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
				IdempotencyKey: tc.key, SessionID: tc.sessID, Blocks: tc.blocks,
			}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("SendUserMessage(%s) err = %v, want %v", tc.key, err, tc.wantErr)
			}
		}
		if pending, err := rt.Store().ListPendingEvents(ctx, textSess.ID); err != nil || len(pending) != 0 {
			t.Fatalf("text-only rejection enqueued (%d, %v)", len(pending), err)
		}
		if _, inserted, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
			IdempotencyKey: "msg-5-ok", SessionID: visionSess.ID, Blocks: fiveMedia,
		}); err != nil || !inserted {
			t.Fatalf("5 media blocks = (%v, %v), want (true, nil)", inserted, err)
		}
		if _, inserted, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
			IdempotencyKey: "msg-stub-ok", SessionID: stubSess.ID, Blocks: []model.ContentBlock{validBlock},
		}); err != nil || !inserted {
			t.Fatalf("empty-Inputs stub = (%v, %v), want (true, nil)", inserted, err)
		}
	})

	t.Run("Steer enforces quota, existence, and text-only rejection before enqueue", func(t *testing.T) {
		for _, tc := range []struct {
			key, sessID string
			blocks      []model.ContentBlock
			wantErr     error
		}{
			{key: "steer-6", sessID: visionSess.ID, blocks: sixMedia, wantErr: store.ErrInvalidInput},
			{key: "steer-missing", sessID: visionSess.ID, blocks: []model.ContentBlock{missingBlock}, wantErr: store.ErrNotFound},
			{key: "steer-text-only", sessID: textSess.ID, blocks: []model.ContentBlock{validBlock}, wantErr: core.ErrImageInputUnsupported},
		} {
			if _, err := rt.Steer(ctx, core.SteerRequest{
				IdempotencyKey: tc.key, SessionID: tc.sessID, Blocks: tc.blocks,
			}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Steer(%s) err = %v, want %v", tc.key, err, tc.wantErr)
			}
		}
		if pending, err := rt.Store().ListPendingEvents(ctx, textSess.ID); err != nil || len(pending) != 0 {
			t.Fatalf("steer text-only rejection enqueued (%d, %v)", len(pending), err)
		}
		if res, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "steer-ok", SessionID: visionSess.ID, Blocks: []model.ContentBlock{validBlock},
		}); err != nil || res.Disposition != core.SteerQueuedNextRun {
			t.Fatalf("steer = (%+v, %v), want %q", res, err, core.SteerQueuedNextRun)
		}
	})
}

func TestContextBuilderHydrationAndFourWireProtocols(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	as := mustNewAttachmentStore(t, filepath.Join(t.TempDir(), "attachments"))
	counter := &countingAttachmentReader{inner: as}
	meta := mustSaveAttachment(t, as, bytes.NewReader(samplePNG), "image/png")
	sess, err := st.CreateSession(ctx, store.Session{Title: "multimodal"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content: []model.ContentBlock{
			{Type: model.BlockTypeText, Text: "describe this screenshot"},
			{Type: model.BlockTypeMedia, Media: &model.Media{URL: meta.URL}},
		},
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	cb, err := core.NewContextBuilder(core.ContextBuilderConfig{Store: st, Attachments: counter})
	if err != nil {
		t.Fatalf("NewContextBuilder: %v", err)
	}

	t.Run("text-only model downgrades history media with zero disk reads", func(t *testing.T) {
		textOnly := testkit.Spec("deepseek", model.WireAPIOpenAICompletions, "deepseek-chat")
		textOnly.Inputs = []string{"text"}
		req, err := cb.Build(ctx, core.BuildRequestInput{Session: sess, StepNo: 1, ModelSpec: textOnly})
		if err != nil {
			t.Fatalf("Build(text-only): %v", err)
		}
		if counter.reads.Load() != 0 {
			t.Fatalf("disk reads for text-only model = %d, want 0", counter.reads.Load())
		}
		if got := req.Messages[0].Content[1]; got.Type != model.BlockTypeText || got.Text != model.OmittedHistoryImagePlaceholder {
			t.Fatalf("downgraded block = %+v", got)
		}
	})

	t.Run("multimodal model hydrates copy for all four wire protocols without mutating SQLite", func(t *testing.T) {
		wantB64 := base64.StdEncoding.EncodeToString(samplePNG)
		wantDataURL := "data:image/png;base64," + wantB64

		var capturedMu sync.Mutex
		var capturedBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			capturedMu.Lock()
			capturedBody = string(raw)
			capturedMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			switch {
			case strings.Contains(r.URL.Path, "messages"):
				_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
			case strings.Contains(r.URL.Path, "responses"):
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n")
			case strings.Contains(r.URL.Path, "streamGenerateContent"):
				_, _ = io.WriteString(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[]}}]}\n\n")
			default:
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}
		}))
		defer srv.Close()

		protocols := []struct {
			name     string
			spec     model.ModelSpec
			provider model.Provider
			wantSub  []string
		}{
			{
				name:     "anthropic-messages",
				spec:     model.ModelSpec{Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5", Inputs: []string{"text", "image"}},
				provider: model.NewAnthropicMessagesProvider(model.WithAnthropicBaseURL(srv.URL)),
				wantSub:  []string{`"type":"base64"`, `"media_type":"image/png"`, `"data":"` + wantB64 + `"`},
			},
			{
				name:     "openai-completions",
				spec:     model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-4o", Inputs: []string{"text", "image"}},
				provider: model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{Name: "openai", BaseURL: srv.URL}),
				wantSub:  []string{`"type":"image_url"`, `"url":"` + wantDataURL + `"`},
			},
			{
				name:     "openai-responses",
				spec:     model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-5", Inputs: []string{"text", "image"}},
				provider: model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL)),
				wantSub:  []string{`"type":"input_image"`, `"image_url":"` + wantDataURL + `"`},
			},
			{
				name:     "google-gemini",
				spec:     model.ModelSpec{Provider: "google", WireAPI: model.WireAPIGoogleGemini, Model: "gemini-2.5-pro", Inputs: []string{"text", "image"}},
				provider: model.NewGeminiProvider(model.WithGeminiBaseURL(srv.URL)),
				wantSub:  []string{`"inlineData"`, `"mimeType":"image/png"`, `"data":"` + wantB64 + `"`},
			},
		}

		for _, tc := range protocols {
			t.Run(tc.name, func(t *testing.T) {
				req, err := cb.Build(ctx, core.BuildRequestInput{Session: sess, StepNo: 2, ModelSpec: tc.spec})
				if err != nil {
					t.Fatalf("Build(%s): %v", tc.name, err)
				}
				media := req.Messages[0].Content[1].Media
				if media == nil || media.URL != "" || media.MIME != "image/png" || !bytes.Equal(media.Data, samplePNG) {
					t.Fatalf("hydrated media = %+v", media)
				}
				ch, err := tc.provider.Stream(ctx, &req)
				if err != nil {
					t.Fatalf("Stream(%s): %v", tc.name, err)
				}
				for range ch {
				}
				capturedMu.Lock()
				body := capturedBody
				capturedMu.Unlock()
				for _, sub := range tc.wantSub {
					if !strings.Contains(body, sub) {
						t.Fatalf("%s wire body missing %s:\n%s", tc.name, sub, body)
					}
				}
				if strings.Contains(body, core.AttachmentURIPrefix) {
					t.Fatalf("%s wire body leaked internal attachment URI", tc.name)
				}
			})
		}

		stored, err := st.ListMessages(ctx, sess.ID)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		if pm := stored[0].Content[1].Media; pm == nil || pm.URL != meta.URL || len(pm.Data) != 0 {
			t.Fatalf("SQLite persisted media was polluted: %+v", pm)
		}
	})

	t.Run("missing reader and missing attachment surface clear errors", func(t *testing.T) {
		vision := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
		vision.Inputs = []string{"text", "image"}

		cbNoReader, err := core.NewContextBuilder(core.ContextBuilderConfig{Store: st})
		if err != nil {
			t.Fatalf("NewContextBuilder(no reader): %v", err)
		}
		if _, err := cbNoReader.Build(ctx, core.BuildRequestInput{Session: sess, StepNo: 3, ModelSpec: vision}); !errors.Is(err, core.ErrInvalidConfig) {
			t.Fatalf("Build without reader err = %v, want ErrInvalidConfig", err)
		}
		missingSess, err := st.CreateSession(ctx, store.Session{Title: "missing-att"})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: missingSess.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeMedia, Media: &model.Media{URL: core.AttachmentURIPrefix + strings.Repeat("e", 64)}}},
		}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		if _, err := cb.Build(ctx, core.BuildRequestInput{Session: missingSess, StepNo: 1, ModelSpec: vision}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Build missing attachment err = %v, want ErrNotFound", err)
		}
	})
}
