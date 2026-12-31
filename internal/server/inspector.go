package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

const (
	defaultInspectorCallsLimit   = 50
	maxInspectorCallsLimit       = 200
	inspectorScopeSession        = "session"
	inspectorScopeProject        = "project"
	inspectorScopeGlobal         = "global"
	inspectorWindowToday         = "today"
	inspectorWindow7d            = "7d"
	inspectorWindowAll           = "all"
	inspectorRawModeChunk        = "chunk"
	inspectorRawModeRequest      = "request"
	inspectorFixedRFC3339NanoUTC = "2006-01-02T15:04:05.000000000Z"
)

type inspectorUsageQuery struct {
	scope, sessionID, projectID, window string
}

type inspectorUsageStats struct {
	Calls              int64       `json:"calls"`
	Usage              model.Usage `json:"usage"`
	KnownCostUSD       float64     `json:"known_cost_usd"`
	ExactCostCalls     int64       `json:"exact_cost_calls"`
	EstimatedCostCalls int64       `json:"estimated_cost_calls"`
	UnknownCostCalls   int64       `json:"unknown_cost_calls"`
}

type inspectorUsageResponse struct {
	Scope              string                  `json:"scope"`
	SessionID          string                  `json:"session_id,omitempty"`
	ProjectID          string                  `json:"project_id,omitempty"`
	Window             string                  `json:"window"`
	TotalCalls         int64                   `json:"total_calls"`
	Usage              model.Usage             `json:"usage"`
	KnownCostUSD       float64                 `json:"known_cost_usd"`
	ExactCostCalls     int64                   `json:"exact_cost_calls"`
	EstimatedCostCalls int64                   `json:"estimated_cost_calls"`
	UnknownCostCalls   int64                   `json:"unknown_cost_calls"`
	ByPurpose          []inspectorPurposeUsage `json:"by_purpose"`
	ByModel            []inspectorModelUsage   `json:"by_model"`
	Storage            telemetry.StorageStats  `json:"storage"`
}

type inspectorPurposeUsage struct {
	Purpose string `json:"purpose"`
	inspectorUsageStats
}

type inspectorModelUsage struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	inspectorUsageStats
}

type inspectorCallsResponse struct {
	DetailCaptureEnabled bool                       `json:"detail_capture_enabled"`
	Items                []telemetry.WireCallRecord `json:"items"`
	HasMore              bool                       `json:"has_more"`
	NextBeforeCaptureSeq *int64                     `json:"next_before_capture_seq,omitempty"`
}

type inspectorCallDetailResponse struct {
	Call     telemetry.WireCallRecord  `json:"call"`
	Manifest telemetry.ContextManifest `json:"manifest"`
}

type inspectorRawChunkResponse struct {
	Mode            string `json:"mode"`
	CallID          string `json:"call_id"`
	ChunkHash       string `json:"chunk_hash"`
	ContentType     string `json:"content_type"`
	ByteSize        int    `json:"byte_size"`
	EstimatedTokens int    `json:"estimated_tokens"`
	BodyText        string `json:"body_text"`
}

type inspectorRawRequestResponse struct {
	Mode           string                    `json:"mode"`
	CallID         string                    `json:"call_id"`
	Method         string                    `json:"method"`
	URL            string                    `json:"url"`
	Headers        http.Header               `json:"headers"`
	BodyFormat     string                    `json:"body_format"`
	BodySHA256     string                    `json:"body_sha256"`
	BodyBytes      int                       `json:"body_bytes"`
	BodyText       string                    `json:"body_text"`
	RedactionNotes []telemetry.RedactionNote `json:"redaction_notes"`
}

func (s *Server) registerInspectorRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/telemetry/usage", inspectorJSONHandler(s.getTelemetryUsage))
	mux.HandleFunc("GET /api/telemetry/calls", inspectorJSONHandler(s.listTelemetryCalls))
	mux.HandleFunc("GET /api/telemetry/calls/{call_id}", inspectorJSONHandler(s.getTelemetryCall))
	mux.HandleFunc("GET /api/telemetry/calls/{call_id}/raw", inspectorJSONHandler(s.getTelemetryCallRaw))
}

