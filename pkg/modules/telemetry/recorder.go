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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	settingKeyDetailCaptureEnabled = "detail_capture_enabled"
	settingKeyDetailCaptureEpoch   = "detail_capture_epoch"
	settingKeyCaptureSeq           = "capture_seq"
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
// The callback always receives a defensive copy of chunk bytes so it cannot mutate persisted data.
func WithTokenEstimator(fn func([]byte) int) RecorderOption {
	return func(cfg *recorderConfig) error {
		if fn == nil {
			return fmt.Errorf("%w: token estimator function is nil", ErrInvalidConfig)
		}
		cfg.tokenEstimator = func(raw []byte) int {
			return fn(bytes.Clone(raw))
		}
		return nil
	}
}

// Recorder persists immutable actual wire-call snapshots, ContextManifest block references,
// content-addressed SHA-256 deduplicated chunks, and the persistent detail-capture toggle (#7 U6).
//
// Recorder is safe for concurrent use by multiple goroutines. Closing a Recorder waits for any
// in-flight database operations to finish and never closes the caller-owned *store.Store.
type Recorder struct {
	store              *store.Store
	now                func() time.Time
	secrets            []string
	tokenEstimator     func([]byte) int
	unmigratedReadOnly bool

	opMu   sync.RWMutex
	closed bool
}

// NewRecorder constructs a concurrency-safe Recorder backed by st.
// For writable stores, telemetry SQLite migrations are idempotently applied during construction.
// For read-only stores that have not yet been migrated with telemetry tables, Recorder enters an
// empty-history read-only compatibility mode rather than failing queries with "no such table".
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

	unmigratedRO := false
	if !st.ReadOnly() {
		if err := RegisterMigrations(st); err != nil {
			return nil, fmt.Errorf("register telemetry migrations: %w", err)
		}
	} else {
		migrated, err := inspectReadOnlyTelemetrySchema(context.Background(), st)
		if err != nil {
			return nil, err
		}
		unmigratedRO = !migrated
	}

	return &Recorder{
		store:              st,
		now:                cfg.now,
		secrets:            prepareSecrets(cfg.secrets, nil),
		tokenEstimator:     cfg.tokenEstimator,
		unmigratedReadOnly: unmigratedRO,
	}, nil
}

func inspectReadOnlyTelemetrySchema(ctx context.Context, st *store.Store) (bool, error) {
	required := []string{
		"telemetry_settings",
		"telemetry_content_chunks",
		"telemetry_wire_calls",
		"telemetry_manifest_blocks",
	}
	found := 0
	err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT name FROM sqlite_master
			 WHERE type = 'table'
			   AND name IN ('telemetry_settings', 'telemetry_content_chunks', 'telemetry_wire_calls', 'telemetry_manifest_blocks')`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			found++
		}
		return rows.Err()
	})
	if err != nil {
		return false, err
	}
	switch found {
	case 0:
		return false, nil
	case len(required):
		return true, nil
	default:
		return false, fmt.Errorf("%w: read-only store has incomplete telemetry schema (%d/%d tables)", ErrCorruptSnapshot, found, len(required))
	}
}

// Close marks the Recorder closed, waits for any in-flight database operations to finish,
// and never closes the underlying *store.Store. Calling Close more than once is a no-op.
func (r *Recorder) Close(context.Context) error {
	if r == nil {
		return nil
	}
	r.opMu.Lock()
	r.closed = true
	r.opMu.Unlock()
	return nil
}

func (r *Recorder) acquireOp() error {
	if r == nil {
		return ErrRecorderClosed
	}
	r.opMu.RLock()
	if r.closed {
		r.opMu.RUnlock()
		return ErrRecorderClosed
	}
	return nil
}

func (r *Recorder) releaseOp() {
	r.opMu.RUnlock()
}

// DetailCaptureEnabled reports whether detailed wire-request capture is currently enabled (#7 U6).
// When unset in telemetry_settings (or on an unmigrated read-only store), detailed capture defaults
// to enabled (true).
func (r *Recorder) DetailCaptureEnabled(ctx context.Context) (bool, error) {
	if err := r.acquireOp(); err != nil {
		return false, err
	}
	defer r.releaseOp()

	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return false, err
	}
	if r.unmigratedReadOnly {
		return true, nil
	}

	var enabled bool
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		var err error
		enabled, _, err = detailCaptureStateTx(c, tx)
		return err
	})
	if err != nil {
		return false, err
	}
	return enabled, nil
}

// SetDetailCaptureEnabled persists the independent detailed capture switch (#7 U6) and bumps
// the persisted switch epoch so in-flight captures from an earlier epoch cannot slip through.
// Disabling detailed capture stops new snapshot/manifest/chunk writes immediately while keeping
// previously recorded snapshots readable and leaving core usage/history/recovery unaffected.
func (r *Recorder) SetDetailCaptureEnabled(ctx context.Context, enabled bool) error {
	if err := r.acquireOp(); err != nil {
		return err
	}
	defer r.releaseOp()

	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return err
	}
	if r.store.ReadOnly() {
		return store.ErrReadOnly
	}

	val := "false"
	if enabled {
		val = "true"
	}
	nowStr := formatTime(r.now())
	return r.store.WithTx(c, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(c,
			`INSERT INTO telemetry_settings (key, value, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			settingKeyDetailCaptureEnabled, val, nowStr,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(c,
			`INSERT INTO telemetry_settings (key, value, updated_at)
			 VALUES (?, '1', ?)
			 ON CONFLICT(key) DO UPDATE SET
			   value = CAST(CAST(telemetry_settings.value AS INTEGER) + 1 AS TEXT),
			   updated_at = excluded.updated_at`,
			settingKeyDetailCaptureEpoch, nowStr,
		)
		return err
	})
}

