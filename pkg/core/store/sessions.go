package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	projectCols = `id, name, repo_ref, metadata_json, created_at, updated_at`
	sessionCols = `id, project_id, parent_session_id, forked_from_run_id, forked_up_to_seq,
		title, active_model, paused, version, metadata_json, created_at, updated_at`
)

// CreateProject persists a new Project, generating a stable ID when p.ID is empty.
func (s *Store) CreateProject(ctx context.Context, p Project) (Project, error) {
	if strings.TrimSpace(p.Name) == "" {
		return Project{}, fmt.Errorf("%w: project name is required", ErrInvalidInput)
	}
	id, err := resolveID(p.ID, "prj")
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
	id, err := resolveID(sess.ID, "ses")
	if err != nil {
		return Session{}, err
	}
	meta, err := normalizeJSON(sess.Metadata, "{}", true)
	if err != nil {
		return Session{}, err
	}
	now := nowUTC()
	nowStr := formatTime(now)
	out := Session{
		ID: id, ProjectID: sess.ProjectID, ParentSessionID: sess.ParentSessionID,
		ForkedFromRunID: sess.ForkedFromRunID, ForkedUpToSeq: sess.ForkedUpToSeq,
		Title: sess.Title, ActiveModel: sess.ActiveModel, Paused: sess.Paused,
		Version: 1, Metadata: json.RawMessage(meta), CreatedAt: now, UpdatedAt: now,
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctxOrBG(ctx), tx,
			`INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			out.ID, nullString(out.ProjectID), nullString(out.ParentSessionID),
			nullString(out.ForkedFromRunID), out.ForkedUpToSeq,
			out.Title, out.ActiveModel, boolToInt(out.Paused), meta, nowStr, nowStr,
		)
	})
	return out, err
}

// GetSession loads a Session by ID, returning ErrNotFound when absent.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	return readOne(ctx, s, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, scanSession, id)
}

// ListSessions lists sessions, optionally filtered by projectID when non-empty.
func (s *Store) ListSessions(ctx context.Context, projectID string) ([]Session, error) {
	if projectID == "" {
		return readList(ctx, s, `SELECT `+sessionCols+` FROM sessions ORDER BY created_at ASC, id ASC`, scanSession)
	}
	return readList(ctx, s, `SELECT `+sessionCols+` FROM sessions WHERE project_id = ? ORDER BY created_at ASC, id ASC`, scanSession, projectID)
}

// UpdateSession performs an optimistic-locked update on mutable session fields.
// Returns ErrConflict if the persisted Version does not match sess.Version.
func (s *Store) UpdateSession(ctx context.Context, sess Session) (Session, error) {
	if sess.ID == "" || sess.Version < 1 {
		return Session{}, fmt.Errorf("%w: session id and positive version are required", ErrInvalidInput)
	}
	meta, err := normalizeJSON(sess.Metadata, "{}", true)
	if err != nil {
		return Session{}, err
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Session, error) {
		res, err := tx.ExecContext(c,
			`UPDATE sessions SET project_id = ?, title = ?, active_model = ?, paused = ?,
			 metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
			nullString(sess.ProjectID), sess.Title, sess.ActiveModel, boolToInt(sess.Paused),
			meta, formatTime(nowUTC()), sess.ID, sess.Version,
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

// ForkSession atomically creates a child session copying messages with seq <= up_to_seq
// (resolved via (RunID, StepNo) when UpToSeq == 0), without altering disk or Git state.
func (s *Store) ForkSession(ctx context.Context, p ForkSessionParams) (Session, error) {
	if p.SourceSessionID == "" || p.UpToSeq < 0 || p.StepNo < 0 {
		return Session{}, fmt.Errorf("%w: invalid fork session parameters", ErrInvalidInput)
	}
	newIDVal, err := resolveID(p.NewSessionID, "ses")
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
		}
		title, activeModel := src.Title, src.ActiveModel
		if p.Title != "" {
			title = p.Title
		}
		if p.ActiveModel != "" {
			activeModel = p.ActiveModel
		}
		now := nowUTC()
		nowStr := formatTime(now)
		if err := execSQL(c, tx,
			`INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, 0, 1, ?, ?, ?)`,
			newIDVal, nullString(src.ProjectID), nullString(src.ID), nullString(p.RunID),
			upToSeq, title, activeModel, string(src.Metadata), nowStr, nowStr,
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
		return Session{
			ID: newIDVal, ProjectID: src.ProjectID, ParentSessionID: src.ID,
			ForkedFromRunID: p.RunID, ForkedUpToSeq: upToSeq,
			Title: title, ActiveModel: activeModel, Version: 1,
			Metadata: src.Metadata, CreatedAt: now, UpdatedAt: now,
		}, nil
	})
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
	var projID, parentID, forkRunID sql.NullString
	var pausedInt int
	var meta, created, updated string
	if err := s.Scan(
		&sess.ID, &projID, &parentID, &forkRunID, &sess.ForkedUpToSeq,
		&sess.Title, &sess.ActiveModel, &pausedInt, &sess.Version, &meta, &created, &updated,
	); err != nil {
		return Session{}, err
	}
	sess.ProjectID, sess.ParentSessionID, sess.ForkedFromRunID = projID.String, parentID.String, forkRunID.String
	sess.Paused, sess.Metadata = pausedInt == 1, json.RawMessage(meta)
	return sess, parseCreatedUpdated(created, updated, &sess.CreatedAt, &sess.UpdatedAt)
}