func inspectorJSONHandler(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		resp, err := fn(r)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) getTelemetryUsage(r *http.Request) (any, error) {
	query, err := parseInspectorUsageQuery(r)
	if err != nil {
		return nil, err
	}
	storageStats, err := s.telemetry.StorageStats(r.Context())
	if err != nil {
		return nil, err
	}
	st, err := s.sessionStore()
	if err != nil {
		return nil, err
	}
	return queryInspectorUsage(r.Context(), st, query, storageStats, time.Now().UTC())
}

func (s *Server) listTelemetryCalls(r *http.Request) (any, error) {
	filter, limit, err := parseInspectorCallsQuery(r)
	if err != nil {
		return nil, err
	}
	enabled, err := s.telemetry.DetailCaptureEnabled(r.Context())
	if err != nil {
		return nil, err
	}
	filter.Limit, filter.OrderDesc = limit+1, true
	records, err := s.telemetry.ListWireCalls(r.Context(), filter)
	if err != nil {
		return nil, err
	}
	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	if records == nil {
		records = []telemetry.WireCallRecord{}
	}
	var nextBefore *int64
	if hasMore && len(records) > 0 {
		seq := records[len(records)-1].CaptureSeq
		nextBefore = &seq
	}
	return inspectorCallsResponse{
		DetailCaptureEnabled: enabled, Items: records, HasMore: hasMore, NextBeforeCaptureSeq: nextBefore,
	}, nil
}

func (s *Server) getTelemetryCall(r *http.Request) (any, error) {
	callID, err := pathIDParam(r, "call_id")
	if err != nil {
		return nil, err
	}
	call, err := s.telemetry.GetWireCall(r.Context(), callID)
	if err != nil {
		return nil, err
	}
	manifest, err := s.telemetry.GetContextManifest(r.Context(), callID)
	if err != nil {
		return nil, err
	}
	if manifest.Blocks == nil {
		manifest.Blocks = []telemetry.ManifestBlock{}
	}
	return inspectorCallDetailResponse{Call: call, Manifest: manifest}, nil
}

func (s *Server) getTelemetryCallRaw(r *http.Request) (any, error) {
	callID, err := pathIDParam(r, "call_id")
	if err != nil {
		return nil, err
	}
	q, err := parseRawQuery(r)
	if err != nil {
		return nil, err
	}
	chunkHash, hasChunkHash, err := singleQueryValue(q, "chunk_hash")
	if err != nil {
		return nil, err
	}
	if hasChunkHash {
		if !isValidLowerHexSHA256(chunkHash) {
			return nil, invalidFieldError("chunk_hash", "chunk_hash must be a 64-character lowercase hex SHA-256 digest")
		}
		manifest, err := s.telemetry.GetContextManifest(r.Context(), callID)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(manifest.Blocks, func(b telemetry.ManifestBlock) bool { return b.ContentHash == chunkHash }) {
			return nil, newAPIError(http.StatusNotFound, ErrCodeNotFound, "chunk does not belong to wire call", nil)
		}
		chunk, err := s.telemetry.GetChunk(r.Context(), chunkHash)
		if err != nil {
			return nil, err
		}
		return inspectorRawChunkResponse{
			Mode: inspectorRawModeChunk, CallID: callID, ChunkHash: chunk.SHA256,
			ContentType: chunk.ContentType, ByteSize: chunk.ByteSize,
			EstimatedTokens: chunk.EstimatedTokens, BodyText: string(chunk.Body),
		}, nil
	}

	rec, err := s.telemetry.ReconstructWireCall(r.Context(), callID)
	if err != nil {
		return nil, err
	}
	headers := rec.Headers
	if headers == nil {
		headers = http.Header{}
	}
	notes := rec.Call.RedactionNotes
	if notes == nil {
		notes = []telemetry.RedactionNote{}
	}
	return inspectorRawRequestResponse{
		Mode: inspectorRawModeRequest, CallID: rec.Call.ID, Method: rec.Method, URL: rec.URL,
		Headers: headers, BodyFormat: rec.Call.BodyFormat, BodySHA256: rec.Call.BodySHA256,
		BodyBytes: rec.Call.BodyBytes, BodyText: string(rec.Body), RedactionNotes: notes,
	}, nil
}

