package model

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// CurrentReplayVersion is the JSONL schema version emitted by RecordingProvider.
	CurrentReplayVersion = 1

	defaultReplayProviderName = "replay"
	redactedValue             = "[REDACTED]"
	maxReplayLineBytes        = 32 << 20 // 32 MiB upper bound per JSONL turn record
)

var (
	// ErrNilUpstreamProvider indicates RecordingProvider was constructed with a nil upstream Provider.
	ErrNilUpstreamProvider = errors.New("recording provider requires non-nil upstream provider")
	// ErrNilReplayWriter indicates RecordingProvider was constructed with a nil io.Writer.
	ErrNilReplayWriter = errors.New("recording provider requires non-nil writer")
	// ErrUpstreamNilStream indicates a wrapped Provider.Stream returned both a nil channel and a nil error.
	ErrUpstreamNilStream = errors.New("upstream provider returned nil stream channel")
	// ErrInvalidReplayRecord indicates malformed, unsupported, or schema-invalid JSONL replay data.
	ErrInvalidReplayRecord = errors.New("invalid replay JSONL record")
	// ErrReplayExhausted indicates ReplayProvider has no remaining scripted turns to replay.
	ErrReplayExhausted = errors.New("replay script exhausted")
	// ErrReplayStreamError matches errors synthesized from a recorded or scripted StreamError string.
	ErrReplayStreamError = errors.New("replayed pre-stream error")
)

