package localstore

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// SavedQuery is a named SQL query the user kept for later.
type SavedQuery struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Folder      string `json:"folder"`
	Description string `json:"description"`
	Query       string `json:"query"`
	CreatedAt   int64  `json:"createdAt"` // unix ms
	UpdatedAt   int64  `json:"updatedAt"` // unix ms
}

// Limits keep one entry from bloating the database (and, later, sync).
const (
	maxQueryNameLen   = 200
	maxQueryFolderLen = 100
	maxQueryDescLen   = 2000
	maxQueryBytes     = 1 << 20
)

// InvalidSavedQueryError explains why a saved query was rejected, in words
// meant for the user.
type InvalidSavedQueryError string

func (e InvalidSavedQueryError) Error() string { return string(e) }

// ErrSavedQueryNotFound is returned for an unknown or deleted id.
var ErrSavedQueryNotFound = errors.New("saved query not found")

// SavedQueryRepo stores saved queries in the local database.
type SavedQueryRepo struct {
	db *DB
}

// NewSavedQueryRepo returns the saved-query store of d.
func NewSavedQueryRepo(d *DB) *SavedQueryRepo { return &SavedQueryRepo{db: d} }

// List returns all saved queries, ordered by folder then name.
func (r *SavedQueryRepo) List() ([]SavedQuery, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	rows, err := r.db.sql.QueryContext(ctx, `
		SELECT id, name, folder, description, query, created_at, updated_at
		FROM saved_queries WHERE deleted_at IS NULL
		ORDER BY folder COLLATE NOCASE, name COLLATE NOCASE, created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []SavedQuery{}
	for rows.Next() {
		var q SavedQuery
		if err := rows.Scan(&q.ID, &q.Name, &q.Folder, &q.Description, &q.Query, &q.CreatedAt, &q.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, q)
	}
	return list, rows.Err()
}

func cleanSavedQuery(q *SavedQuery) error {
	q.Name = strings.TrimSpace(q.Name)
	q.Folder = strings.Trim(strings.TrimSpace(q.Folder), "/")
	q.Description = strings.TrimSpace(q.Description)
	switch {
	case q.Name == "":
		return InvalidSavedQueryError("Give the query a name.")
	case utf8.RuneCountInString(q.Name) > maxQueryNameLen:
		return InvalidSavedQueryError(fmt.Sprintf("The name is too long (at most %d characters).", maxQueryNameLen))
	case utf8.RuneCountInString(q.Folder) > maxQueryFolderLen:
		return InvalidSavedQueryError(fmt.Sprintf("The folder name is too long (at most %d characters).", maxQueryFolderLen))
	case utf8.RuneCountInString(q.Description) > maxQueryDescLen:
		return InvalidSavedQueryError(fmt.Sprintf("The description is too long (at most %d characters).", maxQueryDescLen))
	case strings.TrimSpace(q.Query) == "":
		return InvalidSavedQueryError("The query is empty.")
	case len(q.Query) > maxQueryBytes:
		return InvalidSavedQueryError("The query is too large to save (over 1 MB).")
	}
	return nil
}

// Save inserts q (empty ID) or updates it, and returns the stored version.
// Saving the id of a deleted query brings it back.
func (r *SavedQueryRepo) Save(q SavedQuery) (SavedQuery, error) {
	if err := cleanSavedQuery(&q); err != nil {
		return SavedQuery{}, err
	}
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := r.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return SavedQuery{}, err
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	if q.ID == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return SavedQuery{}, err
		}
		q.ID = id.String()
		q.CreatedAt = now
	} else {
		var created int64
		err := tx.QueryRowContext(ctx, "SELECT created_at FROM saved_queries WHERE id = ?", q.ID).Scan(&created)
		switch {
		case err == sql.ErrNoRows:
			q.CreatedAt = now
		case err != nil:
			return SavedQuery{}, err
		default:
			q.CreatedAt = created
		}
	}
	q.UpdatedAt = now
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO saved_queries (id, name, folder, description, query, created_at, updated_at, deleted_at, sync_dirty)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, 1)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name, folder = excluded.folder, description = excluded.description,
			query = excluded.query, updated_at = excluded.updated_at, deleted_at = NULL, sync_dirty = 1`,
		q.ID, q.Name, q.Folder, q.Description, q.Query, q.CreatedAt, q.UpdatedAt); err != nil {
		return SavedQuery{}, err
	}
	if err := tx.Commit(); err != nil {
		return SavedQuery{}, err
	}
	r.db.wrote()
	return q, nil
}

// Delete removes a saved query, leaving a tombstone (without the SQL) for
// sync. Deleting an unknown id returns ErrSavedQueryNotFound.
func (r *SavedQueryRepo) Delete(id string) error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	now := time.Now().UnixMilli()
	res, err := r.db.sql.ExecContext(ctx, `
		UPDATE saved_queries SET query = '', description = '', deleted_at = ?, updated_at = ?, sync_dirty = 1
		WHERE id = ? AND deleted_at IS NULL`, now, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrSavedQueryNotFound
	}
	r.db.wrote()
	return nil
}