func parseRawQuery(r *http.Request) (url.Values, error) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return url.Values{}, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	return q, nil
}

func parseInspectorUsageQuery(r *http.Request) (inspectorUsageQuery, error) {
	q, err := parseRawQuery(r)
	if err != nil {
		return inspectorUsageQuery{}, err
	}
	var out inspectorUsageQuery
	for _, f := range []struct {
		name string
		dst  *string
		id   bool
	}{
		{"scope", &out.scope, false},
		{"session_id", &out.sessionID, true},
		{"project_id", &out.projectID, true},
		{"window", &out.window, false},
	} {
		v, _, err := singleQueryValue(q, f.name)
		if err != nil {
			return inspectorUsageQuery{}, err
		}
		if f.id {
			if err := validateOptionalID(v, f.name); err != nil {
				return inspectorUsageQuery{}, err
			}
		}
		*f.dst = v
	}
	if out.sessionID != "" && out.projectID != "" {
		return inspectorUsageQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "session_id and project_id are mutually exclusive", nil)
	}
	if out.scope == "" {
		switch {
		case out.sessionID != "":
			out.scope = inspectorScopeSession
		case out.projectID != "":
			out.scope = inspectorScopeProject
		default:
			out.scope = inspectorScopeGlobal
		}
	}
	switch out.scope {
	case inspectorScopeSession:
		if out.sessionID == "" {
			return inspectorUsageQuery{}, invalidFieldError("session_id", "session_id is required when scope is session")
		}
	case inspectorScopeProject:
		if out.projectID == "" {
			return inspectorUsageQuery{}, invalidFieldError("project_id", "project_id is required when scope is project")
		}
	case inspectorScopeGlobal:
		if out.sessionID != "" || out.projectID != "" {
			return inspectorUsageQuery{}, invalidFieldError("scope", "session_id and project_id must not be set when scope is global")
		}
	default:
		return inspectorUsageQuery{}, invalidFieldError("scope", fmt.Sprintf("invalid scope %q", out.scope))
	}
	if out.window == "" {
		out.window = inspectorWindowAll
	}
	if out.window != inspectorWindowToday && out.window != inspectorWindow7d && out.window != inspectorWindowAll {
		return inspectorUsageQuery{}, invalidFieldError("window", fmt.Sprintf("invalid window %q", out.window))
	}
	return out, nil
}

func parseInspectorCallsQuery(r *http.Request) (telemetry.ListWireCallsFilter, int, error) {
	q, err := parseRawQuery(r)
	if err != nil {
		return telemetry.ListWireCallsFilter{}, 0, err
	}
	var filter telemetry.ListWireCallsFilter
	for _, f := range []struct {
		name string
		dst  *string
		isID bool
	}{
		{"session_id", &filter.SessionID, true},
		{"run_id", &filter.RunID, true},
		{"purpose", &filter.Purpose, false},
		{"provider", &filter.Provider, false},
		{"model", &filter.Model, false},
	} {
		v, ok, err := singleQueryValue(q, f.name)
		if err != nil {
			return filter, 0, err
		}
		if !ok || v == "" {
			continue
		}
		if f.isID {
			if err := validateOptionalID(v, f.name); err != nil {
				return filter, 0, err
			}
			*f.dst = v
		} else {
			*f.dst = strings.TrimSpace(v)
		}
	}
	if n, ok, err := parseOptionalIntQuery(q, "step_no", 0, math.MaxInt); err != nil {
		return filter, 0, err
	} else if ok {
		v := int(n)
		filter.StepNo = &v
	}
	if seq, ok, err := parseOptionalIntQuery(q, "before_capture_seq", 1, math.MaxInt64); err != nil {
		return filter, 0, err
	} else if ok {
		filter.BeforeCaptureSeq = seq
	}
	limit := defaultInspectorCallsLimit
	if n, ok, err := parseOptionalIntQuery(q, "limit", 1, maxInspectorCallsLimit); err != nil {
		return filter, 0, err
	} else if ok {
		limit = int(n)
	}
	return filter, limit, nil
}