var (
	urlUserInfoRegex = regexp.MustCompile(`(?i)(https?://)([^/@\s]+)@`)
	kvSecretRegex    = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|x-api-key|x-goog-api-key|api[-_]?key|x-auth-token|x-access-token|access[-_]?token|refresh[-_]?token|auth[-_]?token|id[-_]?token|session[-_]?token|client[-_]?secret|api[-_]?secret|password|passwd)\s*([:=])\s*(?:(?:bearer|basic|token)\s+)?([^\s,;"'&<>]+)|\b(secret|token)\s*=\s*([^\s,;"'&<>]+)`)
	queryKeyRegex    = regexp.MustCompile(`(?i)([?&](?:key|api[-_]?key|token|access[-_]?token|secret|auth|sig|signature)=)([^&\s#]+)`)
	authSchemeRegex  = regexp.MustCompile(`(?i)\b(bearer|basic)\s+([^\s,;"'<>]+)`)
	tokenPrefixRegex = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[0-9A-Za-z_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})`)
)

// RecordedRequest captures a sanitized, non-sensitive summary of a GenerateRequest.
// Credentials, Authorization/API-key headers, URL userinfo/query secrets, and sensitive
// metadata entries are strictly redacted before persistence.
type RecordedRequest struct {
	Provider      string            `json:"provider,omitempty"`
	Model         string            `json:"model,omitempty"`
	WireAPI       WireAPI           `json:"wire_api,omitempty"`
	BaseURL       string            `json:"base_url,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	ThinkingLevel ThinkingLevel     `json:"thinking_level,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Temperature   *float64          `json:"temperature,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	SystemBytes   int               `json:"system_bytes,omitempty"`
	SystemSHA256  string            `json:"system_sha256,omitempty"`
	MessageCount  int               `json:"message_count"`
	MessageRoles  []Role            `json:"message_roles,omitempty"`
	ToolNames     []string          `json:"tool_names,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// Clone returns a deep copy of r, or nil if r is nil.
func (r *RecordedRequest) Clone() *RecordedRequest {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Headers = cloneMap(r.Headers)
	cp.Temperature = clonePtr(r.Temperature)
	cp.StopSequences = cloneSlice(r.StopSequences)
	cp.MessageRoles = cloneSlice(r.MessageRoles)
	cp.ToolNames = cloneSlice(r.ToolNames)
	cp.Metadata = cloneMap(r.Metadata)
	return &cp
}

// ReplayTurn represents one recorded or scripted Provider.Stream invocation.
// One ReplayTurn corresponds to one JSON line in a replay JSONL file.
type ReplayTurn struct {
	Version      int              `json:"version,omitempty"`
	Turn         int              `json:"turn,omitempty"`
	RecordedAt   *time.Time       `json:"recorded_at,omitempty"`
	Provider     string           `json:"provider,omitempty"`
	Request      *RecordedRequest `json:"request,omitempty"`
	Events       []StreamEvent    `json:"events,omitempty"`
	StreamError  string           `json:"stream_error,omitempty"`
	CutAfter     int              `json:"cut_after,omitempty"`
	InitialDelay time.Duration    `json:"initial_delay_ns,omitempty"`
	EventDelay   time.Duration    `json:"event_delay_ns,omitempty"`

	// Err lets in-memory scripts return a specific error value from Stream(ctx, req)
	// before any channel is created (preserving errors.Is / errors.As matching).
	// When non-nil, Err takes precedence over StreamError.
	Err error `json:"-"`
}

// Clone returns a deep copy of t with independent Events, Request, and RecordedAt data.
func (t ReplayTurn) Clone() ReplayTurn {
	cp := t
	cp.RecordedAt = clonePtr(t.RecordedAt)
	cp.Request = t.Request.Clone()
	if t.Events != nil {
		cp.Events = make([]StreamEvent, len(t.Events))
		for i := range t.Events {
			cp.Events[i] = t.Events[i].Clone()
		}
	}
	return cp
}

// ReplayCall records an invocation received by ReplayProvider.Stream for test assertions.
type ReplayCall struct {
	TurnIndex int
	Request   *GenerateRequest
}

// Clone returns a deep copy of c.
func (c ReplayCall) Clone() ReplayCall {
	return ReplayCall{
		TurnIndex: c.TurnIndex,
		Request:   c.Request.Clone(),
	}
}

// RecordingOption configures a RecordingProvider decorator.
type RecordingOption func(*RecordingProvider)

// WithRecordingClock overrides the timestamp source used for RecordedAt (defaults to time.Now().UTC).
func WithRecordingClock(now func() time.Time) RecordingOption {
	return func(r *RecordingProvider) {
		if now != nil {
			r.now = now
		}
	}
}

// WithRedactedSecrets registers explicit plaintext secret values that must always be scrubbed
// from recorded request fields, URLs, metadata, and error text.
func WithRedactedSecrets(secrets ...string) RecordingOption {
	return func(r *RecordingProvider) {
		for _, s := range secrets {
			if s != "" {
				r.secrets = append(r.secrets, s)
			}
		}
	}
}

// WithRecordingAppend opens the destination file in append mode instead of truncating it
// when creating a file-backed RecordingProvider.
func WithRecordingAppend() RecordingOption {
	return func(r *RecordingProvider) {
		r.appendMode = true
	}
}

// RecordingProvider wraps an upstream Provider, transparently forwarding StreamEvents while
// writing sanitized request summaries and complete event sequences in JSONL format.
type RecordingProvider struct {
	upstream   Provider
	w          io.Writer
	file       *os.File
	now        func() time.Time
	secrets    []string
	appendMode bool

	mu       sync.Mutex
	turnSeq  int
	closed   bool
	writeErr error
}

// NewRecordingProvider creates a RecordingProvider that forwards calls to upstream and writes
// sanitized JSONL turn records to w. The caller retains ownership of closing w if needed.
func NewRecordingProvider(upstream Provider, w io.Writer, opts ...RecordingOption) (*RecordingProvider, error) {
	if upstream == nil {
		return nil, ErrNilUpstreamProvider
	}
	if w == nil {
		return nil, ErrNilReplayWriter
	}
	r := &RecordingProvider{
		upstream: upstream,
		w:        w,
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r, nil
}

// NewRecordingProviderFile creates a RecordingProvider that writes sanitized JSONL turn records
// to path (initializing parent directories with 0700 and the output file with 0600 permissions).
// Call Close when finished to flush and close the underlying file handle.
func NewRecordingProviderFile(upstream Provider, path string, opts ...RecordingOption) (*RecordingProvider, error) {
	if upstream == nil {
		return nil, ErrNilUpstreamProvider
	}
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: empty recording file path", ErrInvalidReplayRecord)
	}

	r := &RecordingProvider{
		upstream: upstream,
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}

	f, err := openPrivateReplayFile(cleanPath, r.appendMode)
	if err != nil {
		return nil, err
	}
	r.file = f
	r.w = f
	return r, nil
}

// Name returns the wrapped upstream provider's name.
func (r *RecordingProvider) Name() string {
	if r == nil || r.upstream == nil {
		return ""
	}
	return r.upstream.Name()
}

// Stream delegates to the wrapped Provider, forwards all StreamEvents untouched to the caller,
// and writes a redacted JSONL turn record before closing the returned channel.
func (r *RecordingProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if r == nil || r.upstream == nil {
		return nil, ErrNilUpstreamProvider
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	r.turnSeq++
	turnNum := r.turnSeq
	r.mu.Unlock()

	startedAt := r.now().UTC()
	reqSummary := sanitizeRequestSummary(req, r.secrets)
	providerName := r.upstream.Name()

	upstreamCh, err := r.upstream.Stream(ctx, req)
	if err != nil {
		r.writeTurn(ReplayTurn{
			Version:     CurrentReplayVersion,
			Turn:        turnNum,
			RecordedAt:  &startedAt,
			Provider:    providerName,
			Request:     reqSummary,
			StreamError: sanitizeErrorText(err.Error(), r.secrets),
		})
		return nil, err
	}
	if upstreamCh == nil {
		r.writeTurn(ReplayTurn{
			Version:     CurrentReplayVersion,
			Turn:        turnNum,
			RecordedAt:  &startedAt,
			Provider:    providerName,
			Request:     reqSummary,
			StreamError: ErrUpstreamNilStream.Error(),
		})
		return nil, ErrUpstreamNilStream
	}

	out := make(chan StreamEvent)
	go func() {
		defer close(out)
		var events []StreamEvent
		defer func() {
			r.writeTurn(ReplayTurn{
				Version:    CurrentReplayVersion,
				Turn:       turnNum,
				RecordedAt: &startedAt,
				Provider:   providerName,
				Request:    reqSummary,
				Events:     events,
			})
		}()

		for {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-upstreamCh:
				if !ok {
					return
				}
				events = append(events, r.sanitizeEvent(ev))
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case out <- ev:
				}
			}
		}
	}()
	return out, nil
}

