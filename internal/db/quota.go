package db

import (
	"strconv"
	"time"
)

// How many suggestions of the model a person asks for a day, and the limit
// an admin sets on it: on a server open to the internet every request is
// paid for, and one translator, or someone who took over their account,
// should not spend the month's money in an afternoon. Days are UTC.

// SettingSuggestQuota is how many suggestions of the model a translator may
// ask for a day; "0" is no limit. Unset, it is DefaultSuggestQuota.
const SettingSuggestQuota = "suggest_quota"

// DefaultSuggestQuota is the limit until an admin sets one: a long day of
// work line by line.
const DefaultSuggestQuota = 200

// usageKept is how many days of counts are kept: today's is all the limit
// needs, and yesterday's is there for a request that began before midnight
// and is given back after it.
const usageKept = 2

// Today is the day the counts of suggestions are kept under now.
func Today() string {
	return time.Now().UTC().Format(time.DateOnly)
}

// SuggestQuota returns how many suggestions a translator may ask for a day,
// 0 for no limit.
func (d *DB) SuggestQuota() (int, error) {
	v, err := d.Setting(SettingSuggestQuota)
	if err != nil || v == "" {
		return DefaultSuggestQuota, err
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return DefaultSuggestQuota, nil
	}
	return n, nil
}

func (d *DB) SetSuggestQuota(n int) error {
	return d.SetSetting(SettingSuggestQuota, strconv.Itoa(n))
}

// TakeSuggestion counts one more suggestion for user on day if they have
// had fewer than quota that day (any number for quota 0), and reports
// whether they had. It is counted before the model is asked, at once: a
// burst of requests at the same time cannot slip past the limit.
func (d *DB) TakeSuggestion(userID int64, day string, quota int) (bool, error) {
	res, err := d.Exec(`INSERT INTO model_usage(user_id, day, requests) VALUES(?, ?, 1)
		ON CONFLICT(user_id, day) DO UPDATE SET requests = requests + 1 WHERE ? = 0 OR requests < ?`,
		userID, day, quota, quota)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// GiveBackSuggestion uncounts a suggestion of day that the model was never
// asked for: the API turned the request away.
func (d *DB) GiveBackSuggestion(userID int64, day string) error {
	_, err := d.Exec(`UPDATE model_usage SET requests = requests - 1 WHERE user_id = ? AND day = ? AND requests > 0`, userID, day)
	return err
}

// Usage is how many suggestions a person asked for on a day.
type Usage struct {
	User     string
	Role     string
	Requests int
}

// SuggestionsOn returns who asked for suggestions on day and how many, most
// first.
func (d *DB) SuggestionsOn(day string) ([]Usage, error) {
	rows, err := d.read.Query(`SELECT u.username, u.role, m.requests FROM model_usage m JOIN users u ON u.id = m.user_id
		WHERE m.day = ? AND m.requests > 0 ORDER BY m.requests DESC, u.username`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.User, &u.Role, &u.Requests); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// DeleteOldUsage forgets counts older than usageKept days (2 days).
func (d *DB) DeleteOldUsage() error {
	_, err := d.Exec(`DELETE FROM model_usage WHERE day < date('now', ?)`, "-"+strconv.Itoa(usageKept)+" days")
	return err
}