// RecordWireCall sanitizes, chunks, deduplicates, and persists one actual outbound model request.
// When detailed capture is disabled (#7 U6), RecordWireCall skips immediately with zero database
// writes, zero body copying, and no validation error, returning RecordResult{Skipped: true}, nil.
func (r *Recorder) RecordWireCall(ctx context.Context, in WireCallInput) (RecordResult, error) {
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return RecordResult{}, err
	}

	// Fast-path toggle & epoch check BEFORE input validation, body cloning, or chunking (#7 U6).
	if err := r.acquireOp(); err != nil {
		return RecordResult{}, err
	}
	if r.store.ReadOnly() {
		r.releaseOp()
		return RecordResult{}, store.ErrReadOnly
	}
	var (
		enabled       bool
		capturedEpoch int64
	)
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		var err error
		enabled, capturedEpoch, err = detailCaptureStateTx(c, tx)
		return err
	})
	r.releaseOp()
	if err != nil {
		return RecordResult{}, err
	}
	if !enabled {
		return RecordResult{Skipped: true}, nil
	}

	normalized, err := normalizeWireCallInput(in, r.now)
	if err != nil {
		return RecordResult{}, err
	}

	secrets := prepareSecrets(r.secrets, normalized.Secrets)
	if err := validateNoSecretInIdentifiers(secrets, normalized.ID, normalized.SessionID, normalized.RunID); err != nil {
		return RecordResult{}, err
	}

	cleanProvider, providerNotes := sanitizeTextField("provider", normalized.Provider, secrets)
	cleanModel, modelNotes := sanitizeTextField("model", normalized.Model, secrets)
	cleanPurpose, purposeNotes := sanitizeTextField("purpose", normalized.Purpose, secrets)
	cleanMethod, methodNotes := sanitizeMethod(normalized.Method, secrets)
	cleanWireAPI, wireAPINotes := sanitizeTextField("wire_api", string(normalized.WireAPI), secrets)
	normalized.Provider = cleanProvider
	normalized.Model = cleanModel
	normalized.Purpose = cleanPurpose
	normalized.Method = cleanMethod
	normalized.WireAPI = model.WireAPI(cleanWireAPI)

	cleanHeaders, headerNotes := sanitizeHeaders(normalized.Headers, secrets)
	cleanURL, urlNotes := sanitizeURL(normalized.URL, secrets)
	cleanMeta, metaNotes := sanitizeMetadata(normalized.Metadata, secrets)
	cleanBody, bodyNotes := sanitizeBody(normalized.Body, secrets)
	cleanHints := sanitizeLayerHints(normalized.LayerHints, secrets)

	fieldNotes := slices.Concat(providerNotes, modelNotes, purposeNotes, methodNotes, wireAPINotes)
	notes := collectRedactionNotes(
		secrets,
		headerNotes,
		urlNotes,
		metaNotes,
		fieldNotes,
		bodyNotes,
		normalized.MissingFields,
		normalized.RedactedFields,
	)
	chunked := chunkWireBody(cleanBody, normalized.WireAPI, cleanHints, r.tokenEstimator)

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

	// Re-acquire op lock before opening the write transaction so Close() deterministically drains
	// all active commits and prevents any post-Close writes.
	if err := r.acquireOp(); err != nil {
		return RecordResult{}, err
	}
	defer r.releaseOp()

	createdStr := formatTime(normalized.CreatedAt)
	var result RecordResult

	err = r.store.WithTx(c, func(tx *sql.Tx) error {
		// Re-check both enabled state and persisted switch epoch inside the serialized write tx
		// so a concurrent disable or disable->re-enable cycle never allows stale captures to commit.
		stillEnabled, currentEpoch, err := detailCaptureStateTx(c, tx)
		if err != nil {
			return err
		}
		if !stillEnabled || currentEpoch != capturedEpoch {
			result = RecordResult{Skipped: true}
			return nil
		}

		prev, err := loadPreviousSessionCallTx(c, tx, normalized.SessionID)
		if err != nil {
			return err
		}

		blockVersions, diff := computeVersionsAndDiff(normalized, chunked, prev, secrets)
		diffJSON, err := marshalJSONNoEscape(diff)
		if err != nil {
			return fmt.Errorf("marshal request diff: %w", err)
		}

		if err := assertNoExplicitSecretsBeforeWrite(
			secrets,
			normalized,
			cleanURL,
			headersJSON,
			notesJSON,
			diffJSON,
			metaJSON,
			chunked,
		); err != nil {
			return err
		}

		captureSeq, err := nextCaptureSeqTx(c, tx, createdStr)
		if err != nil {
			return err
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
				id, capture_seq, session_id, run_id, step_no, purpose, attempt,
				provider, wire_api, model, method, url,
				headers_json, redaction_notes_json,
				body_format, body_suffix, body_sha256, body_bytes,
				estimated_input_tokens, dedup_reused_blocks, dedup_total_blocks, dedup_reused_bytes,
				manifest_version, request_diff_json, metadata_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			normalized.ID, captureSeq, normalized.SessionID, normalized.RunID, normalized.StepNo, normalized.Purpose, normalized.Attempt,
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
	if err := r.acquireOp(); err != nil {
		return WireCallRecord{}, err
	}
	defer r.releaseOp()

	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return WireCallRecord{}, fmt.Errorf("%w: call_id is required", ErrInvalidInput)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return WireCallRecord{}, err
	}
	if r.unmigratedReadOnly {
		return WireCallRecord{}, ErrNotFound
	}

	var out WireCallRecord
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

// ListWireCalls returns persisted wire-call metadata matching filter ordered by monotonic capture_seq.
func (r *Recorder) ListWireCalls(ctx context.Context, filter ListWireCallsFilter) ([]WireCallRecord, error) {
	if err := r.acquireOp(); err != nil {
		return nil, err
	}
	defer r.releaseOp()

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
	if filter.AfterCaptureSeq < 0 {
		return nil, fmt.Errorf("%w: after_capture_seq must be >= 0, got %d", ErrInvalidInput, filter.AfterCaptureSeq)
	}
	if filter.BeforeCaptureSeq < 0 {
		return nil, fmt.Errorf("%w: before_capture_seq must be >= 0, got %d", ErrInvalidInput, filter.BeforeCaptureSeq)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return nil, err
	}
	if r.unmigratedReadOnly {
		return []WireCallRecord{}, nil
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
	if filter.AfterCaptureSeq > 0 {
		conds = append(conds, `capture_seq > ?`)
		args = append(args, filter.AfterCaptureSeq)
	}
	if filter.BeforeCaptureSeq > 0 {
		conds = append(conds, `capture_seq < ?`)
		args = append(args, filter.BeforeCaptureSeq)
	}
	if len(conds) > 0 {
		qb.WriteString(` WHERE `)
		qb.WriteString(strings.Join(conds, ` AND `))
	}
	if filter.OrderDesc {
		qb.WriteString(` ORDER BY capture_seq DESC LIMIT ?`)
	} else {
		qb.WriteString(` ORDER BY capture_seq ASC LIMIT ?`)
	}
	args = append(args, limit)

	var out []WireCallRecord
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
	if err := r.acquireOp(); err != nil {
		return ContextManifest{}, err
	}
	defer r.releaseOp()

	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return ContextManifest{}, fmt.Errorf("%w: call_id is required", ErrInvalidInput)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return ContextManifest{}, err
	}
	if r.unmigratedReadOnly {
		return ContextManifest{}, ErrNotFound
	}

	var out ContextManifest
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
	if err := r.acquireOp(); err != nil {
		return ReconstructedWireCall{}, err
	}
	defer r.releaseOp()

	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return ReconstructedWireCall{}, fmt.Errorf("%w: call_id is required", ErrInvalidInput)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return ReconstructedWireCall{}, err
	}
	if r.unmigratedReadOnly {
		return ReconstructedWireCall{}, ErrNotFound
	}

	var out ReconstructedWireCall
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
	if err := r.acquireOp(); err != nil {
		return ContentChunk{}, err
	}
	defer r.releaseOp()

	trimmed := strings.TrimSpace(hash)
	if len(trimmed) != 64 {
		return ContentChunk{}, fmt.Errorf("%w: invalid sha256 hash %q", ErrInvalidInput, hash)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return ContentChunk{}, err
	}
	if r.unmigratedReadOnly {
		return ContentChunk{}, ErrNotFound
	}

	var out ContentChunk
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
	if err := r.acquireOp(); err != nil {
		return StorageStats{}, err
	}
	defer r.releaseOp()

	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return StorageStats{}, err
	}
	if r.unmigratedReadOnly {
		return StorageStats{DetailCaptureEnabled: true}, nil
	}

	var out StorageStats
	err := r.store.WithReadTx(c, func(tx *sql.Tx) error {
		enabled, _, err := detailCaptureStateTx(c, tx)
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

// DeleteSessionCalls permanently deletes all wire-call snapshots and manifest blocks belonging to
// sessionID, and in the same SQLite transaction prunes any content chunks no longer referenced by
// any remaining snapshot. Chunks still shared with other sessions remain intact.
func (r *Recorder) DeleteSessionCalls(ctx context.Context, sessionID string) (DeleteSessionResult, error) {
	if err := r.acquireOp(); err != nil {
		return DeleteSessionResult{}, err
	}
	defer r.releaseOp()

	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return DeleteSessionResult{}, fmt.Errorf("%w: session_id is required", ErrInvalidInput)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return DeleteSessionResult{}, err
	}
	if r.store.ReadOnly() {
		return DeleteSessionResult{}, store.ErrReadOnly
	}

	var out DeleteSessionResult
	err := r.store.WithTx(c, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(c, `DELETE FROM telemetry_wire_calls WHERE session_id = ?`, trimmed)
		if err != nil {
			return err
		}
		deletedCalls, err := res.RowsAffected()
		if err != nil {
			return err
		}
		prunedChunks, err := pruneOrphanChunksTx(c, tx)
		if err != nil {
			return err
		}
		out = DeleteSessionResult{
			DeletedCalls: deletedCalls,
			PrunedChunks: prunedChunks,
		}
		return nil
	})
	return out, err
}

// PruneOrphanChunks deletes content chunks that are no longer referenced by any manifest block.
// Chunks referenced by any persisted snapshot are never deleted.
func (r *Recorder) PruneOrphanChunks(ctx context.Context) (int64, error) {
	if err := r.acquireOp(); err != nil {
		return 0, err
	}
	defer r.releaseOp()

	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return 0, err
	}
	if r.store.ReadOnly() {
		return 0, store.ErrReadOnly
	}

	var pruned int64
	err := r.store.WithTx(c, func(tx *sql.Tx) error {
		var err error
		pruned, err = pruneOrphanChunksTx(c, tx)
		return err
	})
	return pruned, err
}

func pruneOrphanChunksTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`DELETE FROM telemetry_content_chunks
		 WHERE NOT EXISTS (
			SELECT 1 FROM telemetry_manifest_blocks b
			WHERE b.content_hash = telemetry_content_chunks.sha256
		 )`,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const wireCallSelectCols = `id, capture_seq, session_id, run_id, step_no, purpose, attempt,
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
		&rec.ID, &rec.CaptureSeq, &rec.SessionID, &rec.RunID, &rec.StepNo, &rec.Purpose, &rec.Attempt,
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

func detailCaptureStateTx(ctx context.Context, tx *sql.Tx) (bool, int64, error) {
	enabled := true
	var epoch int64

	var rawEnabled string
	err := tx.QueryRowContext(ctx, `SELECT value FROM telemetry_settings WHERE key = ?`, settingKeyDetailCaptureEnabled).Scan(&rawEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, 0, err
	}
	if err == nil {
		switch strings.ToLower(strings.TrimSpace(rawEnabled)) {
		case "true", "1":
			enabled = true
		case "false", "0":
			enabled = false
		default:
			return false, 0, fmt.Errorf("%w: invalid %s value %q", ErrCorruptSnapshot, settingKeyDetailCaptureEnabled, rawEnabled)
		}
	}

	var rawEpoch string
	err = tx.QueryRowContext(ctx, `SELECT value FROM telemetry_settings WHERE key = ?`, settingKeyDetailCaptureEpoch).Scan(&rawEpoch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, 0, err
	}
	if err == nil {
		parsed, parseErr := strconv.ParseInt(strings.TrimSpace(rawEpoch), 10, 64)
		if parseErr != nil || parsed < 0 {
			return false, 0, fmt.Errorf("%w: invalid %s value %q", ErrCorruptSnapshot, settingKeyDetailCaptureEpoch, rawEpoch)
		}
		epoch = parsed
	}
	return enabled, epoch, nil
}

func nextCaptureSeqTx(ctx context.Context, tx *sql.Tx, updatedAt string) (int64, error) {
	var current int64
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM telemetry_settings WHERE key = ?`, settingKeyCaptureSeq).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil {
		parsed, parseErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if parseErr != nil || parsed < 0 {
			return 0, fmt.Errorf("%w: invalid %s value %q", ErrCorruptSnapshot, settingKeyCaptureSeq, raw)
		}
		current = parsed
	} else {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(capture_seq), 0) FROM telemetry_wire_calls`).Scan(&current); err != nil {
			return 0, err
		}
	}
	next := current + 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO telemetry_settings (key, value, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		settingKeyCaptureSeq, strconv.FormatInt(next, 10), updatedAt,
	); err != nil {
		return 0, err
	}
	return next, nil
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
		 ORDER BY capture_seq DESC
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

func computeVersionsAndDiff(in WireCallInput, chunked chunkedBody, prev *previousCallSnapshot, secrets []string) ([]int, RequestDiff) {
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

	// Compare wire parameters by full content SHA-256 hash so changes beyond the 256-byte
	// preview are never missed and identical multi-byte UTF-8 previews never false-positive.
	// Re-sanitize historical prev.Params previews with current active secrets so rotated/newly
	// registered secrets never leak back into new request_diff_json records.
	scrubFrom := func(s string) string {
		if s == "" || len(secrets) == 0 {
			return s
		}
		clean, _ := scrubBodyText(s, secrets)
		return clean
	}
	paramChanges := make(map[string]ParamChange)
	for k, toPreview := range chunked.Params {
		fromPreview, existed := prev.Params[k]
		prevSlot, hasPrevHash := prev.SlotState[k]
		currHash, hasCurrHash := chunked.ParamHashes[k]
		if !existed {
			paramChanges[k] = ParamChange{From: "", To: toPreview}
			continue
		}
		if hasPrevHash && hasCurrHash {
			if prevSlot.Hash != currHash {
				paramChanges[k] = ParamChange{From: scrubFrom(fromPreview), To: toPreview}
			}
			continue
		}
		if fromPreview != toPreview {
			paramChanges[k] = ParamChange{From: scrubFrom(fromPreview), To: toPreview}
		}
	}
	for k, fromPreview := range prev.Params {
		if _, stillPresent := chunked.Params[k]; !stillPresent {
			paramChanges[k] = ParamChange{From: scrubFrom(fromPreview), To: ""}
		}
	}
	if len(paramChanges) > 0 {
		diff.ParamChanges = paramChanges
	}

	return versions, diff
}

func assertNoExplicitSecretsBeforeWrite(
	secrets []string,
	in WireCallInput,
	cleanURL, headersJSON, notesJSON, diffJSON, metaJSON string,
	chunked chunkedBody,
) error {
	if len(secrets) == 0 {
		return nil
	}
	for _, pair := range []struct {
		name string
		val  string
	}{
		{"id", in.ID},
		{"session_id", in.SessionID},
		{"run_id", in.RunID},
		{"purpose", in.Purpose},
		{"provider", in.Provider},
		{"wire_api", string(in.WireAPI)},
		{"model", in.Model},
		{"method", in.Method},
		{"url", cleanURL},
		{"headers_json", headersJSON},
		{"redaction_notes_json", notesJSON},
		{"request_diff_json", diffJSON},
		{"metadata_json", metaJSON},
	} {
		if containsExplicitSecret(pair.val, secrets) ||
			((pair.name == "headers_json" || pair.name == "method") && containsExplicitSecretFold(pair.val, secrets)) {
			return fmt.Errorf("%w: residual explicit secret detected in %s", ErrInvalidInput, pair.name)
		}
	}
	if containsExplicitSecretBytes(chunked.BodySuffix, secrets) {
		return fmt.Errorf("%w: residual explicit secret detected in body_suffix", ErrInvalidInput)
	}
	for _, blk := range chunked.Blocks {
		if containsExplicitSecret(blk.FieldPath, secrets) || containsExplicitSecret(blk.Label, secrets) ||
			containsExplicitSecretBytes(blk.Prefix, secrets) || containsExplicitSecretBytes(blk.RawBytes, secrets) {
			return fmt.Errorf("%w: residual explicit secret detected in block %s", ErrInvalidInput, blk.FieldPath)
		}
	}
	return nil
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
	out.Method = strings.TrimSpace(in.Method)
	if out.Method == "" {
		out.Method = http.MethodPost
	}
	out.URL = strings.TrimSpace(in.URL)
	out.Headers = cloneHeader(in.Headers)
	out.Body = bytes.Clone(in.Body)
	out.Metadata = maps.Clone(in.Metadata)
	out.MissingFields = slices.Clone(in.MissingFields)
	out.RedactedFields = slices.Clone(in.RedactedFields)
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

func collectRedactionNotes(
	secrets []string,
	headerNotes, urlNotes, metaNotes, fieldNotes, bodyNotes []RedactionNote,
	missingFields, redactedFields []string,
) []RedactionNote {
	total := len(headerNotes) + len(urlNotes) + len(metaNotes) + len(fieldNotes) + len(bodyNotes) + len(missingFields) + len(redactedFields)
	if total == 0 {
		return []RedactionNote{}
	}
	out := make([]RedactionNote, 0, total)
	seen := make(map[RedactionNote]struct{}, total)
	redactedLocations := make(map[string]struct{}, total)
	missingLocations := make(map[string]struct{}, total)

	appendClean := func(n RedactionNote) {
		n.Location, _ = scrubIdentifierText(n.Location, secrets)
		n.Reason, _ = scrubIdentifierText(n.Reason, secrets)
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		out = append(out, n)
		switch n.Status {
		case RedactionStatusRedacted:
			redactedLocations[strings.ToLower(n.Location)] = struct{}{}
		case RedactionStatusMissing:
			missingLocations[strings.ToLower(n.Location)] = struct{}{}
		}
	}
	for _, list := range [][]RedactionNote{headerNotes, urlNotes, metaNotes, fieldNotes, bodyNotes} {
		for _, n := range list {
			appendClean(n)
		}
	}
	for _, loc := range redactedFields {
		trimmed := strings.TrimSpace(loc)
		if trimmed == "" {
			continue
		}
		cleanLoc, _ := scrubIdentifierText(normalizeUpstreamRedactionLocation(trimmed), secrets)
		if _, already := redactedLocations[strings.ToLower(cleanLoc)]; already {
			continue
		}
		appendClean(RedactionNote{
			Location: cleanLoc,
			Status:   RedactionStatusRedacted,
			Reason:   "upstream_redacted",
		})
	}
	for _, loc := range missingFields {
		trimmed := strings.TrimSpace(loc)
		if trimmed == "" {
			continue
		}
		cleanLoc, _ := scrubIdentifierText(normalizeUpstreamRedactionLocation(trimmed), secrets)
		if _, already := missingLocations[strings.ToLower(cleanLoc)]; already {
			continue
		}
		appendClean(RedactionNote{
			Location: cleanLoc,
			Status:   RedactionStatusMissing,
			Reason:   "omitted_by_caller",
		})
	}
	return out
}

func normalizeUpstreamRedactionLocation(loc string) string {
	switch {
	case strings.HasPrefix(loc, "query:"):
		return "url.query:" + strings.TrimPrefix(loc, "query:")
	case strings.HasPrefix(loc, "url:"):
		return "url." + strings.TrimPrefix(loc, "url:")
	default:
		return loc
	}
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