// WriteError returns the first error encountered while writing JSONL records, if any.
func (r *RecordingProvider) WriteError() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writeErr
}

// Close closes the owned recording file (if created via NewRecordingProviderFile) and returns
// any accumulated write or close errors. Calling Close multiple times is safe.
func (r *RecordingProvider) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return r.writeErr
	}
	r.closed = true

	var closeErr error
	if r.file != nil {
		syncErr := r.file.Sync()
		fileCloseErr := r.file.Close()
		closeErr = errors.Join(syncErr, fileCloseErr)
		r.file = nil
	}
	return errors.Join(r.writeErr, closeErr)
}

func (r *RecordingProvider) writeTurn(turn ReplayTurn) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(turn); err != nil {
		r.recordWriteError(fmt.Errorf("encode replay turn %d: %w", turn.Turn, err))
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.w == nil {
		return
	}
	if _, err := r.w.Write(buf.Bytes()); err != nil {
		r.recordWriteErrorLocked(fmt.Errorf("write replay turn %d: %w", turn.Turn, err))
	}
}

func (r *RecordingProvider) recordWriteError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordWriteErrorLocked(err)
}

func (r *RecordingProvider) recordWriteErrorLocked(err error) {
	if r.writeErr == nil && err != nil {
		r.writeErr = err
	}
}

func (r *RecordingProvider) sanitizeEvent(ev StreamEvent) StreamEvent {
	cp := ev.Clone()
	if cp.Error != "" {
		cp.Error = sanitizeErrorText(cp.Error, r.secrets)
	}
	if len(r.secrets) > 0 {
		if cp.Delta != "" {
			cp.Delta = scrubExplicitSecrets(cp.Delta, r.secrets)
		}
		if len(cp.ToolInput) > 0 {
			scrubbed := scrubExplicitSecrets(string(cp.ToolInput), r.secrets)
			if scrubbed != string(cp.ToolInput) {
				cp.ToolInput = json.RawMessage(scrubbed)
			}
		}
	}
	return cp
}

// ReplayOption configures a ReplayProvider.
type ReplayOption func(*ReplayProvider)

// WithReplayName sets the name returned by ReplayProvider.Name (defaults to "replay").
func WithReplayName(name string) ReplayOption {
	return func(p *ReplayProvider) {
		if strings.TrimSpace(name) != "" {
			p.name = name
		}
	}
}

// WithInitialDelay sets a default pre-first-event (or pre-error) delay for turns that do not
// specify their own InitialDelay.
func WithInitialDelay(d time.Duration) ReplayOption {
	return func(p *ReplayProvider) {
		if d > 0 {
			p.initialDelay = d
		}
	}
}

