package telemetry

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	settingKeyDetailCaptureEnabled = "detail_capture_enabled"
	fixedRFC3339NanoUTC            = "2006-01-02T15:04:05.000000000Z"
	chunkExistsBatchSize           = 200
)

type recorderConfig struct {
	now            func() time.Time
	secrets        []string
	tokenEstimator func([]byte) int
}

// RecorderOption configures a Recorder instance.
type RecorderOption func(*recorderConfig) error

// WithClock overrides the timestamp source used for persisted records (defaults to time.Now().UTC).
func WithClock(now func() time.Time) RecorderOption {
	return func(cfg *recorderConfig) error {
		if now == nil {
			return fmt.Errorf("%w: clock function is nil", ErrInvalidConfig)
		}
		cfg.now = now
		return nil
	}
}

// WithRedactedSecrets registers explicit plaintext secret values that must always be scrubbed
// before any telemetry record or chunk is written to SQLite.
func WithRedactedSecrets(secrets ...string) RecorderOption {
	copied := slices.Clone(secrets)
	return func(cfg *recorderConfig) error {
		for _, s := range copied {
			if s != "" {
				cfg.secrets = append(cfg.secrets, s)
			}
		}
		return nil
	}
}

// WithTokenEstimator overrides the local token estimation function (defaults to EstimateTokens).
func WithTokenEstimator(fn func([]byte) int) RecorderOption {
	return func(cfg *recorderConfig) error {
		if fn == nil {
			return fmt.Errorf("%w: token estimator function is nil", ErrInvalidConfig)
		}
		cfg.tokenEstimator = fn
		return nil
	}
}

// Recorder persists immutable actual wire-call snapshots, ContextManifest block references,
// content-addressed SHA-256 deduplicated chunks, and the persistent detail-capture toggle (#7 U6).
//
// Recorder is safe for concurrent use by multiple goroutines. Closing a Recorder never closes
// the caller-owned *store.Store.
type Recorder struct {
	store          *store.Store
	now            func() time.Time
	secrets        []string
	tokenEstimator func([]byte) int
	closed         atomic.Bool
}