func parseOptionalIntQuery(q url.Values, name string, minVal, maxVal int64) (int64, bool, error) {
	v, ok, err := singleQueryValue(q, name)
	if err != nil || !ok {
		return 0, false, err
	}
	n, parseErr := strconv.ParseInt(v, 10, 64)
	if parseErr != nil || n < minVal || n > maxVal {
		details := map[string]any{"field": name, "min": minVal}
		if maxVal < math.MaxInt64 && maxVal != math.MaxInt {
			details["max"] = maxVal
		}
		return 0, false, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, fmt.Sprintf("invalid %s query parameter", name), details)
	}
	return n, true, nil
}

func (a *inspectorUsageStats) add(usage *model.Usage, cost model.Cost) {
	a.Calls++
	if usage.IsValid() {
		a.Usage.UncachedInputTokens = addSatInt64(a.Usage.UncachedInputTokens, usage.UncachedInputTokens)
		a.Usage.CacheReadTokens = addSatInt64(a.Usage.CacheReadTokens, usage.CacheReadTokens)
		a.Usage.CacheWriteTokens = addSatInt64(a.Usage.CacheWriteTokens, usage.CacheWriteTokens)
		a.Usage.OutputTokens = addSatInt64(a.Usage.OutputTokens, usage.OutputTokens)
		a.Usage.ReasoningTokens = addSatInt64(a.Usage.ReasoningTokens, usage.ReasoningTokens)
		if usage.HasCacheBreakdown {
			a.Usage.HasCacheBreakdown = true
		}
	}
	// Invariant #5 §3.2 #6: unknown/missing cost is counted separately and never coerced into 0.
	if (cost.Status == model.CostStatusExact || cost.Status == model.CostStatusEstimated) &&
		cost.CostUSD != nil && isValidNonNegFloat64(*cost.CostUSD) {
		if next := a.KnownCostUSD + *cost.CostUSD; isValidNonNegFloat64(next) {
			a.KnownCostUSD = next
			if cost.Status == model.CostStatusExact {
				a.ExactCostCalls++
			} else {
				a.EstimatedCostCalls++
			}
			return
		}
	}
	a.UnknownCostCalls++
}

type usageModelKey struct{ provider, model string }

type usageRollup struct {
	total     inspectorUsageStats
	byPurpose map[string]*inspectorUsageStats
	byModel   map[usageModelKey]*inspectorUsageStats
}

func (r *usageRollup) fold(purpose, provider, modelName string, usage *model.Usage, cost model.Cost) {
	purpose = cmp.Or(strings.TrimSpace(purpose), string(model.UsagePurposeMain))
	r.total.add(usage, cost)
	if r.byPurpose[purpose] == nil {
		r.byPurpose[purpose] = &inspectorUsageStats{}
	}
	r.byPurpose[purpose].add(usage, cost)
	mKey := usageModelKey{strings.TrimSpace(provider), strings.TrimSpace(modelName)}
	if r.byModel[mKey] == nil {
		r.byModel[mKey] = &inspectorUsageStats{}
	}
	r.byModel[mKey].add(usage, cost)
}

func queryInspectorUsage(
	ctx context.Context, st *store.Store, query inspectorUsageQuery, storage telemetry.StorageStats, now time.Time,
) (inspectorUsageResponse, error) {
	cutoff, hasCutoff := usageWindowCutoff(query.window, now)
	rollup := &usageRollup{
		byPurpose: make(map[string]*inspectorUsageStats),
		byModel:   make(map[usageModelKey]*inspectorUsageStats),
	}
	err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := verifyUsageScopeTargetTx(ctx, tx, query); err != nil {
			return err
		}
		if err := rollupMessageUsageTx(ctx, tx, query, cutoff, hasCutoff, rollup); err != nil {
			return err
		}
		return rollupCompactionUsageTx(ctx, tx, query, cutoff, hasCutoff, rollup)
	})
	if err != nil {
		return inspectorUsageResponse{}, err
	}

	byPurpose := make([]inspectorPurposeUsage, 0, len(rollup.byPurpose))
	for purpose, acc := range rollup.byPurpose {
		byPurpose = append(byPurpose, inspectorPurposeUsage{Purpose: purpose, inspectorUsageStats: *acc})
	}
	slices.SortFunc(byPurpose, func(a, b inspectorPurposeUsage) int {
		return cmp.Or(cmp.Compare(purposeSortRank(a.Purpose), purposeSortRank(b.Purpose)), cmp.Compare(a.Purpose, b.Purpose))
	})

	byModel := make([]inspectorModelUsage, 0, len(rollup.byModel))
	for key, acc := range rollup.byModel {
		byModel = append(byModel, inspectorModelUsage{Provider: key.provider, Model: key.model, inspectorUsageStats: *acc})
	}
	slices.SortFunc(byModel, func(a, b inspectorModelUsage) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
	})

	return inspectorUsageResponse{
		Scope: query.scope, SessionID: query.sessionID, ProjectID: query.projectID, Window: query.window,
		TotalCalls: rollup.total.Calls, Usage: rollup.total.Usage, KnownCostUSD: rollup.total.KnownCostUSD,
		ExactCostCalls: rollup.total.ExactCostCalls, EstimatedCostCalls: rollup.total.EstimatedCostCalls,
		UnknownCostCalls: rollup.total.UnknownCostCalls, ByPurpose: byPurpose, ByModel: byModel, Storage: storage,
	}, nil
}

