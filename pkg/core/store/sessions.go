package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

const (
	projectCols = `id, name, repo_ref, metadata_json, created_at, updated_at`
	sessionCols = `id, project_id, parent_session_id, forked_up_to_seq,
		title, active_model, thinking_level, paused, archived_at, version, metadata_json, created_at, updated_at`
	sessionColsLegacyNoThinking = `id, project_id, parent_session_id, forked_up_to_seq,
		title, active_model, '' AS thinking_level, paused, archived_at, version, metadata_json, created_at, updated_at`
)

func (s *Store) sessionSelectCols() string {
	if s != nil && s.legacySessionsNoThinkingLevel {
		return sessionColsLegacyNoThinking
	}
	return sessionCols
}

func validateSessionThinkingLevel(level model.ThinkingLevel) error {
	if level != "" && !level.IsValid() {
		return fmt.Errorf("%w: invalid thinking_level %q", ErrInvalidInput, level)
	}
	return nil
}

// CreateProject persists a new Project, generating a stable ID when p.ID is empty.
func (s *Store) CreateProject(ctx context.Context, p Project) (Project, error) {
	if strings.TrimSpace(p.Name) == "" {
		return Project{}, fmt.Errorf("%w: project name is required", ErrInvalidInput)
	}
	id, err := resolveID(p.ID, IDPrefixProject)
	if err != nil {
		return Project{}, err
	}
	meta, err := normalizeJSON(p.Metadata, "{}", true)
	if err != nil {
		return Project{}, err
	}
	now := nowUTC()
	nowStr := formatTime(now)
	out := Project{ID: id, Name: p.Name, RepoRef: p.RepoRef, Metadata: json.RawMessage(meta), CreatedAt: now, UpdatedAt: now}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctxOrBG(ctx), tx,
			`INSERT INTO projects (`+projectCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
			out.ID, out.Name, out.RepoRef, meta, nowStr, nowStr,
		)
	})
	return out, err
}

// GetProject loads a Project by ID, returning ErrNotFound when absent.
func (s *Store) GetProject(ctx context.Context, id string) (Project, error) {
	return readOne(ctx, s, `SELECT `+projectCols+` FROM projects WHERE id = ?`, scanProject, id)
}

// ListProjects returns all persisted projects ordered deterministically.
func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	return readList(ctx, s, `SELECT `+projectCols+` FROM projects ORDER BY created_at ASC, id ASC`, scanProject)
}

// ListProjectsPage returns a keyset-paginated slice of projects ordered by created_at ASC, id ASC.
// When page.Marker is non-empty, it must match an existing project ID or ErrInvalidMarker (wrapping ErrInvalidInput) is returned.
func (s *Store) ListProjectsPage(ctx context.Context, page PageParams) (PageResult[Project], error) {
	limit, err := resolvePageLimit(page.Limit)
	if err != nil {
		return PageResult[Project]{}, err
	}
	c := ctxOrBG(ctx)
	var rows []Project
	err = s.WithReadTx(c, func(tx *sql.Tx) error {
		query := `SELECT ` + projectCols + ` FROM projects`
		var args []any
		if page.Marker != "" {
			var anchorCreatedAt string
			if err := tx.QueryRowContext(c, `SELECT created_at FROM projects WHERE id = ?`, page.Marker).Scan(&anchorCreatedAt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrInvalidMarker
				}
				return err
			}
			query += ` WHERE (created_at > ? OR (created_at = ? AND id > ?))`
			args = append(args, anchorCreatedAt, anchorCreatedAt, page.Marker)
		}
		query += ` ORDER BY created_at ASC, id ASC LIMIT ?`
		args = append(args, limit+1)
		var qErr error
		rows, qErr = listRows(c, tx, query, scanProject, args...)
		return qErr
	})
	if err != nil {
		return PageResult[Project]{}, err
	}
	return buildPageResult(rows, limit, func(p Project) string { return p.ID }), nil
}