// NewRecorder constructs a concurrency-safe Recorder backed by st.
// For writable stores, telemetry SQLite migrations are idempotently applied during construction.
func NewRecorder(st *store.Store, opts ...RecorderOption) (*Recorder, error) {
	if st == nil {
		return nil, fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}
	cfg := recorderConfig{
		now:            func() time.Time { return time.Now().UTC() },
		tokenEstimator: EstimateTokens,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	if !st.ReadOnly() {
		if err := RegisterMigrations(st); err != nil {
			return nil, fmt.Errorf("register telemetry migrations: %w", err)
		}
	}
	return &Recorder{
		store:          st,
		now:            cfg.now,
		secrets:        prepareSecrets(cfg.secrets, nil),
		tokenEstimator: cfg.tokenEstimator,
	}, nil
}

// Close marks the Recorder closed without closing the underlying *store.Store.
// Calling Close more than once is a no-op.
func (r *Recorder) Close(context.Context) error {
	if r == nil {
		return nil
	}
	r.closed.Store(true)
	return nil
}

// DetailCaptureEnabled reports whether detailed wire-request capture is currently enabled (#7 U6).
// When unset in telemetry_settings, detailed capture defaults to enabled (true).
func (r *Recorder) DetailCaptureEnabled(ctx context.Context) (bool, error) {
	if r == nil || r.closed.Load() {
		return false, ErrRecorderClosed
	}
	var enabled bool
	err := r.store.WithReadTx(ctxOrBG(ctx), func(tx *sql.Tx) error {
		var err error
		enabled, err = detailCaptureEnabledTx(ctxOrBG(ctx), tx)
		return err
	})
	if err != nil {
		return false, err
	}
	return enabled, nil
}

// SetDetailCaptureEnabled persists the independent detailed capture switch (#7 U6).
// Disabling detailed capture stops new snapshot/manifest/chunk writes immediately while keeping
// previously recorded snapshots readable and leaving core usage/history/recovery unaffected.
func (r *Recorder) SetDetailCaptureEnabled(ctx context.Context, enabled bool) error {
	if r == nil || r.closed.Load() {
		return ErrRecorderClosed
	}
	val := "false"
	if enabled {
		val = "true"
	}
	nowStr := formatTime(r.now())
	c := ctxOrBG(ctx)
	return r.store.WithTx(c, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(c,
			`INSERT INTO telemetry_settings (key, value, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			settingKeyDetailCaptureEnabled, val, nowStr,
		)
		return err
	})
}

// RecordWireCall sanitizes, chunks, deduplicates, and persists one actual outbound model request.
// When detailed capture is disabled (#7 U6), RecordWireCall returns RecordResult{Skipped: true}, nil
// with zero database writes and without returning an error.
func (r *Recorder) RecordWireCall(ctx context.Context, in WireCallInput) (RecordResult, error) {
	if r == nil || r.closed.Load() {
		return RecordResult{}, ErrRecorderClosed
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return RecordResult{}, err
	}

	normalized, err := normalizeWireCallInput(in, r.now)
	if err != nil {
		return RecordResult{}, err
	}

	// Fast-path toggle check before sanitization/chunking or write-lock acquisition (#7 U6).
	enabled, err := r.DetailCaptureEnabled(c)
	if err != nil {
		return RecordResult{}, err
	}
	if !enabled {
		return RecordResult{Skipped: true}, nil
	}

	secrets := prepareSecrets(r.secrets, normalized.Secrets)
	cleanHeaders, headerNotes := sanitizeHeaders(normalized.Headers, secrets)
	cleanURL, urlNotes := sanitizeURL(normalized.URL, secrets)
	cleanMeta, metaNotes := sanitizeMetadata(normalized.Metadata, secrets)
	cleanBody, bodyNotes := sanitizeBody(normalized.Body, secrets)

	notes := collectRedactionNotes(headerNotes, urlNotes, metaNotes, bodyNotes, normalized.MissingFields)
	chunked := chunkWireBody(cleanBody, normalized.WireAPI, normalized.LayerHints, r.tokenEstimator)

	headersJSON, err := marshalJSONNoEscape(cleanHeaders)
	if err != nil {
		return RecordResult{}, fmt.Errorf("marshal sanitized headers: %w", err)
	}
	notesJSON, err := marshalJSONNoEscape(notes)
	if err != nil {
		return RecordResult{}, fmt.Errorf("marshal redaction notes: %w", err)
	}
	metaJSON := "{}"
	if len(cleanMeta) > 0 {
		metaJSON, err = marshalJSONNoEscape(cleanMeta)
		if err != nil {
			return RecordResult{}, fmt.Errorf("marshal sanitized metadata: %w", err)
		}
	}

	createdStr := formatTime(normalized.CreatedAt)
	var result RecordResult

	err = r.store.WithTx(c, func(tx *sql.Tx) error {
		// Re-check the switch inside the serialized write transaction so a concurrent disable
		// never races with an in-flight capture.
		stillEnabled, err := detailCaptureEnabledTx(c, tx)
		if err != nil {
			return err
		}
		if !stillEnabled {
			result = RecordResult{Skipped: true}
			return nil
		}

		prev, err := loadPreviousSessionCallTx(c, tx, normalized.SessionID)
		if err != nil {
			return err
		}

		blockVersions, diff := computeVersionsAndDiff(normalized, chunked, prev)
		diffJSON, err := marshalJSONNoEscape(diff)
		if err != nil {
			return fmt.Errorf("marshal request diff: %w", err)
		}

		existingHashes, err := loadExistingChunkHashesTx(c, tx, chunked.Blocks)
		if err != nil {
			return err
		}

		reusedFlags := make([]bool, len(chunked.Blocks))
		reusedBlocks := 0
		newBlocks := 0
		reusedBytes := 0
		newBytes := 0

		for i, blk := range chunked.Blocks {
			if existingHashes[blk.ContentHash] {
				reusedFlags[i] = true
				reusedBlocks++
				reusedBytes += blk.ByteSize
				continue
			}
			if _, err := tx.ExecContext(c,
				`INSERT OR IGNORE INTO telemetry_content_chunks
				 (sha256, content_type, body, byte_size, estimated_tokens, created_at)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				blk.ContentHash, blk.ContentType, blk.RawBytes, blk.ByteSize, blk.EstimatedTokens, createdStr,
			); err != nil {
				return fmt.Errorf("insert telemetry content chunk %s: %w", blk.ContentHash, err)
			}
			existingHashes[blk.ContentHash] = true
			newBlocks++
			newBytes += blk.ByteSize
		}

		if _, err := tx.ExecContext(c,
			`INSERT INTO telemetry_wire_calls (
				id, session_id, run_id, step_no, purpose, attempt,
				provider, wire_api, model, method, url,
				headers_json, redaction_notes_json,
				body_format, body_suffix, body_sha256, body_bytes,
				estimated_input_tokens, dedup_reused_blocks, dedup_total_blocks, dedup_reused_bytes,
				manifest_version, request_diff_json, metadata_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			normalized.ID, normalized.SessionID, normalized.RunID, normalized.StepNo, normalized.Purpose, normalized.Attempt,
			normalized.Provider, string(normalized.WireAPI), normalized.Model, normalized.Method, cleanURL,
			headersJSON, notesJSON,
			chunked.Format, nonNilBytes(chunked.BodySuffix), chunked.BodySHA256, chunked.BodyBytes,
			chunked.EstimatedTokens, reusedBlocks, len(chunked.Blocks), reusedBytes,
			CurrentManifestVersion, diffJSON, metaJSON, createdStr,
		); err != nil {
			return fmt.Errorf("insert telemetry wire call %s: %w", normalized.ID, err)
		}

		for i, blk := range chunked.Blocks {
			reusedInt := 0
			if reusedFlags[i] {
				reusedInt = 1
			}
			if _, err := tx.ExecContext(c,
				`INSERT INTO telemetry_manifest_blocks (
					call_id, ordinal, layer, kind, field_path, label,
					version, content_hash, byte_size, estimated_tokens, reused, prefix_bytes
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				normalized.ID, i, int(blk.Layer), string(blk.Kind), blk.FieldPath, blk.Label,
				blockVersions[i], blk.ContentHash, blk.ByteSize, blk.EstimatedTokens, reusedInt, nonNilBytes(blk.Prefix),
			); err != nil {
				return fmt.Errorf("insert telemetry manifest block %d for %s: %w", i, normalized.ID, err)
			}
		}

		result = RecordResult{
			CallID:             normalized.ID,
			Skipped:            false,
			BodySHA256:         chunked.BodySHA256,
			BodyBytes:          chunked.BodyBytes,
			EstimatedTokens:    chunked.EstimatedTokens,
			TotalBlocks:        len(chunked.Blocks),
			ReusedBlocks:       reusedBlocks,
			NewBlocks:          newBlocks,
			ReusedBytes:        reusedBytes,
			NewBytes:           newBytes,
			RedactionNoteCount: len(notes),
		}
		return nil
	})
	if err != nil {
		return RecordResult{}, err
	}
	return result, nil
}

