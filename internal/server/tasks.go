package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

const (
	// maxTaskOutputLimitBytes bounds the limit_bytes query parameter for GET /api/tasks/{task_id}/output (1 MiB).
	maxTaskOutputLimitBytes = 1 << 20
	taskKindBash            = "bash"
)

type taskSnapshotDTO struct {
	TaskID      string               `json:"task_id"`
	Kind        string               `json:"kind"`
	SessionID   string               `json:"session_id"`
	RunID       string               `json:"run_id,omitempty"`
	ActionID    string               `json:"action_id,omitempty"`
	Command     string               `json:"command"`
	Cwd         string               `json:"cwd"`
	Status      workspace.TaskStatus `json:"status"`
	Daemon      bool                 `json:"daemon"`
	PID         int                  `json:"pid,omitempty"`
	ExitCode    *int                 `json:"exit_code,omitempty"`
	OutputBytes int64                `json:"output_bytes"`
	DurationMs  int64                `json:"duration_ms"`
	StartedAt   time.Time            `json:"started_at"`
	FinishedAt  *time.Time           `json:"finished_at,omitempty"`
	Error       string               `json:"error,omitempty"`
}

type sessionTasksResponse struct {
	SessionID string            `json:"session_id"`
	Tasks     []taskSnapshotDTO `json:"tasks"`
}

type taskOutputResponse struct {
	TaskID     string               `json:"task_id"`
	Status     workspace.TaskStatus `json:"status"`
	Output     string               `json:"output"`
	Offset     int64                `json:"offset"`
	NextOffset int64                `json:"next_offset"`
	TotalBytes int64                `json:"total_bytes"`
	EOF        bool                 `json:"eof"`
	Truncated  bool                 `json:"truncated"`
}

type taskInputRequest struct {
	Data          patchField[string] `json:"data"`
	AppendNewline patchField[bool]   `json:"append_newline"`
}

type taskInputResponse struct {
	TaskID       string               `json:"task_id"`
	Status       workspace.TaskStatus `json:"status"`
	BytesWritten int                  `json:"bytes_written"`
}

type taskOutputQuery struct {
	offset     int64
	limitBytes int
}

func (s *Server) registerTaskRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sessions/{session_id}/tasks", s.handleListSessionTasks)
	mux.HandleFunc("GET /api/tasks/{task_id}", s.handleGetTask)
	mux.HandleFunc("GET /api/tasks/{task_id}/output", s.handleGetTaskOutput)
	mux.HandleFunc("POST /api/tasks/{task_id}/input", s.handleWriteTaskInput)
	mux.HandleFunc("POST /api/tasks/{task_id}/stop", s.handleStopTask)
}

func (s *Server) processManager() (*workspace.ProcessManager, error) {
	if s == nil || s.runtime == nil || s.runtime.IsClosed() {
		return nil, core.ErrRuntimeClosed
	}
	if s.processes == nil {
		return nil, newAPIError(http.StatusNotFound, ErrCodeNotFound, "process manager is not enabled", nil)
	}
	return s.processes, nil
}