// UpdateProject updates a project's mutable fields, returning ErrNotFound when absent.
func (s *Store) UpdateProject(ctx context.Context, p Project) (Project, error) {
	if p.ID == "" || strings.TrimSpace(p.Name) == "" {
		return Project{}, fmt.Errorf("%w: project id and name are required", ErrInvalidInput)
	}
	meta, err := normalizeJSON(p.Metadata, "{}", true)
	if err != nil {
		return Project{}, err
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Project, error) {
		if err := execAffected(c, tx,
			`UPDATE projects SET name = ?, repo_ref = ?, metadata_json = ?, updated_at = ? WHERE id = ?`,
			p.Name, p.RepoRef, meta, formatTime(nowUTC()), p.ID,
		); err != nil {
			return Project{}, err
		}
		return queryOne(c, tx, `SELECT `+projectCols+` FROM projects WHERE id = ?`, scanProject, p.ID)
	})
}

// DeleteProject removes a project by ID, returning ErrNotFound when absent.
func (s *Store) DeleteProject(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: project id is required", ErrInvalidInput)
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execAffected(ctxOrBG(ctx), tx, `DELETE FROM projects WHERE id = ?`, id)
	})
}

// CreateSession persists a new Session with optimistic Version initialized to 1.
func (s *Store) CreateSession(ctx context.Context, sess Session) (Session, error) {
	if sess.ForkedUpToSeq < 0 {
		return Session{}, fmt.Errorf("%w: negative forked_up_to_seq", ErrInvalidInput)
	}
	if err := validateSessionThinkingLevel(sess.ThinkingLevel); err != nil {
		return Session{}, err
	}
	id, err := resolveID(sess.ID, IDPrefixSession)
	if err != nil {
		return Session{}, err
	}
	meta, err := normalizeJSON(sess.Metadata, "{}", true)
	if err != nil {
		return Session{}, err
	}
	now := nowUTC()
	nowStr := formatTime(now)
	var archivedAt *time.Time
	if sess.ArchivedAt != nil {
		t := sess.ArchivedAt.UTC()
		archivedAt = &t
	}
	out := Session{
		ID: id, ProjectID: sess.ProjectID, ParentSessionID: sess.ParentSessionID,
		ForkedUpToSeq: sess.ForkedUpToSeq, Title: sess.Title, ActiveModel: sess.ActiveModel,
		ThinkingLevel: sess.ThinkingLevel, Paused: sess.Paused, ArchivedAt: archivedAt,
		Version: 1, Metadata: json.RawMessage(meta), CreatedAt: now, UpdatedAt: now,
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctxOrBG(ctx), tx,
			`INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			out.ID, nullString(out.ProjectID), nullString(out.ParentSessionID),
			out.ForkedUpToSeq, out.Title, out.ActiveModel, string(out.ThinkingLevel), boolToInt(out.Paused),
			nullTime(out.ArchivedAt), meta, nowStr, nowStr,
		)
	})
	return out, err
}

// GetSession loads a Session by ID, returning ErrNotFound when absent.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	return readOne(ctx, s, `SELECT `+s.sessionSelectCols()+` FROM sessions WHERE id = ?`, scanSession, id)
}

func sessionFilterClauses(filter ListSessionsFilter) ([]string, []any) {
	var conds []string
	var args []any
	if filter.ProjectID != "" {
		conds = append(conds, `project_id = ?`)
		args = append(args, filter.ProjectID)
	}
	if !filter.IncludeArchived {
		conds = append(conds, `archived_at IS NULL`)
	}
	return conds, args
}

// ListSessions lists sessions ordered by most recently updated first.
// By default archived sessions are excluded unless filter.IncludeArchived is true.
func (s *Store) ListSessions(ctx context.Context, filter ListSessionsFilter) ([]Session, error) {
	conds, args := sessionFilterClauses(filter)
	query := `SELECT ` + s.sessionSelectCols() + ` FROM sessions`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY updated_at DESC, id DESC`
	return readList(ctx, s, query, scanSession, args...)
}

// ListSessionsPage returns a keyset-paginated slice of sessions ordered by updated_at DESC, id DESC.
// When page.Marker is non-empty, it must match an existing session within the same filter scope or
// ErrInvalidMarker (wrapping ErrInvalidInput) is returned.
func (s *Store) ListSessionsPage(ctx context.Context, filter ListSessionsFilter, page PageParams) (PageResult[Session], error) {
	limit, err := resolvePageLimit(page.Limit)
	if err != nil {
		return PageResult[Session]{}, err
	}
	c := ctxOrBG(ctx)
	var rows []Session
	err = s.WithReadTx(c, func(tx *sql.Tx) error {
		conds, args := sessionFilterClauses(filter)
		if page.Marker != "" {
			anchorConds := append([]string{`id = ?`}, conds...)
			anchorArgs := append([]any{page.Marker}, args...)
			anchorQuery := `SELECT updated_at FROM sessions WHERE ` + strings.Join(anchorConds, ` AND `)
			var anchorUpdatedAt string
			if err := tx.QueryRowContext(c, anchorQuery, anchorArgs...).Scan(&anchorUpdatedAt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrInvalidMarker
				}
				return err
			}
			conds = append(conds, `(updated_at < ? OR (updated_at = ? AND id < ?))`)
			args = append(args, anchorUpdatedAt, anchorUpdatedAt, page.Marker)
		}
		query := `SELECT ` + s.sessionSelectCols() + ` FROM sessions`
		if len(conds) > 0 {
			query += ` WHERE ` + strings.Join(conds, ` AND `)
		}
		query += ` ORDER BY updated_at DESC, id DESC LIMIT ?`
		args = append(args, limit+1)
		var qErr error
		rows, qErr = listRows(c, tx, query, scanSession, args...)
		return qErr
	})
	if err != nil {
		return PageResult[Session]{}, err
	}
	return buildPageResult(rows, limit, func(sess Session) string { return sess.ID }), nil
}