func verifyUsageScopeTargetTx(ctx context.Context, tx *sql.Tx, query inspectorUsageQuery) error {
	var sqlStmt, id string
	switch query.scope {
	case inspectorScopeSession:
		sqlStmt, id = `SELECT 1 FROM sessions WHERE id = ?`, query.sessionID
	case inspectorScopeProject:
		sqlStmt, id = `SELECT 1 FROM projects WHERE id = ?`, query.projectID
	default:
		return nil
	}
	var exists int
	if err := tx.QueryRowContext(ctx, sqlStmt, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	return nil
}

func buildScopedUsageSQL(table, alias, cols, extraWhere string, query inspectorUsageQuery, cutoff time.Time, hasCutoff bool) (string, []any) {
	var qb strings.Builder
	var conds []string
	var args []any
	fmt.Fprintf(&qb, `SELECT %s FROM %s %s`, cols, table, alias)
	switch query.scope {
	case inspectorScopeProject:
		fmt.Fprintf(&qb, ` JOIN sessions s ON s.id = %s.session_id`, alias)
		conds = append(conds, `s.project_id = ?`)
		args = append(args, query.projectID)
	case inspectorScopeSession:
		conds = append(conds, alias+`.session_id = ?`)
		args = append(args, query.sessionID)
	}
	if extraWhere != "" {
		conds = append(conds, extraWhere)
	}
	if hasCutoff {
		// Pad SQL lower bound by 1s to avoid RFC3339 vs RFC3339Nano string-ordering drift; exact check follows in Go.
		conds = append(conds, alias+`.created_at >= ?`)
		args = append(args, cutoff.Add(-time.Second).UTC().Format(inspectorFixedRFC3339NanoUTC))
	}
	if len(conds) > 0 {
		qb.WriteString(` WHERE ` + strings.Join(conds, ` AND `))
	}
	return qb.String(), args
}

func rollupMessageUsageTx(ctx context.Context, tx *sql.Tx, query inspectorUsageQuery, cutoff time.Time, hasCutoff bool, rollup *usageRollup) error {
	sqlStmt, args := buildScopedUsageSQL(
		"messages", "m",
		"m.provider, m.model, m.usage_json, m.cost_usd, m.cost_status, m.metadata_json, m.created_at",
		"m.role = 'assistant'", query, cutoff, hasCutoff,
	)
	rows, err := tx.QueryContext(ctx, sqlStmt, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			provider, modelName, costStatus, metaRaw, createdRaw string
			usageRaw                                             sql.NullString
			costUSD                                              sql.NullFloat64
		)
		if err := rows.Scan(&provider, &modelName, &usageRaw, &costUSD, &costStatus, &metaRaw, &createdRaw); err != nil {
			return err
		}
		if hasCutoff && !timestampAtOrAfter(createdRaw, cutoff) {
			continue
		}
		var usage *model.Usage
		if usageRaw.Valid && strings.TrimSpace(usageRaw.String) != "" {
			var decoded model.Usage
			if json.Unmarshal([]byte(usageRaw.String), &decoded) == nil && decoded.IsValid() {
				usage = &decoded
			}
		}
		cost := model.Cost{Status: model.CostStatus(costStatus)}
		if costUSD.Valid {
			v := costUSD.Float64
			cost.CostUSD = &v
		}
		rollup.fold(messageUsagePurpose(metaRaw), provider, modelName, usage, cost)
	}
	return rows.Err()
}