// WithEventDelay sets a default inter-event delay between streamed events for turns that do not
// specify their own EventDelay.
func WithEventDelay(d time.Duration) ReplayOption {
	return func(p *ReplayProvider) {
		if d > 0 {
			p.eventDelay = d
		}
	}
}

// WithReplayLoop enables cyclic wrap-around replay once all turns have been consumed.
// By default, ReplayProvider returns ErrReplayExhausted after the final turn.
func WithReplayLoop(loop bool) ReplayOption {
	return func(p *ReplayProvider) {
		p.loop = loop
	}
}

// ReplayProvider deterministically replays scripted or JSONL-recorded turns with zero network
// or token cost, supporting multi-turn sequencing, delay/fault injection, and ctx cancellation.
type ReplayProvider struct {
	name         string
	turns        []ReplayTurn
	initialDelay time.Duration
	eventDelay   time.Duration
	loop         bool

	mu    sync.Mutex
	next  int
	calls []ReplayCall
}

// NewReplayProvider builds a ReplayProvider from an in-memory sequence of ReplayTurns.
func NewReplayProvider(turns []ReplayTurn, opts ...ReplayOption) *ReplayProvider {
	cloned := make([]ReplayTurn, len(turns))
	for i := range turns {
		cloned[i] = turns[i].Clone()
	}
	p := &ReplayProvider{
		name:  defaultReplayProviderName,
		turns: cloned,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// NewReplayProviderFromReader parses JSONL turns from r and constructs a ReplayProvider.
func NewReplayProviderFromReader(r io.Reader, opts ...ReplayOption) (*ReplayProvider, error) {
	turns, err := ParseReplayJSONL(r)
	if err != nil {
		return nil, err
	}
	return NewReplayProvider(turns, opts...), nil
}

// NewReplayProviderFromFile loads JSONL turns from path and constructs a ReplayProvider.
func NewReplayProviderFromFile(path string, opts ...ReplayOption) (*ReplayProvider, error) {
	turns, err := ReadReplayFile(path)
	if err != nil {
		return nil, err
	}
	return NewReplayProvider(turns, opts...), nil
}

// Name returns the configured provider name (defaults to "replay").
func (p *ReplayProvider) Name() string {
	if p == nil || p.name == "" {
		return defaultReplayProviderName
	}
	return p.name
}

// Stream replays the next scripted turn as a StreamEvent channel, respecting ctx.Done()
// immediately both during injected delays and while delivering events.
func (p *ReplayProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if p == nil {
		return nil, ErrReplayExhausted
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	if len(p.turns) == 0 || (!p.loop && p.next >= len(p.turns)) {
		total := len(p.turns)
		nextIdx := p.next
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: no turn available at index %d (total %d)", ErrReplayExhausted, nextIdx, total)
	}
	idx := p.next
	if p.loop {
		idx = p.next % len(p.turns)
	}
	p.next++
	turn := p.turns[idx].Clone()
	p.calls = append(p.calls, ReplayCall{
		TurnIndex: idx,
		Request:   req.Clone(),
	})
	p.mu.Unlock()

	initialDelay := p.initialDelay
	if turn.InitialDelay > 0 {
		initialDelay = turn.InitialDelay
	}
	eventDelay := p.eventDelay
	if turn.EventDelay > 0 {
		eventDelay = turn.EventDelay
	}

	if turn.Err != nil || turn.StreamError != "" {
		if !sleepWithContext(ctx, initialDelay) {
			return nil, ctx.Err()
		}
		if turn.Err != nil {
			return nil, turn.Err
		}
		return nil, fmt.Errorf("%w: %s", ErrReplayStreamError, turn.StreamError)
	}

	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)
		if !sleepWithContext(ctx, initialDelay) {
			return
		}
		limit := len(turn.Events)
		if turn.CutAfter > 0 && turn.CutAfter < limit {
			limit = turn.CutAfter
		}
		for i := 0; i < limit; i++ {
			if i > 0 && !sleepWithContext(ctx, eventDelay) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			ev := turn.Events[i].Clone()
			select {
			case <-ctx.Done():
				return
			case ch <- ev:
			}
		}
	}()
	return ch, nil
}

// Remaining returns the number of unconsumed turns (in loop mode, returns len(turns)).
func (p *ReplayProvider) Remaining() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.turns) == 0 {
		return 0
	}
	if p.loop {
		return len(p.turns)
	}
	if p.next >= len(p.turns) {
		return 0
	}
	return len(p.turns) - p.next
}

