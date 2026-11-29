package db

import (
	"database/sql"
	"errors"
)

// Settings of the whole server, as opposed to those of a project. They are
// kept in the meta table, a value per key.

// SettingModelRules is what the team wants a model to keep to in every
// project — typography, style, things never to do. It goes into every prompt
// next to the notes about the game at hand.
const SettingModelRules = "model_rules"

// Setting returns the value kept under key, "" if there is none.
func (d *DB) Setting(key string) (string, error) {
	var value string
	err := d.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

// SetSetting keeps value under key; an empty value removes the key.
func (d *DB) SetSetting(key, value string) error {
	if value == "" {
		_, err := d.Exec(`DELETE FROM meta WHERE key = ?`, key)
		return err
	}
	_, err := d.Exec(`INSERT INTO meta(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
