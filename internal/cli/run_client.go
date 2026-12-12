package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	cliAPITimeout       = 15 * time.Second
	maxAPIErrorBodyRead = 64 << 10
	maxMessagesPageSize = 200
)

type cliAPIClient struct {
	baseURL   string
	apiClient *http.Client
	sseClient *http.Client
}

func newCLIAPIClient(baseURL string) *cliAPIClient {
	return &cliAPIClient{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiClient: &http.Client{Timeout: cliAPITimeout},
		sseClient: &http.Client{},
	}
}

type apiHealthResp struct {
	Status  string `json:"status"`
	HomeDir string `json:"home_dir"`
}

type apiSession struct {
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	Title       string     `json:"title"`
	ActiveModel string     `json:"active_model"`
	Paused      bool       `json:"paused"`
	ArchivedAt  *time.Time `json:"archived_at"`
	Version     int64      `json:"version"`
}

type apiSendMessageResp struct {
	EventID        string                 `json:"event_id"`
	IdempotencyKey string                 `json:"idempotency_key"`
	SessionID      string                 `json:"session_id"`
	Status         store.InboxEventStatus `json:"status"`
	RunID          string                 `json:"run_id"`
	Deduplicated   bool                   `json:"deduplicated"`
}

type apiInboxEvent struct {
	EventID        string                 `json:"event_id"`
	IdempotencyKey string                 `json:"idempotency_key"`
	SessionID      string                 `json:"session_id"`
	Type           string                 `json:"type"`
	Status         store.InboxEventStatus `json:"status"`
	RunID          string                 `json:"run_id"`
}

type apiRun struct {
	ID           string             `json:"id"`
	SessionID    string             `json:"session_id"`
	Status       store.RunStatus    `json:"status"`
	CurrentStep  int                `json:"current_step"`
	Epoch        int64              `json:"epoch"`
	StopReason   model.StopReason   `json:"stop_reason"`
	ErrorMessage string             `json:"error_message"`
	UsageTotal   model.UsageSummary `json:"usage_total"`
	UpdatedAt    time.Time          `json:"updated_at"`
}

func (r apiRun) toReconciled() reconciledRun {
	return reconciledRun(r)
}

type apiAbortRunResp struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	Aborted   bool   `json:"aborted"`
}

type apiMessage struct {
	ID           string               `json:"id"`
	SessionID    string               `json:"session_id"`
	Seq          int64                `json:"seq"`
	RunID        string               `json:"run_id"`
	StepNo       int                  `json:"step_no"`
	Role         model.Role           `json:"role"`
	Content      []model.ContentBlock `json:"content"`
	Provider     string               `json:"provider"`
	WireAPI      model.WireAPI        `json:"wire_api"`
	Model        string               `json:"model"`
	StopReason   model.StopReason     `json:"stop_reason"`
	ErrorMessage string               `json:"error_message"`
	Usage        *model.Usage         `json:"usage"`
	Cost         model.Cost           `json:"cost"`
	CreatedAt    time.Time            `json:"created_at"`
}

func (m apiMessage) toReconciled() reconciledMessage {
	return reconciledMessage(m)
}

type apiPage[T any] struct {
	Items      []T    `json:"items"`
	NextMarker string `json:"next_marker"`
	HasMore    bool   `json:"has_more"`
}

type apiClientError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiClientError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("server error (%d %s): %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("server returned HTTP %d: %s", e.Status, e.Message)
}

func (c *cliAPIClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) (core.EventCursor, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return core.EventCursor{}, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return core.EventCursor{}, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.apiClient.Do(req)
	if err != nil {
		return core.EventCursor{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	cursor := parseHeaderCursor(resp.Header)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cursor, decodeAPIResponseError(resp)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return cursor, fmt.Errorf("decode %s %s response: %w", method, path, err)
		}
	}
	return cursor, nil
}

func parseHeaderCursor(h http.Header) core.EventCursor {
	inst := strings.TrimSpace(h.Get(server.EventInstanceHeader))
	seqStr := strings.TrimSpace(h.Get(server.SnapshotSeqHeader))
	var seq uint64
	if seqStr != "" {
		if parsed, err := strconv.ParseUint(seqStr, 10, 64); err == nil {
			seq = parsed
		}
	}
	return core.EventCursor{InstanceID: inst, Seq: seq}
}

func decodeAPIResponseError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBodyRead))
	var env server.ErrorEnvelope
	if json.Unmarshal(raw, &env) == nil && env.Error.Code != "" {
		return &apiClientError{
			Status:  resp.StatusCode,
			Code:    env.Error.Code,
			Message: env.Error.Message,
		}
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &apiClientError{Status: resp.StatusCode, Message: msg}
}

func (c *cliAPIClient) createSession(ctx context.Context, projectID, activeModel string) (apiSession, core.EventCursor, error) {
	body := make(map[string]any)
	if projectID != "" {
		body["project_id"] = projectID
	}
	if activeModel != "" {
		body["active_model"] = activeModel
	}
	var sess apiSession
	cursor, err := c.doJSON(ctx, http.MethodPost, "/api/sessions", body, &sess)
	return sess, cursor, err
}