// UpdateSession performs an optimistic-locked update on mutable session fields.
// Returns ErrConflict if the persisted Version does not match sess.Version.
func (s *Store) UpdateSession(ctx context.Context, sess Session) (Session, error) {
	if sess.ID == "" || sess.Version < 1 {
		return Session{}, fmt.Errorf("%w: session id and positive version are required", ErrInvalidInput)
	}
	if err := validateSessionThinkingLevel(sess.ThinkingLevel); err != nil {
		return Session{}, err
	}
	meta, err := normalizeJSON(sess.Metadata, "{}", true)
	if err != nil {
		return Session{}, err
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Session, error) {
		res, err := tx.ExecContext(c,
			`UPDATE sessions SET project_id = ?, title = ?, active_model = ?, thinking_level = ?, paused = ?, archived_at = ?,
			 metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
			nullString(sess.ProjectID), sess.Title, sess.ActiveModel, string(sess.ThinkingLevel), boolToInt(sess.Paused),
			nullTime(sess.ArchivedAt), meta, formatTime(nowUTC()), sess.ID, sess.Version,
		)
		if err != nil {
			return Session{}, mapSQLiteErr(err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return Session{}, err
		} else if n == 0 {
			if _, err := queryOne(c, tx, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, scanSession, sess.ID); err != nil {
				return Session{}, err
			}
			return Session{}, fmt.Errorf("%w: session %s version %d is stale", ErrConflict, sess.ID, sess.Version)
		}
		return queryOne(c, tx, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, scanSession, sess.ID)
	})
}

// DeleteSession permanently removes a session by ID, cascading to its runs, messages, actions,
// and inbox events while preserving forked child sessions (parent_session_id set to NULL).
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: session id is required", ErrInvalidInput)
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execAffected(ctxOrBG(ctx), tx, `DELETE FROM sessions WHERE id = ?`, id)
	})
}

// ForkSession atomically creates a child session copying messages with seq <= up_to_seq
// (resolved via (RunID, StepNo) when UpToSeq == 0), without altering disk or Git state.
func (s *Store) ForkSession(ctx context.Context, p ForkSessionParams) (Session, error) {
	if p.SourceSessionID == "" || p.UpToSeq < 0 || p.StepNo < 0 {
		return Session{}, fmt.Errorf("%w: invalid fork session parameters", ErrInvalidInput)
	}
	if p.ThinkingLevel != nil {
		if err := validateSessionThinkingLevel(*p.ThinkingLevel); err != nil {
			return Session{}, err
		}
	}
	newIDVal, err := resolveID(p.NewSessionID, IDPrefixSession)
	if err != nil {
		return Session{}, err
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Session, error) {
		src, err := queryOne(c, tx, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, scanSession, p.SourceSessionID)
		if err != nil {
			return Session{}, err
		}
		upToSeq := p.UpToSeq
		if upToSeq == 0 && p.RunID != "" {
			if upToSeq, err = resolveForkSeqTx(c, tx, src.ID, p.RunID, p.StepNo); err != nil {
				return Session{}, err
			}
		} else if upToSeq > 0 {
			if err := validateForkBoundaryTx(c, tx, src.ID, upToSeq); err != nil {
				return Session{}, err
			}
		}
		title, activeModel, thinkingLevel := src.Title, src.ActiveModel, src.ThinkingLevel
		if p.Title != "" {
			title = p.Title
		}
		if p.ActiveModel != "" {
			activeModel = p.ActiveModel
		}
		if p.ThinkingLevel != nil {
			thinkingLevel = *p.ThinkingLevel
		}
		now := nowUTC()
		nowStr := formatTime(now)
		if err := execSQL(c, tx,
			`INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, 0, NULL, 1, ?, ?, ?)`,
			newIDVal, nullString(src.ProjectID), nullString(src.ID),
			upToSeq, title, activeModel, string(thinkingLevel), string(src.Metadata), nowStr, nowStr,
		); err != nil {
			return Session{}, err
		}
		if upToSeq > 0 {
			msgs, err := listRows(c, tx,
				`SELECT `+messageCols+` FROM messages WHERE session_id = ? AND seq <= ? ORDER BY seq ASC`,
				scanMessage, src.ID, upToSeq,
			)
			if err != nil {
				return Session{}, err
			}
			for _, m := range msgs {
				m.ID, m.SessionID, m.RunID = "", newIDVal, ""
				if _, err := appendMessageTx(c, tx, m); err != nil {
					return Session{}, err
				}
			}
		}
		newSession := Session{
			ID: newIDVal, ProjectID: src.ProjectID, ParentSessionID: src.ID,
			ForkedUpToSeq: upToSeq, Title: title, ActiveModel: activeModel, ThinkingLevel: thinkingLevel,
			Version: 1, Metadata: bytes.Clone(src.Metadata), CreatedAt: now, UpdatedAt: now,
		}
		if hooks := s.snapshotForkHooks(); len(hooks) > 0 {
			for i, hook := range hooks {
				ev := ForkSessionEvent{
					SourceSessionID: src.ID,
					NewSessionID:    newIDVal,
					UpToSeq:         upToSeq,
					SourceSession:   cloneStoreSession(src),
					NewSession:      cloneStoreSession(newSession),
				}
				if err := hook(c, tx, ev); err != nil {
					return Session{}, fmt.Errorf("fork hook[%d]: %w", i, err)
				}
			}
		}
		return newSession, nil
	})
}

func cloneStoreSession(s Session) Session {
	cp := s
	cp.Metadata = bytes.Clone(s.Metadata)
	if s.ArchivedAt != nil {
		t := *s.ArchivedAt
		cp.ArchivedAt = &t
	}
	return cp
}

func scanProject(s rowScanner) (Project, error) {
	var p Project
	var meta, created, updated string
	if err := s.Scan(&p.ID, &p.Name, &p.RepoRef, &meta, &created, &updated); err != nil {
		return Project{}, err
	}
	p.Metadata = json.RawMessage(meta)
	return p, parseCreatedUpdated(created, updated, &p.CreatedAt, &p.UpdatedAt)
}

func scanSession(s rowScanner) (Session, error) {
	var sess Session
	var projID, parentID, archivedRaw sql.NullString
	var pausedInt int
	var thinkStr, meta, created, updated string
	if err := s.Scan(
		&sess.ID, &projID, &parentID, &sess.ForkedUpToSeq,
		&sess.Title, &sess.ActiveModel, &thinkStr, &pausedInt, &archivedRaw, &sess.Version, &meta, &created, &updated,
	); err != nil {
		return Session{}, err
	}
	sess.ProjectID, sess.ParentSessionID = projID.String, parentID.String
	sess.ThinkingLevel = model.ThinkingLevel(thinkStr)
	sess.Paused, sess.Metadata = pausedInt == 1, json.RawMessage(meta)
	var err error
	if sess.ArchivedAt, err = parseTimePtr(archivedRaw); err != nil {
		return Session{}, err
	}
	return sess, parseCreatedUpdated(created, updated, &sess.CreatedAt, &sess.UpdatedAt)
}