func (s *Server) handleListSessionTasks(w http.ResponseWriter, r *http.Request) {
	pm, err := s.processManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sessionID, err := pathIDParam(r, "session_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	includeFinished, err := parseOptionalBoolQuery(r, "include_finished")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	st, err := s.sessionStore()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if _, err := st.GetSession(r.Context(), sessionID); err != nil {
		writeAPIError(w, err)
		return
	}

	snaps := pm.ListTasks(workspace.TaskListFilter{
		SessionID:       sessionID,
		IncludeFinished: includeFinished,
	})
	items := make([]taskSnapshotDTO, len(snaps))
	for i := range snaps {
		items[i] = toTaskSnapshotDTO(snaps[i])
	}
	writeJSON(w, http.StatusOK, sessionTasksResponse{
		SessionID: sessionID,
		Tasks:     items,
	})
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	pm, err := s.processManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	taskID, err := pathIDParam(r, "task_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	snap, err := pm.GetTask(taskID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toTaskSnapshotDTO(snap))
}

func (s *Server) handleGetTaskOutput(w http.ResponseWriter, r *http.Request) {
	pm, err := s.processManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	taskID, err := pathIDParam(r, "task_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseTaskOutputQuery(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := pm.ReadTaskOutput(workspace.TaskOutputRequest{
		TaskID:     taskID,
		Offset:     q.offset,
		LimitBytes: q.limitBytes,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, taskOutputResponse{
		TaskID:     res.TaskID,
		Status:     res.Status,
		Output:     res.Output,
		Offset:     res.Offset,
		NextOffset: res.NextOffset,
		TotalBytes: res.TotalBytes,
		EOF:        res.EOF,
		Truncated:  res.Truncated,
	})
}

func (s *Server) handleWriteTaskInput(w http.ResponseWriter, r *http.Request) {
	pm, err := s.processManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	taskID, err := pathIDParam(r, "task_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	payload, err := parseTaskInputRequest(w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := pm.WriteTaskInput(r.Context(), taskID, payload); err != nil {
		writeAPIError(w, err)
		return
	}
	status := workspace.TaskStatusRunning
	if snap, snapErr := pm.GetTask(taskID); snapErr == nil {
		status = snap.Status
	}
	writeJSON(w, http.StatusOK, taskInputResponse{
		TaskID:       taskID,
		Status:       status,
		BytesWritten: len(payload),
	})
}

func (s *Server) handleStopTask(w http.ResponseWriter, r *http.Request) {
	pm, err := s.processManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	taskID, err := pathIDParam(r, "task_id")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := decodeEmptyActionBody(w, r); err != nil {
		writeAPIError(w, err)
		return
	}
	snap, err := pm.StopTask(r.Context(), taskID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toTaskSnapshotDTO(snap))
}

func parseTaskOutputQuery(r *http.Request) (taskOutputQuery, error) {
	var out taskOutputQuery
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return out, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return taskOutputQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	if val, ok, err := singleQueryValue(q, "offset"); err != nil {
		return taskOutputQuery{}, err
	} else if ok && val != "" {
		n, parseErr := strconv.ParseInt(val, 10, 64)
		if parseErr != nil || n < 0 {
			return taskOutputQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				"offset must be an integer >= 0",
				map[string]any{"field": "offset", "min": 0},
			)
		}
		out.offset = n
	}
	if val, ok, err := singleQueryValue(q, "limit_bytes"); err != nil {
		return taskOutputQuery{}, err
	} else if ok && val != "" {
		n, parseErr := strconv.Atoi(val)
		if parseErr != nil || n < 1 || n > maxTaskOutputLimitBytes {
			return taskOutputQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				fmt.Sprintf("limit_bytes must be an integer between 1 and %d", maxTaskOutputLimitBytes),
				map[string]any{"field": "limit_bytes", "min": 1, "max": maxTaskOutputLimitBytes},
			)
		}
		out.limitBytes = n
	}
	return out, nil
}

func parseTaskInputRequest(w http.ResponseWriter, r *http.Request) (string, error) {
	req, err := decodeJSONObject[taskInputRequest](w, r)
	if err != nil {
		return "", err
	}
	if !req.Data.set || req.Data.null {
		return "", invalidFieldError("data", "data must be a string")
	}
	if req.AppendNewline.set && req.AppendNewline.null {
		return "", invalidFieldError("append_newline", "append_newline must not be null")
	}
	appendNL := !req.AppendNewline.set || req.AppendNewline.value
	if req.Data.value == "" && !appendNL {
		return "", invalidFieldError("data", "data must not be empty when append_newline is false")
	}
	payload := req.Data.value
	if appendNL && !strings.HasSuffix(payload, "\n") {
		payload += "\n"
	}
	return payload, nil
}

func toTaskSnapshotDTO(snap workspace.TaskSnapshot) taskSnapshotDTO {
	var exitCopy *int
	if snap.ExitCode != nil {
		c := *snap.ExitCode
		exitCopy = &c
	}
	return taskSnapshotDTO{
		TaskID:      snap.TaskID,
		Kind:        taskKindBash,
		SessionID:   snap.SessionID,
		RunID:       snap.RunID,
		ActionID:    snap.ActionID,
		Command:     snap.Command,
		Cwd:         snap.Cwd,
		Status:      snap.Status,
		Daemon:      snap.Daemon,
		PID:         snap.PID,
		ExitCode:    exitCopy,
		OutputBytes: snap.OutputBytes,
		DurationMs:  snap.DurationMs,
		StartedAt:   snap.StartedAt.UTC(),
		FinishedAt:  utcTimePtr(snap.FinishedAt),
		Error:       snap.Error,
	}
}
