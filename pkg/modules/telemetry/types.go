package telemetry

import (
	"bytes"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

const (
	// CapabilityModule is the canonical module capability identifier declared in Runtime.Capabilities.
	CapabilityModule = "pkg/modules/telemetry"
	// MigrationNamespace is the SQLite schema_migrations namespace owned by pkg/modules/telemetry.
	MigrationNamespace = "telemetry"
	// IDPrefixWireCall is the resource ID prefix for persisted wire-call snapshots ("wcl_<24hex>").
	IDPrefixWireCall = "wcl"

	// RedactedValue is the explicit placeholder written wherever a credential or secret is scrubbed.
	RedactedValue = "[REDACTED]"
	// MissingAnnotation is the explicit placeholder written when an expected sensitive field is missing or omitted.
	MissingAnnotation = "[MISSING]"

	// CurrentManifestVersion is the schema version stored on newly created ContextManifest snapshots.
	CurrentManifestVersion = 1

	// DefaultListLimit is the default page size for ListWireCalls when Limit is 0.
	DefaultListLimit = 100
	// MaxListLimit is the maximum page size accepted by ListWireCalls.
	MaxListLimit = 1000
)

// BlockKind classifies the semantic role of a chunk inside a ContextManifest.
type BlockKind string

const (
	// BlockKindSystem represents Layer 1 system instructions / system prompt content.
	BlockKindSystem BlockKind = "system"
	// BlockKindTool represents a Layer 1 tool declaration.
	BlockKindTool BlockKind = "tool"
	// BlockKindSummary represents a Layer 2 anchored compaction summary block.
	BlockKindSummary BlockKind = "summary"
	// BlockKindMessage represents a Layer 3 conversation message or input item.
	BlockKindMessage BlockKind = "message"
	// BlockKindDynamicTail represents a Layer 4 dynamic environment / per-step tail prompt.
	BlockKindDynamicTail BlockKind = "dynamic_tail"
	// BlockKindParam represents a wire-level request parameter (model, max_tokens, thinking, etc.).
	BlockKindParam BlockKind = "param"
	// BlockKindRaw represents an opaque non-JSON or fallback request body chunk.
	BlockKindRaw BlockKind = "raw"
)

// ContextLayer identifies which of Eri's 4 context layers (or wire parameters) a manifest block belongs to.
type ContextLayer int

const (
	// LayerUnknown indicates the block could not be mapped to a specific context layer.
	LayerUnknown ContextLayer = 0
	// Layer1Static covers byte-stable Layer 1 static system prompts and tool definitions.
	Layer1Static ContextLayer = 1
	// Layer2Summary covers Layer 2 anchored compaction summaries.
	Layer2Summary ContextLayer = 2
	// Layer3History covers Layer 3 immutable conversation history.
	Layer3History ContextLayer = 3
	// Layer4Tail covers Layer 4 dynamic environment context and per-step tail prompts.
	Layer4Tail ContextLayer = 4
	// LayerWireParam covers wire-protocol parameters outside Layers 1–4.
	LayerWireParam ContextLayer = 5
)

// TokenSource distinguishes local token estimation from upstream-reported counts (#5 §2.3 M6).
type TokenSource string

const (
	// TokenSourceLocalEstimate marks locally estimated token counts computed from chunk bytes.
	TokenSourceLocalEstimate TokenSource = "local_estimate"
)

// RedactionStatus classifies why a RedactionNote was attached to a wire call.
type RedactionStatus string

const (
	// RedactionStatusRedacted indicates a sensitive value was replaced with RedactedValue.
	RedactionStatusRedacted RedactionStatus = "redacted"
	// RedactionStatusMissing indicates a sensitive or expected field was missing or explicitly omitted.
	RedactionStatusMissing RedactionStatus = "missing"
)

// RedactionNote explicitly documents every redacted or missing field on a persisted wire call.
type RedactionNote struct {
	Location string          `json:"location"`
	Status   RedactionStatus `json:"status"`
	Reason   string          `json:"reason"`
}

// SubBlockRef identifies a 0-based sub-block inside a wire message/content array,
// such as Anthropic messages[MessageIndex].content[PartIndex] or Gemini
// contents[MessageIndex].parts[PartIndex].
type SubBlockRef struct {
	MessageIndex int
	PartIndex    int
}

// LayerHints optionally supplies caller-known Layer 2 / Layer 4 boundary hints when the wire body
// alone cannot distinguish a compaction summary or dynamic tail from regular messages.
//
// Precedence: explicit sub-block coordinates (SummarySubBlocks / DynamicTailSubBlocks) take
// precedence over message-element indices (SummaryIndexes / DynamicTailIndexes), which in turn
// take precedence over protocol-agnostic text hints (SummaryTexts / DynamicTailTexts).
type LayerHints struct {
	// SummaryIndexes lists 0-based indices within the wire messages/contents/input array
	// that represent Layer 2 anchored compaction summaries.
	SummaryIndexes []int
	// DynamicTailIndexes lists 0-based indices within the wire messages/contents/input array
	// that represent Layer 4 dynamic environment / per-step tail prompts.
	DynamicTailIndexes []int
	// SummarySubBlocks lists 0-based (message, part) coordinates for sub-blocks that represent
	// Layer 2 anchored compaction summaries inside coalesced provider turns.
	SummarySubBlocks []SubBlockRef
	// DynamicTailSubBlocks lists 0-based (message, part) coordinates for sub-blocks that represent
	// Layer 4 dynamic environment / per-step tail prompts inside coalesced provider turns.
	DynamicTailSubBlocks []SubBlockRef
	// SummaryTexts supplies decoded Layer 2 summary texts (e.g. from ContextBuilder) so the
	// chunker can classify matching user blocks/sub-blocks across all wire protocols without
	// requiring callers to re-implement provider turn coalescing.
	SummaryTexts []string
	// DynamicTailTexts supplies decoded Layer 4 dynamic tail texts (e.g. from ContextBuilder) so
	// the chunker can classify matching trailing user blocks/sub-blocks across all wire protocols.
	DynamicTailTexts []string
}

// Clone returns a deep copy of h, or nil if h is nil.
func (h *LayerHints) Clone() *LayerHints {
	if h == nil {
		return nil
	}
	return &LayerHints{
		SummaryIndexes:       slices.Clone(h.SummaryIndexes),
		DynamicTailIndexes:   slices.Clone(h.DynamicTailIndexes),
		SummarySubBlocks:     slices.Clone(h.SummarySubBlocks),
		DynamicTailSubBlocks: slices.Clone(h.DynamicTailSubBlocks),
		SummaryTexts:         slices.Clone(h.SummaryTexts),
		DynamicTailTexts:     slices.Clone(h.DynamicTailTexts),
	}
}

// WireCallInput describes one actual serialized outbound model request to capture.
type WireCallInput struct {
	ID             string
	SessionID      string
	RunID          string
	StepNo         int
	Purpose        string
	Attempt        int
	Provider       string
	WireAPI        model.WireAPI
	Model          string
	Method         string
	URL            string
	Headers        http.Header
	Body           []byte
	Metadata       map[string]string
	MissingFields  []string
	RedactedFields []string
	LayerHints     *LayerHints
	Secrets        []string
	CreatedAt      time.Time
}

// RecordResult reports the outcome and deduplication metrics of RecordWireCall.
type RecordResult struct {
	CallID             string `json:"call_id,omitempty"`
	Skipped            bool   `json:"skipped"`
	BodySHA256         string `json:"body_sha256,omitempty"`
	BodyBytes          int    `json:"body_bytes"`
	EstimatedTokens    int    `json:"estimated_tokens"`
	TotalBlocks        int    `json:"total_blocks"`
	ReusedBlocks       int    `json:"reused_blocks"`
	NewBlocks          int    `json:"new_blocks"`
	ReusedBytes        int    `json:"reused_bytes"`
	NewBytes           int    `json:"new_bytes"`
	RedactionNoteCount int    `json:"redaction_note_count"`
}

// ManifestBlock describes one ordered, immutable content-addressed block in a ContextManifest.
type ManifestBlock struct {
	Ordinal         int          `json:"ordinal"`
	Layer           ContextLayer `json:"layer"`
	Kind            BlockKind    `json:"kind"`
	FieldPath       string       `json:"field_path"`
	Label           string       `json:"label,omitempty"`
	Version         int          `json:"version"`
	ContentHash     string       `json:"content_hash"`
	ByteSize        int          `json:"byte_size"`
	EstimatedTokens int          `json:"estimated_tokens"`
	Reused          bool         `json:"reused"`
	TokenSource     TokenSource  `json:"token_source"`
}

// ParamChange records a single wire parameter change relative to the previous call in the same session.
type ParamChange struct {
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// RequestDiff captures request-specific parameters and differences relative to the prior call in the same session.
type RequestDiff struct {
	PreviousCallID     string                 `json:"previous_call_id,omitempty"`
	IsRetry            bool                   `json:"is_retry,omitempty"`
	ChangedModel       bool                   `json:"changed_model,omitempty"`
	ChangedWireAPI     bool                   `json:"changed_wire_api,omitempty"`
	Params             map[string]string      `json:"params,omitempty"`
	ParamChanges       map[string]ParamChange `json:"param_changes,omitempty"`
	AddedBlockHashes   []string               `json:"added_block_hashes,omitempty"`
	RemovedBlockHashes []string               `json:"removed_block_hashes,omitempty"`
}

// Clone returns a deep copy of d.
func (d RequestDiff) Clone() RequestDiff {
	cp := d
	cp.Params = maps.Clone(d.Params)
	cp.ParamChanges = maps.Clone(d.ParamChanges)
	cp.AddedBlockHashes = slices.Clone(d.AddedBlockHashes)
	cp.RemovedBlockHashes = slices.Clone(d.RemovedBlockHashes)
	return cp
}

// WireCallRecord is the immutable metadata persisted for one actual outbound model call.
type WireCallRecord struct {
	ID                   string            `json:"id"`
	CaptureSeq           int64             `json:"capture_seq"`
	SessionID            string            `json:"session_id,omitempty"`
	RunID                string            `json:"run_id,omitempty"`
	StepNo               int               `json:"step_no"`
	Purpose              string            `json:"purpose"`
	Attempt              int               `json:"attempt"`
	Provider             string            `json:"provider,omitempty"`
	WireAPI              model.WireAPI     `json:"wire_api,omitempty"`
	Model                string            `json:"model,omitempty"`
	Method               string            `json:"method"`
	URL                  string            `json:"url"`
	Headers              http.Header       `json:"headers"`
	RedactionNotes       []RedactionNote   `json:"redaction_notes,omitempty"`
	BodyFormat           string            `json:"body_format"`
	BodySHA256           string            `json:"body_sha256"`
	BodyBytes            int               `json:"body_bytes"`
	EstimatedInputTokens int               `json:"estimated_input_tokens"`
	TokenSource          TokenSource       `json:"token_source"`
	DedupReusedBlocks    int               `json:"dedup_reused_blocks"`
	DedupTotalBlocks     int               `json:"dedup_total_blocks"`
	DedupReusedBytes     int               `json:"dedup_reused_bytes"`
	ManifestVersion      int               `json:"manifest_version"`
	RequestDiff          RequestDiff       `json:"request_diff"`
	Metadata             map[string]string `json:"metadata,omitempty"`
	CreatedAt            time.Time         `json:"created_at"`
}

// Clone returns a deep copy of r.
func (r WireCallRecord) Clone() WireCallRecord {
	cp := r
	cp.Headers = cloneHeader(r.Headers)
	cp.RedactionNotes = slices.Clone(r.RedactionNotes)
	cp.RequestDiff = r.RequestDiff.Clone()
	cp.Metadata = maps.Clone(r.Metadata)
	return cp
}

// ContextManifest represents the ordered immutable block manifest and request diff of one wire call.
type ContextManifest struct {
	CallID               string          `json:"call_id"`
	Version              int             `json:"version"`
	BodyFormat           string          `json:"body_format"`
	BodySHA256           string          `json:"body_sha256"`
	BodyBytes            int             `json:"body_bytes"`
	EstimatedInputTokens int             `json:"estimated_input_tokens"`
	TokenSource          TokenSource     `json:"token_source"`
	Blocks               []ManifestBlock `json:"blocks"`
	RequestDiff          RequestDiff     `json:"request_diff"`
	RedactionNotes       []RedactionNote `json:"redaction_notes,omitempty"`
}

// Clone returns a deep copy of m.
func (m ContextManifest) Clone() ContextManifest {
	cp := m
	cp.Blocks = slices.Clone(m.Blocks)
	cp.RequestDiff = m.RequestDiff.Clone()
	cp.RedactionNotes = slices.Clone(m.RedactionNotes)
	return cp
}

// ReconstructedWireCall holds the byte-exact sanitized HTTP request reconstructed from
// persisted telemetry_wire_calls, telemetry_manifest_blocks, and telemetry_content_chunks.
type ReconstructedWireCall struct {
	Call     WireCallRecord  `json:"call"`
	Method   string          `json:"method"`
	URL      string          `json:"url"`
	Headers  http.Header     `json:"headers"`
	Body     []byte          `json:"body"`
	Manifest ContextManifest `json:"manifest"`
}

// Clone returns a deep copy of c.
func (c ReconstructedWireCall) Clone() ReconstructedWireCall {
	return ReconstructedWireCall{
		Call:     c.Call.Clone(),
		Method:   c.Method,
		URL:      c.URL,
		Headers:  cloneHeader(c.Headers),
		Body:     bytes.Clone(c.Body),
		Manifest: c.Manifest.Clone(),
	}
}

// ContentChunk represents one immutable deduplicated content chunk keyed by its SHA-256 hex digest.
type ContentChunk struct {
	SHA256          string      `json:"sha256"`
	ContentType     string      `json:"content_type"`
	Body            []byte      `json:"body"`
	ByteSize        int         `json:"byte_size"`
	EstimatedTokens int         `json:"estimated_tokens"`
	TokenSource     TokenSource `json:"token_source"`
	CreatedAt       time.Time   `json:"created_at"`
}

// Clone returns a deep copy of c.
func (c ContentChunk) Clone() ContentChunk {
	cp := c
	cp.Body = bytes.Clone(c.Body)
	return cp
}

// ListWireCallsFilter filters persisted wire-call records returned by ListWireCalls.
type ListWireCallsFilter struct {
	SessionID string
	RunID     string
	StepNo    *int
	Purpose   string
	Provider  string
	Model     string
	// AfterCaptureSeq, when > 0, restricts results to capture_seq > AfterCaptureSeq
	// (forward cursor pagination with OrderDesc=false). Negative values return ErrInvalidInput.
	AfterCaptureSeq int64
	// BeforeCaptureSeq, when > 0, restricts results to capture_seq < BeforeCaptureSeq
	// (reverse cursor pagination with OrderDesc=true). Negative values return ErrInvalidInput.
	BeforeCaptureSeq int64
	Limit            int
	OrderDesc        bool
}

// StorageStats summarizes persisted telemetry volume, deduplication hit metrics, and toggle state.
type StorageStats struct {
	DetailCaptureEnabled bool  `json:"detail_capture_enabled"`
	TotalCalls           int64 `json:"total_calls"`
	UniqueChunks         int64 `json:"unique_chunks"`
	UniqueChunkBytes     int64 `json:"unique_chunk_bytes"`
	TotalManifestBlocks  int64 `json:"total_manifest_blocks"`
	TotalReusedBlocks    int64 `json:"total_reused_blocks"`
	TotalLogicalBytes    int64 `json:"total_logical_bytes"`
	TotalReusedBytes     int64 `json:"total_reused_bytes"`
}

// DeleteSessionResult reports the number of wire-call snapshots and newly orphaned chunks
// removed by DeleteSessionCalls.
type DeleteSessionResult struct {
	DeletedCalls int64 `json:"deleted_calls"`
	PrunedChunks int64 `json:"pruned_chunks"`
}

// HeadersFromMap builds an http.Header from a single-value header map.
func HeadersFromMap(src map[string]string) http.Header {
	if len(src) == 0 {
		return nil
	}
	h := make(http.Header, len(src))
	for k, v := range src {
		h.Set(k, v)
	}
	return h
}

func cloneHeader(src http.Header) http.Header {
	if src == nil {
		return nil
	}
	dst := make(http.Header, len(src))
	for k, vals := range src {
		dst[k] = slices.Clone(vals)
	}
	return dst
}