// Calls returns deep copies of all GenerateRequests received by Stream in invocation order.
func (p *ReplayProvider) Calls() []ReplayCall {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ReplayCall, len(p.calls))
	for i := range p.calls {
		out[i] = p.calls[i].Clone()
	}
	return out
}

// Reset rewinds the replay cursor to turn 0 and clears recorded call history.
func (p *ReplayProvider) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = 0
	p.calls = nil
}

// ParseReplayJSONL decodes JSONL turn records from r, skipping blank lines and validating
// schema versions, event types, stop reasons, and usage invariants.
func ParseReplayJSONL(r io.Reader) ([]ReplayTurn, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: reader is nil", ErrInvalidReplayRecord)
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxReplayLineBytes)

	var turns []ReplayTurn
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var turn ReplayTurn
		if err := unmarshalJSONObject(raw, &turn); err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidReplayRecord, lineNo, err)
		}
		if err := validateReplayTurn(turn); err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidReplayRecord, lineNo, err)
		}
		turns = append(turns, turn)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%w: scan JSONL: %w", ErrInvalidReplayRecord, err)
	}
	return turns, nil
}

// ReadReplayFile reads and validates JSONL replay turns from path.
func ReadReplayFile(path string) ([]ReplayTurn, error) {
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: empty replay file path", ErrInvalidReplayRecord)
	}
	// #nosec G304 -- caller explicitly selects replay fixture path for offline playback.
	f, err := os.Open(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("open replay file %s: %w", cleanPath, err)
	}
	defer func() { _ = f.Close() }()
	return ParseReplayJSONL(f)
}

func validateReplayTurn(turn ReplayTurn) error {
	if turn.Version != 0 && turn.Version != CurrentReplayVersion {
		return fmt.Errorf("unsupported version %d", turn.Version)
	}
	if turn.CutAfter < 0 {
		return fmt.Errorf("negative cut_after %d", turn.CutAfter)
	}
	if turn.InitialDelay < 0 || turn.EventDelay < 0 {
		return errors.New("negative replay delay")
	}
	for i, ev := range turn.Events {
		if !ev.Type.IsValid() {
			return fmt.Errorf("event[%d] has invalid type %q", i, ev.Type)
		}
		if ev.StopReason != "" && !ev.StopReason.IsValid() {
			return fmt.Errorf("event[%d] has invalid stop_reason %q", i, ev.StopReason)
		}
		if ev.Usage != nil && !ev.Usage.IsValid() {
			return fmt.Errorf("event[%d] has invalid 5-bucket usage", i)
		}
	}
	return nil
}

