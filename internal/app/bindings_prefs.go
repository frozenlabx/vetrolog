package app

import (
	"encoding/json"
	"errors"
)

var errPrefsUnavailable = errors.New("preferences are unavailable because VetroLog could not open its local database")

// GetPreference returns the JSON stored under key, or "" if none is stored.
func (a *App) GetPreference(key string) (string, error) {
	if a.prefs == nil {
		return "", errPrefsUnavailable
	}
	v, err := a.prefs.Get(key)
	return string(v), err
}

// SetPreference stores value (a JSON document) under key.
func (a *App) SetPreference(key string, value string) error {
	if a.prefs == nil {
		return errPrefsUnavailable
	}
	return a.prefs.Set(key, json.RawMessage(value))
}