type compactionUsageMeta struct {
	Purpose      string              `json:"purpose"`
	Trigger      string              `json:"trigger"`
	Usage        *model.Usage        `json:"usage"`
	Cost         *model.Cost         `json:"cost"`
	CostUSD      *float64            `json:"cost_usd"`
	CostStatus   model.CostStatus    `json:"cost_status"`
	UsageRecords []model.UsageRecord `json:"usage_records"`
}

func rollupCompactionUsageTx(ctx context.Context, tx *sql.Tx, query inspectorUsageQuery, cutoff time.Time, hasCutoff bool, rollup *usageRollup) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 'context_compactions'`).Scan(&tableCount); err != nil || tableCount == 0 {
		return err
	}
	sqlStmt, args := buildScopedUsageSQL("context_compactions", "c", "c.provider, c.model, c.metadata_json, c.created_at", "", query, cutoff, hasCutoff)
	rows, err := tx.QueryContext(ctx, sqlStmt, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var provider, modelName, metaRaw, createdRaw string
		if err := rows.Scan(&provider, &modelName, &metaRaw, &createdRaw); err != nil {
			return err
		}
		if hasCutoff && !timestampAtOrAfter(createdRaw, cutoff) {
			continue
		}
		var meta compactionUsageMeta
		if strings.TrimSpace(metaRaw) == "" || json.Unmarshal([]byte(metaRaw), &meta) != nil {
			continue
		}
		defaultPurpose := compactionUsagePurpose(meta.Purpose, meta.Trigger)
		if len(meta.UsageRecords) > 0 {
			for _, rec := range meta.UsageRecords {
				rollup.fold(cmp.Or(strings.TrimSpace(string(rec.Purpose)), defaultPurpose), provider, modelName, rec.Usage, rec.Cost)
			}
			continue
		}
		if meta.Usage == nil && meta.Cost == nil && meta.CostUSD == nil && meta.CostStatus == "" {
			continue
		}
		cost := model.Cost{CostUSD: meta.CostUSD, Status: meta.CostStatus}
		if meta.Cost != nil {
			cost = *meta.Cost
		}
		rollup.fold(defaultPurpose, provider, modelName, meta.Usage, cost)
	}
	return rows.Err()
}

func usageWindowCutoff(window string, now time.Time) (time.Time, bool) {
	utc := now.UTC()
	switch window {
	case inspectorWindowToday:
		y, m, d := utc.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), true
	case inspectorWindow7d:
		return utc.Add(-7 * 24 * time.Hour), true
	default:
		return time.Time{}, false
	}
}

func timestampAtOrAfter(raw string, cutoff time.Time) bool {
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	return err == nil && !ts.UTC().Before(cutoff)
}

func messageUsagePurpose(metaRaw string) string {
	var meta struct {
		Purpose string `json:"purpose"`
		Source  string `json:"source"`
	}
	if strings.TrimSpace(metaRaw) == "" || json.Unmarshal([]byte(metaRaw), &meta) != nil {
		return string(model.UsagePurposeMain)
	}
	if p := strings.TrimSpace(meta.Purpose); p != "" {
		return p
	}
	if s := strings.TrimSpace(meta.Source); s == string(model.UsagePurposeCompaction) || s == "handoff" {
		return s
	}
	return string(model.UsagePurposeMain)
}

func compactionUsagePurpose(purpose, trigger string) string {
	if p := strings.TrimSpace(purpose); p != "" {
		return p
	}
	if strings.EqualFold(strings.TrimSpace(trigger), "handoff") {
		return "handoff"
	}
	return string(model.UsagePurposeCompaction)
}

func purposeSortRank(purpose string) int {
	switch purpose {
	case string(model.UsagePurposeMain):
		return 0
	case string(model.UsagePurposeCompaction):
		return 1
	case "handoff":
		return 2
	default:
		return 3
	}
}

func isValidLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}
	return true
}

func isValidNonNegFloat64(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

func addSatInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
