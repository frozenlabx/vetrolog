package app

import (
	"errors"

	"vetrolog/internal/localstore"
)

var errSavedQueriesUnavailable = errors.New("Saved queries are unavailable because VetroLog could not open its local database.")

// ListSavedQueries returns all saved queries, by folder then name.
func (a *App) ListSavedQueries() ([]localstore.SavedQuery, error) {
	if a.queries == nil {
		return nil, errSavedQueriesUnavailable
	}
	return a.queries.List()
}

// SaveSavedQuery creates (empty id) or updates a saved query.
func (a *App) SaveSavedQuery(q localstore.SavedQuery) (localstore.SavedQuery, error) {
	if a.queries == nil {
		return localstore.SavedQuery{}, errSavedQueriesUnavailable
	}
	return a.queries.Save(q)
}

// DeleteSavedQuery deletes a saved query.
func (a *App) DeleteSavedQuery(id string) error {
	if a.queries == nil {
		return errSavedQueriesUnavailable
	}
	return a.queries.Delete(id)
}