func (c *cliAPIClient) getSession(ctx context.Context, sessionID string) (apiSession, core.EventCursor, error) {
	var sess apiSession
	cursor, err := c.doJSON(ctx, http.MethodGet, "/api/sessions/"+url.PathEscape(sessionID), nil, &sess)
	return sess, cursor, err
}

func (c *cliAPIClient) getModels(ctx context.Context) (model.GroupedModels, core.EventCursor, error) {
	var grouped model.GroupedModels
	cursor, err := c.doJSON(ctx, http.MethodGet, "/api/models", nil, &grouped)
	return grouped, cursor, err
}

func (c *cliAPIClient) sendMessage(ctx context.Context, sessionID, idemKey, text string) (apiSendMessageResp, core.EventCursor, error) {
	body := map[string]any{
		"idempotency_key": idemKey,
		"text":            text,
	}
	var out apiSendMessageResp
	cursor, err := c.doJSON(ctx, http.MethodPost, "/api/sessions/"+url.PathEscape(sessionID)+"/messages", body, &out)
	return out, cursor, err
}

func (c *cliAPIClient) getInboxEvent(ctx context.Context, eventID string) (apiInboxEvent, core.EventCursor, error) {
	var out apiInboxEvent
	cursor, err := c.doJSON(ctx, http.MethodGet, "/api/inbox/"+url.PathEscape(eventID), nil, &out)
	return out, cursor, err
}

func (c *cliAPIClient) getRun(ctx context.Context, runID string) (apiRun, core.EventCursor, error) {
	var out apiRun
	cursor, err := c.doJSON(ctx, http.MethodGet, "/api/runs/"+url.PathEscape(runID), nil, &out)
	return out, cursor, err
}

func (c *cliAPIClient) abortRun(ctx context.Context, runID string) (apiAbortRunResp, core.EventCursor, error) {
	var out apiAbortRunResp
	cursor, err := c.doJSON(ctx, http.MethodPost, "/api/runs/"+url.PathEscape(runID)+"/abort", struct{}{}, &out)
	return out, cursor, err
}

func (c *cliAPIClient) listSessionMessagesAfter(ctx context.Context, sessionID string, afterSeq int64) ([]reconciledMessage, core.EventCursor, error) {
	marker := ""
	if afterSeq > 0 {
		marker = strconv.FormatInt(afterSeq, 10)
	}
	var (
		all         []reconciledMessage
		firstCursor core.EventCursor
		hasCursor   bool
	)
	for {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(maxMessagesPageSize))
		if marker != "" {
			q.Set("marker", marker)
		}
		path := "/api/sessions/" + url.PathEscape(sessionID) + "/messages?" + q.Encode()
		var page apiPage[apiMessage]
		cursor, err := c.doJSON(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			var apiErr *apiClientError
			if marker != "" && errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest {
				marker = ""
				all = nil
				hasCursor = false
				continue
			}
			return nil, firstCursor, err
		}
		if !hasCursor {
			firstCursor = cursor
			hasCursor = true
		}
		for i := range page.Items {
			all = append(all, page.Items[i].toReconciled())
		}
		if !page.HasMore || page.NextMarker == "" {
			break
		}
		marker = page.NextMarker
	}
	return all, firstCursor, nil
}

func (c *cliAPIClient) openEvents(ctx context.Context, sessionID string, cursor core.EventCursor) (*http.Response, error) {
	q := url.Values{}
	if sessionID != "" {
		q.Set("session_id", sessionID)
	}
	if cursor.InstanceID != "" {
		q.Set("after_seq", strconv.FormatUint(cursor.Seq, 10))
		q.Set("instance_id", cursor.InstanceID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/events?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.sseClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, decodeAPIResponseError(resp)
	}
	return resp, nil
}

func readSSEEvents(ctx context.Context, body io.Reader, out chan<- core.Event) error {
	br := bufio.NewReader(body)
	var (
		hasFields bool
		dataLines []string
	)
	flush := func() error {
		if !hasFields || len(dataLines) == 0 {
			hasFields = false
			dataLines = nil
			return nil
		}
		raw := strings.Join(dataLines, "\n")
		hasFields = false
		dataLines = nil
		var ev core.Event
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return fmt.Errorf("decode SSE event JSON: %w", err)
		}
		select {
		case out <- ev:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil && line == "" {
			if errors.Is(err, io.EOF) {
				if flushErr := flush(); flushErr != nil {
					return flushErr
				}
				return io.EOF
			}
			return err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if flushErr := flush(); flushErr != nil {
				return flushErr
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return io.EOF
				}
				return err
			}
			continue
		}
		if strings.HasPrefix(trimmed, ":") {
			if err != nil && errors.Is(err, io.EOF) {
				return io.EOF
			}
			continue
		}
		hasFields = true
		field, val, _ := strings.Cut(trimmed, ":")
		val = strings.TrimPrefix(val, " ")
		if field == "data" {
			dataLines = append(dataLines, val)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if flushErr := flush(); flushErr != nil {
					return flushErr
				}
				return io.EOF
			}
			return err
		}
	}
}