// GetWireCall loads the persisted metadata record for callID.
func (r *Recorder) GetWireCall(ctx context.Context, callID string) (WireCallRecord, error) {
	if r == nil || r.closed.Load() {
		return WireCallRecord{}, ErrRecorderClosed
	}
	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return WireCallRecord{}, fmt.Errorf("%w: call_id is required", ErrInvalidInput)
	}
	var out WireCallRecord
	c := ctxOrBG(ctx)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		rec, _, err := getWireCallTx(c, tx, trimmed)
		if err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

// ListWireCalls returns persisted wire-call metadata matching filter.
func (r *Recorder) ListWireCalls(ctx context.Context, filter ListWireCallsFilter) ([]WireCallRecord, error) {
	if r == nil || r.closed.Load() {
		return nil, ErrRecorderClosed
	}
	limit := filter.Limit
	if limit == 0 {
		limit = DefaultListLimit
	}
	if limit < 0 || limit > MaxListLimit {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d, got %d", ErrInvalidInput, MaxListLimit, filter.Limit)
	}
	if filter.StepNo != nil && *filter.StepNo < 0 {
		return nil, fmt.Errorf("%w: step_no must be >= 0, got %d", ErrInvalidInput, *filter.StepNo)
	}

	var qb strings.Builder
	qb.WriteString(`SELECT ` + wireCallSelectCols + ` FROM telemetry_wire_calls`)
	var conds []string
	var args []any
	if s := strings.TrimSpace(filter.SessionID); s != "" {
		conds = append(conds, `session_id = ?`)
		args = append(args, s)
	}
	if s := strings.TrimSpace(filter.RunID); s != "" {
		conds = append(conds, `run_id = ?`)
		args = append(args, s)
	}
	if filter.StepNo != nil {
		conds = append(conds, `step_no = ?`)
		args = append(args, *filter.StepNo)
	}
	if s := strings.TrimSpace(filter.Purpose); s != "" {
		conds = append(conds, `purpose = ?`)
		args = append(args, s)
	}
	if s := strings.TrimSpace(filter.Provider); s != "" {
		conds = append(conds, `provider = ?`)
		args = append(args, s)
	}
	if s := strings.TrimSpace(filter.Model); s != "" {
		conds = append(conds, `model = ?`)
		args = append(args, s)
	}
	if len(conds) > 0 {
		qb.WriteString(` WHERE `)
		qb.WriteString(strings.Join(conds, ` AND `))
	}
	if filter.OrderDesc {
		qb.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ?`)
	} else {
		qb.WriteString(` ORDER BY created_at ASC, id ASC LIMIT ?`)
	}
	args = append(args, limit)

	var out []WireCallRecord
	c := ctxOrBG(ctx)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(c, qb.String(), args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, _, err := scanWireCallRow(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []WireCallRecord{}
	}
	return out, nil
}

// GetContextManifest loads the ordered ContextManifest for callID without loading chunk bodies.
func (r *Recorder) GetContextManifest(ctx context.Context, callID string) (ContextManifest, error) {
	if r == nil || r.closed.Load() {
		return ContextManifest{}, ErrRecorderClosed
	}
	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return ContextManifest{}, fmt.Errorf("%w: call_id is required", ErrInvalidInput)
	}
	var out ContextManifest
	c := ctxOrBG(ctx)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		rec, _, err := getWireCallTx(c, tx, trimmed)
		if err != nil {
			return err
		}
		blocks, err := loadManifestBlocksTx(c, tx, trimmed)
		if err != nil {
			return err
		}
		out = buildManifest(rec, blocks)
		return nil
	})
	return out, err
}

// ReconstructWireCall reconstructs the exact sanitized HTTP request (method, URL, headers, body)
// and ContextManifest for callID strictly from immutable persisted snapshots and content chunks.
func (r *Recorder) ReconstructWireCall(ctx context.Context, callID string) (ReconstructedWireCall, error) {
	if r == nil || r.closed.Load() {
		return ReconstructedWireCall{}, ErrRecorderClosed
	}
	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return ReconstructedWireCall{}, fmt.Errorf("%w: call_id is required", ErrInvalidInput)
	}
	var out ReconstructedWireCall
	c := ctxOrBG(ctx)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		rec, bodySuffix, err := getWireCallTx(c, tx, trimmed)
		if err != nil {
			return err
		}

		rows, err := tx.QueryContext(c,
			`SELECT b.ordinal, b.layer, b.kind, b.field_path, b.label, b.version,
			        b.content_hash, b.byte_size, b.estimated_tokens, b.reused, b.prefix_bytes,
			        c.body
			 FROM telemetry_manifest_blocks b
			 LEFT JOIN telemetry_content_chunks c ON c.sha256 = b.content_hash
			 WHERE b.call_id = ?
			 ORDER BY b.ordinal ASC`,
			trimmed,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		var blocks []ManifestBlock
		var bodyBuf bytes.Buffer
		if rec.BodyBytes > 0 {
			bodyBuf.Grow(rec.BodyBytes)
		}

		for rows.Next() {
			var (
				blk         ManifestBlock
				layerInt    int
				kindStr     string
				reusedInt   int
				prefixBytes []byte
				chunkBody   []byte
			)
			if err := rows.Scan(
				&blk.Ordinal, &layerInt, &kindStr, &blk.FieldPath, &blk.Label, &blk.Version,
				&blk.ContentHash, &blk.ByteSize, &blk.EstimatedTokens, &reusedInt, &prefixBytes,
				&chunkBody,
			); err != nil {
				return err
			}
			if chunkBody == nil {
				return fmt.Errorf("%w: missing chunk %s for call %s block %d", ErrCorruptSnapshot, blk.ContentHash, trimmed, blk.Ordinal)
			}
			if len(chunkBody) != blk.ByteSize || sha256HexBytes(chunkBody) != blk.ContentHash {
				return fmt.Errorf("%w: chunk %s digest mismatch for call %s block %d", ErrCorruptSnapshot, blk.ContentHash, trimmed, blk.Ordinal)
			}
			blk.Layer = ContextLayer(layerInt)
			blk.Kind = BlockKind(kindStr)
			blk.Reused = reusedInt == 1
			blk.TokenSource = TokenSourceLocalEstimate
			blocks = append(blocks, blk)

			bodyBuf.Write(prefixBytes)
			bodyBuf.Write(chunkBody)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		bodyBuf.Write(bodySuffix)
		reconstructed := bodyBuf.Bytes()
		if len(reconstructed) != rec.BodyBytes || sha256HexBytes(reconstructed) != rec.BodySHA256 {
			return fmt.Errorf("%w: reconstructed body for call %s failed SHA-256 verification", ErrCorruptSnapshot, trimmed)
		}
		if blocks == nil {
			blocks = []ManifestBlock{}
		}
		out = ReconstructedWireCall{
			Call:     rec,
			Method:   rec.Method,
			URL:      rec.URL,
			Headers:  cloneHeader(rec.Headers),
			Body:     bytes.Clone(reconstructed),
			Manifest: buildManifest(rec, blocks),
		}
		return nil
	})
	return out, err
}

// GetChunk loads an immutable content-addressed chunk by its 64-character lowercase hex SHA-256 hash.
func (r *Recorder) GetChunk(ctx context.Context, hash string) (ContentChunk, error) {
	if r == nil || r.closed.Load() {
		return ContentChunk{}, ErrRecorderClosed
	}
	trimmed := strings.TrimSpace(hash)
	if len(trimmed) != 64 {
		return ContentChunk{}, fmt.Errorf("%w: invalid sha256 hash %q", ErrInvalidInput, hash)
	}
	var out ContentChunk
	c := ctxOrBG(ctx)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		var createdRaw string
		err := tx.QueryRowContext(c,
			`SELECT sha256, content_type, body, byte_size, estimated_tokens, created_at
			 FROM telemetry_content_chunks WHERE sha256 = ?`,
			trimmed,
		).Scan(&out.SHA256, &out.ContentType, &out.Body, &out.ByteSize, &out.EstimatedTokens, &createdRaw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		createdAt, err := parseTime(createdRaw)
		if err != nil {
			return err
		}
		out.TokenSource = TokenSourceLocalEstimate
		out.CreatedAt = createdAt
		out.Body = bytes.Clone(out.Body)
		return nil
	})
	return out, err
}

// StorageStats returns aggregate call, chunk deduplication, and toggle statistics from SQLite.
func (r *Recorder) StorageStats(ctx context.Context) (StorageStats, error) {
	if r == nil || r.closed.Load() {
		return StorageStats{}, ErrRecorderClosed
	}
	var out StorageStats
	c := ctxOrBG(ctx)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		enabled, err := detailCaptureEnabledTx(c, tx)
		if err != nil {
			return err
		}
		out.DetailCaptureEnabled = enabled

		if err := tx.QueryRowContext(c,
			`SELECT COUNT(*), COALESCE(SUM(dedup_total_blocks), 0), COALESCE(SUM(dedup_reused_blocks), 0), COALESCE(SUM(dedup_reused_bytes), 0)
			 FROM telemetry_wire_calls`,
		).Scan(&out.TotalCalls, &out.TotalManifestBlocks, &out.TotalReusedBlocks, &out.TotalReusedBytes); err != nil {
			return err
		}

		if err := tx.QueryRowContext(c,
			`SELECT COUNT(*), COALESCE(SUM(byte_size), 0) FROM telemetry_content_chunks`,
		).Scan(&out.UniqueChunks, &out.UniqueChunkBytes); err != nil {
			return err
		}

		if err := tx.QueryRowContext(c,
			`SELECT COALESCE(SUM(byte_size), 0) FROM telemetry_manifest_blocks`,
		).Scan(&out.TotalLogicalBytes); err != nil {
			return err
		}
		return nil
	})
	return out, err
}

const wireCallSelectCols = `id, session_id, run_id, step_no, purpose, attempt,
	provider, wire_api, model, method, url,
	headers_json, redaction_notes_json,
	body_format, body_suffix, body_sha256, body_bytes,
	estimated_input_tokens, dedup_reused_blocks, dedup_total_blocks, dedup_reused_bytes,
	manifest_version, request_diff_json, metadata_json, created_at`

func getWireCallTx(ctx context.Context, tx *sql.Tx, callID string) (WireCallRecord, []byte, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+wireCallSelectCols+` FROM telemetry_wire_calls WHERE id = ?`, callID)
	rec, suffix, err := scanWireCallRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return WireCallRecord{}, nil, ErrNotFound
	}
	return rec, suffix, err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanWireCallRow(sc rowScanner) (WireCallRecord, []byte, error) {
	var (
		rec         WireCallRecord
		wireAPIStr  string
		headersJSON string
		notesJSON   string
		bodySuffix  []byte
		diffJSON    string
		metaJSON    string
		createdRaw  string
	)
	err := sc.Scan(
		&rec.ID, &rec.SessionID, &rec.RunID, &rec.StepNo, &rec.Purpose, &rec.Attempt,
		&rec.Provider, &wireAPIStr, &rec.Model, &rec.Method, &rec.URL,
		&headersJSON, &notesJSON,
		&rec.BodyFormat, &bodySuffix, &rec.BodySHA256, &rec.BodyBytes,
		&rec.EstimatedInputTokens, &rec.DedupReusedBlocks, &rec.DedupTotalBlocks, &rec.DedupReusedBytes,
		&rec.ManifestVersion, &diffJSON, &metaJSON, &createdRaw,
	)
	if err != nil {
		return WireCallRecord{}, nil, err
	}
	rec.WireAPI = model.WireAPI(wireAPIStr)
	rec.TokenSource = TokenSourceLocalEstimate

	if err := json.Unmarshal([]byte(headersJSON), &rec.Headers); err != nil {
		return WireCallRecord{}, nil, fmt.Errorf("%w: decode headers_json: %w", ErrCorruptSnapshot, err)
	}
	if rec.Headers == nil {
		rec.Headers = http.Header{}
	}
	if err := json.Unmarshal([]byte(notesJSON), &rec.RedactionNotes); err != nil {
		return WireCallRecord{}, nil, fmt.Errorf("%w: decode redaction_notes_json: %w", ErrCorruptSnapshot, err)
	}
	if err := json.Unmarshal([]byte(diffJSON), &rec.RequestDiff); err != nil {
		return WireCallRecord{}, nil, fmt.Errorf("%w: decode request_diff_json: %w", ErrCorruptSnapshot, err)
	}
	if err := json.Unmarshal([]byte(metaJSON), &rec.Metadata); err != nil {
		return WireCallRecord{}, nil, fmt.Errorf("%w: decode metadata_json: %w", ErrCorruptSnapshot, err)
	}
	if len(rec.Metadata) == 0 {
		rec.Metadata = nil
	}
	createdAt, err := parseTime(createdRaw)
	if err != nil {
		return WireCallRecord{}, nil, err
	}
	rec.CreatedAt = createdAt
	return rec, bytes.Clone(bodySuffix), nil
}

func loadManifestBlocksTx(ctx context.Context, tx *sql.Tx, callID string) ([]ManifestBlock, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT ordinal, layer, kind, field_path, label, version,
		        content_hash, byte_size, estimated_tokens, reused
		 FROM telemetry_manifest_blocks
		 WHERE call_id = ?
		 ORDER BY ordinal ASC`,
		callID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var blocks []ManifestBlock
	for rows.Next() {
		var (
			blk       ManifestBlock
			layerInt  int
			kindStr   string
			reusedInt int
		)
		if err := rows.Scan(
			&blk.Ordinal, &layerInt, &kindStr, &blk.FieldPath, &blk.Label, &blk.Version,
			&blk.ContentHash, &blk.ByteSize, &blk.EstimatedTokens, &reusedInt,
		); err != nil {
			return nil, err
		}
		blk.Layer = ContextLayer(layerInt)
		blk.Kind = BlockKind(kindStr)
		blk.Reused = reusedInt == 1
		blk.TokenSource = TokenSourceLocalEstimate
		blocks = append(blocks, blk)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if blocks == nil {
		blocks = []ManifestBlock{}
	}
	return blocks, nil
}

func buildManifest(rec WireCallRecord, blocks []ManifestBlock) ContextManifest {
	return ContextManifest{
		CallID:               rec.ID,
		Version:              rec.ManifestVersion,
		BodyFormat:           rec.BodyFormat,
		BodySHA256:           rec.BodySHA256,
		BodyBytes:            rec.BodyBytes,
		EstimatedInputTokens: rec.EstimatedInputTokens,
		TokenSource:          rec.TokenSource,
		Blocks:               blocks,
		RequestDiff:          rec.RequestDiff.Clone(),
		RedactionNotes:       slices.Clone(rec.RedactionNotes),
	}
}

func detailCaptureEnabledTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM telemetry_settings WHERE key = ?`, settingKeyDetailCaptureEnabled).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("%w: invalid %s value %q", ErrCorruptSnapshot, settingKeyDetailCaptureEnabled, raw)
	}
}

type previousCallSnapshot struct {
	CallID     string
	Model      string
	WireAPI    model.WireAPI
	Params     map[string]string
	SlotState  map[string]slotVersionState
	BlockSet   map[string]struct{}
	BlockOrder []string
}

type slotVersionState struct {
	Hash    string
	Version int
}

func loadPreviousSessionCallTx(ctx context.Context, tx *sql.Tx, sessionID string) (*previousCallSnapshot, error) {
	if sessionID == "" {
		return nil, nil
	}
	var (
		prevID   string
		prevMod  string
		prevWire string
		diffJSON string
	)
	err := tx.QueryRowContext(ctx,
		`SELECT id, model, wire_api, request_diff_json
		 FROM telemetry_wire_calls
		 WHERE session_id = ?
		 ORDER BY created_at DESC, id DESC
		 LIMIT 1`,
		sessionID,
	).Scan(&prevID, &prevMod, &prevWire, &diffJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var prevDiff RequestDiff
	_ = json.Unmarshal([]byte(diffJSON), &prevDiff)

	rows, err := tx.QueryContext(ctx,
		`SELECT field_path, content_hash, version
		 FROM telemetry_manifest_blocks
		 WHERE call_id = ?
		 ORDER BY ordinal ASC`,
		prevID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	snap := &previousCallSnapshot{
		CallID:    prevID,
		Model:     prevMod,
		WireAPI:   model.WireAPI(prevWire),
		Params:    prevDiff.Params,
		SlotState: make(map[string]slotVersionState),
		BlockSet:  make(map[string]struct{}),
	}
	for rows.Next() {
		var path, hash string
		var ver int
		if err := rows.Scan(&path, &hash, &ver); err != nil {
			return nil, err
		}
		snap.SlotState[path] = slotVersionState{Hash: hash, Version: ver}
		if _, seen := snap.BlockSet[hash]; !seen {
			snap.BlockSet[hash] = struct{}{}
			snap.BlockOrder = append(snap.BlockOrder, hash)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return snap, nil
}

func computeVersionsAndDiff(in WireCallInput, chunked chunkedBody, prev *previousCallSnapshot) ([]int, RequestDiff) {
	versions := make([]int, len(chunked.Blocks))
	diff := RequestDiff{
		IsRetry: in.Attempt > 1,
		Params:  maps.Clone(chunked.Params),
	}
	if prev == nil {
		for i := range versions {
			versions[i] = 1
		}
		return versions, diff
	}

	diff.PreviousCallID = prev.CallID
	diff.ChangedModel = in.Model != prev.Model
	diff.ChangedWireAPI = in.WireAPI != prev.WireAPI

	currHashes := make(map[string]struct{}, len(chunked.Blocks))
	addedSeen := make(map[string]struct{})
	for i, blk := range chunked.Blocks {
		if slot, ok := prev.SlotState[blk.FieldPath]; ok {
			if slot.Hash == blk.ContentHash {
				versions[i] = slot.Version
			} else {
				versions[i] = slot.Version + 1
			}
		} else {
			versions[i] = 1
		}
		currHashes[blk.ContentHash] = struct{}{}
		if _, existed := prev.BlockSet[blk.ContentHash]; !existed {
			if _, listed := addedSeen[blk.ContentHash]; !listed {
				addedSeen[blk.ContentHash] = struct{}{}
				diff.AddedBlockHashes = append(diff.AddedBlockHashes, blk.ContentHash)
			}
		}
	}

	for _, prevHash := range prev.BlockOrder {
		if _, stillPresent := currHashes[prevHash]; !stillPresent {
			diff.RemovedBlockHashes = append(diff.RemovedBlockHashes, prevHash)
		}
	}

	paramChanges := make(map[string]ParamChange)
	for k, toVal := range chunked.Params {
		fromVal, existed := prev.Params[k]
		if !existed || fromVal != toVal {
			paramChanges[k] = ParamChange{From: fromVal, To: toVal}
		}
	}
	for k, fromVal := range prev.Params {
		if _, stillPresent := chunked.Params[k]; !stillPresent {
			paramChanges[k] = ParamChange{From: fromVal, To: ""}
		}
	}
	if len(paramChanges) > 0 {
		diff.ParamChanges = paramChanges
	}

	return versions, diff
}

func loadExistingChunkHashesTx(ctx context.Context, tx *sql.Tx, blocks []scannedBlock) (map[string]bool, error) {
	existing := make(map[string]bool)
	if len(blocks) == 0 {
		return existing, nil
	}
	unique := make([]string, 0, len(blocks))
	seen := make(map[string]struct{}, len(blocks))
	for _, blk := range blocks {
		if _, ok := seen[blk.ContentHash]; !ok {
			seen[blk.ContentHash] = struct{}{}
			unique = append(unique, blk.ContentHash)
		}
	}

	for start := 0; start < len(unique); start += chunkExistsBatchSize {
		end := min(start+chunkExistsBatchSize, len(unique))
		if err := queryExistingChunkBatchTx(ctx, tx, unique[start:end], existing); err != nil {
			return nil, err
		}
	}
	return existing, nil
}

func queryExistingChunkBatchTx(ctx context.Context, tx *sql.Tx, batch []string, existing map[string]bool) error {
	var qb strings.Builder
	qb.WriteString(`SELECT sha256 FROM telemetry_content_chunks WHERE sha256 IN (`)
	args := make([]any, len(batch))
	for i, h := range batch {
		if i > 0 {
			qb.WriteByte(',')
		}
		qb.WriteByte('?')
		args[i] = h
	}
	qb.WriteByte(')')

	rows, err := tx.QueryContext(ctx, qb.String(), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return err
		}
		existing[h] = true
	}
	return rows.Err()
}

func normalizeWireCallInput(in WireCallInput, now func() time.Time) (WireCallInput, error) {
	if in.StepNo < 0 {
		return WireCallInput{}, fmt.Errorf("%w: step_no must be >= 0, got %d", ErrInvalidInput, in.StepNo)
	}
	if in.Attempt < 0 {
		return WireCallInput{}, fmt.Errorf("%w: attempt must be >= 1, got %d", ErrInvalidInput, in.Attempt)
	}

	out := in
	out.SessionID = strings.TrimSpace(in.SessionID)
	out.RunID = strings.TrimSpace(in.RunID)
	out.Purpose = strings.TrimSpace(in.Purpose)
	if out.Purpose == "" {
		out.Purpose = string(model.UsagePurposeMain)
	}
	if out.Attempt == 0 {
		out.Attempt = 1
	}
	out.Provider = strings.TrimSpace(in.Provider)
	out.WireAPI = model.WireAPI(strings.TrimSpace(string(in.WireAPI)))
	out.Model = strings.TrimSpace(in.Model)
	out.Method = strings.ToUpper(strings.TrimSpace(in.Method))
	if out.Method == "" {
		out.Method = http.MethodPost
	}
	out.URL = strings.TrimSpace(in.URL)
	out.Headers = cloneHeader(in.Headers)
	out.Body = bytes.Clone(in.Body)
	out.Metadata = maps.Clone(in.Metadata)
	out.MissingFields = slices.Clone(in.MissingFields)
	out.LayerHints = in.LayerHints.Clone()
	out.Secrets = slices.Clone(in.Secrets)

	trimmedID := strings.TrimSpace(in.ID)
	if trimmedID == "" {
		id, err := store.NewID(IDPrefixWireCall)
		if err != nil {
			return WireCallInput{}, err
		}
		out.ID = id
	} else {
		if err := store.ValidateID(trimmedID, IDPrefixWireCall); err != nil {
			return WireCallInput{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		out.ID = trimmedID
	}

	if out.CreatedAt.IsZero() {
		out.CreatedAt = now().UTC()
	} else {
		out.CreatedAt = out.CreatedAt.UTC()
	}
	return out, nil
}

func collectRedactionNotes(headerNotes, urlNotes, metaNotes, bodyNotes []RedactionNote, missingFields []string) []RedactionNote {
	total := len(headerNotes) + len(urlNotes) + len(metaNotes) + len(bodyNotes) + len(missingFields)
	if total == 0 {
		return []RedactionNote{}
	}
	out := make([]RedactionNote, 0, total)
	seen := make(map[RedactionNote]struct{}, total)
	appendUnique := func(list []RedactionNote) {
		for _, n := range list {
			if _, ok := seen[n]; !ok {
				seen[n] = struct{}{}
				out = append(out, n)
			}
		}
	}
	appendUnique(headerNotes)
	appendUnique(urlNotes)
	appendUnique(metaNotes)
	appendUnique(bodyNotes)
	for _, loc := range missingFields {
		trimmed := strings.TrimSpace(loc)
		if trimmed == "" {
			continue
		}
		n := RedactionNote{
			Location: trimmed,
			Status:   RedactionStatusMissing,
			Reason:   "omitted_by_caller",
		}
		if _, ok := seen[n]; !ok {
			seen[n] = struct{}{}
			out = append(out, n)
		}
	}
	return out
}

func marshalJSONNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func ctxOrBG(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func formatTime(t time.Time) string {
	return t.UTC().Format(fixedRFC3339NanoUTC)
}

func parseTime(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: parse timestamp %q: %w", ErrCorruptSnapshot, raw, err)
	}
	return t.UTC(), nil
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}