func openPrivateReplayFile(cleanPath string, appendMode bool) (*os.File, error) {
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, privateDirPerm); err != nil {
		return nil, fmt.Errorf("create recording directory %s: %w", dir, err)
	}
	if info, err := os.Lstat(cleanPath); err == nil {
		if err := validateRegularNonSymlink(cleanPath, info); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat recording file %s: %w", cleanPath, err)
	}

	flags := os.O_CREATE | os.O_WRONLY
	if appendMode {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	// #nosec G304 -- path is verified via Lstat non-symlink check and opened with 0600 permissions.
	f, err := os.OpenFile(cleanPath, flags, privateFilePerm)
	if err != nil {
		return nil, fmt.Errorf("open recording file %s: %w", cleanPath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat opened recording file %s: %w", cleanPath, err)
	}
	if err := validateRegularNonSymlink(cleanPath, info); err != nil {
		_ = f.Close()
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != privateFilePerm {
		if err := f.Chmod(privateFilePerm); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("%w: chmod 0600 %s: %w", ErrInsecureCredentialFile, cleanPath, err)
		}
	}
	return f, nil
}

func validateRegularNonSymlink(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s must not be a symlink", ErrInsecureCredentialFile, path)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: %s is a directory", ErrInsecureCredentialFile, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s must be a regular file", ErrInsecureCredentialFile, path)
	}
	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	if ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func sanitizeRequestSummary(req *GenerateRequest, secrets []string) *RecordedRequest {
	if req == nil {
		return nil
	}
	summary := &RecordedRequest{
		Provider:      req.Model.Provider,
		Model:         req.Model.Model,
		WireAPI:       req.Model.WireAPI,
		BaseURL:       sanitizeBaseURL(req.Model.BaseURL, secrets),
		ThinkingLevel: req.ThinkingLevel,
		MaxTokens:     req.MaxTokens,
		Temperature:   clonePtr(req.Temperature),
		StopSequences: cloneSlice(req.StopSequences),
		SystemBytes:   len(req.System),
		MessageCount:  len(req.Messages),
		Metadata:      sanitizeStringMap(req.Metadata, secrets, isSensitiveMetadataKey),
	}
	if req.Model.Compat != nil {
		summary.Headers = sanitizeStringMap(req.Model.Compat.Headers, secrets, isSensitiveHeaderKey)
	}
	if req.System != "" {
		sum := sha256.Sum256([]byte(req.System))
		summary.SystemSHA256 = hex.EncodeToString(sum[:])
	}
	if len(req.Messages) > 0 {
		roles := make([]Role, len(req.Messages))
		for i := range req.Messages {
			roles[i] = req.Messages[i].Role
		}
		summary.MessageRoles = roles
	}
	if len(req.Tools) > 0 {
		names := make([]string, len(req.Tools))
		for i := range req.Tools {
			names[i] = req.Tools[i].Name
		}
		summary.ToolNames = names
	}
	return summary
}

func sanitizeBaseURL(raw string, secrets []string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return sanitizeErrorText(trimmed, secrets)
	}
	u.User = nil
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			u.RawQuery = "redacted=1"
		} else {
			for k, vals := range q {
				if isSensitiveQueryKey(k) || anySecretValue(vals, secrets) {
					q.Set(k, "REDACTED")
				}
			}
			u.RawQuery = q.Encode()
		}
	}
	if u.Fragment != "" && (looksLikeSecretValue(u.Fragment, secrets) || containsSensitiveToken(u.Fragment)) {
		u.Fragment = "REDACTED"
	}
	return scrubExplicitSecrets(u.String(), secrets)
}

func sanitizeStringMap(src map[string]string, secrets []string, keyCheck func(string) bool) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		if keyCheck(k) || looksLikeSecretValue(v, secrets) {
			dst[k] = redactedValue
			continue
		}
		dst[k] = sanitizeErrorText(v, secrets)
	}
	return dst
}

func sanitizeErrorText(msg string, secrets []string) string {
	if msg == "" {
		return ""
	}
	out := scrubExplicitSecrets(msg, secrets)
	out = urlUserInfoRegex.ReplaceAllString(out, "${1}"+redactedValue+"@")
	out = queryKeyRegex.ReplaceAllString(out, "${1}"+redactedValue)
	out = kvSecretRegex.ReplaceAllStringFunc(out, func(match string) string {
		sepIdx := strings.IndexAny(match, ":=")
		if sepIdx < 0 {
			return redactedValue
		}
		return match[:sepIdx+1] + redactedValue
	})
	out = authSchemeRegex.ReplaceAllString(out, "${1} "+redactedValue)
	out = tokenPrefixRegex.ReplaceAllString(out, redactedValue)
	return out
}

func scrubExplicitSecrets(s string, secrets []string) string {
	out := s
	for _, sec := range secrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, redactedValue)
		}
	}
	return out
}

func isSensitiveHeaderKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "set-cookie",
		"x-api-key", "x-goog-api-key", "api-key", "apikey",
		"x-auth-token", "x-access-token", "x-secret-key":
		return true
	}
	if strings.HasSuffix(lower, "-key") || strings.HasSuffix(lower, "_key") {
		return true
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
	if strings.Contains(lower, "apikey") || strings.Contains(lower, "api_key") || strings.Contains(lower, "api-key") {
		return true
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

func anySecretValue(vals, secrets []string) bool {
	for _, v := range vals {
		if looksLikeSecretValue(v, secrets) {
			return true
		}
	}
	return false
}

func looksLikeSecretValue(val string, secrets []string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return false
	}
	for _, sec := range secrets {
		if sec != "" && strings.Contains(trimmed, sec) {
			return true
		}
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"bearer ", "basic ", "token "} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return tokenPrefixRegex.MatchString(trimmed)
}
