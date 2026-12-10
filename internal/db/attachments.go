package db

import (
	"database/sql"
	"errors"
	"strings"
)

// Attachments are the files a translation takes into the game besides its
// strings: scripts that patch the game, pictures, fonts. A file belongs
// either to the project — it lies in game/ and serves every language — or to
// one language, and then lies in game/tl/<language>/, where Ren'Py looks for
// a language's own scripts and for the pictures that replace the game's.
//
// The database keeps where a file goes and what it is; the content is kept by
// the server on disk, under the hash recorded here (see web/attach.go). Two
// places with the same content share it.

// Attachment is one such file.
type Attachment struct {
	ID      int64
	Lang    string // "" for a file of the project, else the language it belongs to
	Path    string // inside game/, or inside game/tl/<Lang>/; forward slashes
	Hash    string // sha256 of the content, in hex
	Size    int64
	AddedBy string // who put it there; "" if that user is gone
	AddedAt string // UTC, "YYYY-MM-DD HH:MM:SS"
}

// GamePath is where the file lies, seen from the folder that holds game/.
func (a Attachment) GamePath() string {
	return AttachmentDir(a.Lang) + a.Path
}

// AttachmentDir is the folder the files of a language — or, for "", of the
// project — are kept in, seen from the folder that holds game/.
func AttachmentDir(lang string) string {
	if lang == "" {
		return "game/"
	}
	return "game/tl/" + lang + "/"
}

// pathKey is what two paths are compared by. Windows, where most of these
// games are played, takes Flags/RU.png and flags/ru.png for one file.
func pathKey(path string) string { return strings.ToLower(path) }

const attachmentColumns = `a.id, a.language, a.path, a.hash, a.size, COALESCE(u.username, ''), a.added_at`

func scanAttachment(row interface{ Scan(...any) error }) (Attachment, error) {
	var a Attachment
	err := row.Scan(&a.ID, &a.Lang, &a.Path, &a.Hash, &a.Size, &a.AddedBy, &a.AddedAt)
	return a, err
}

// Attachments lists the files of a project: its own first, then each
// language's, by path.
func (d *DB) Attachments(projectID int64) ([]Attachment, error) {
	rows, err := d.read.Query(`SELECT `+attachmentColumns+` FROM attachments a
		LEFT JOIN users u ON u.id = a.added_by
		WHERE a.project_id = ? ORDER BY a.language, a.path_key`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Attachment returns a file of the project by its id; sql.ErrNoRows if the
// project has no such file.
func (d *DB) Attachment(projectID, id int64) (*Attachment, error) {
	a, err := scanAttachment(d.QueryRow(`SELECT `+attachmentColumns+` FROM attachments a
		LEFT JOIN users u ON u.id = a.added_by WHERE a.project_id = ? AND a.id = ?`, projectID, id))
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// AttachmentByPath returns the file at a place of the project (lang "") or of
// a language; sql.ErrNoRows if nothing is there.
func (d *DB) AttachmentByPath(projectID int64, lang, path string) (*Attachment, error) {
	a, err := scanAttachment(d.QueryRow(`SELECT `+attachmentColumns+` FROM attachments a
		LEFT JOIN users u ON u.id = a.added_by
		WHERE a.project_id = ? AND a.language = ? AND a.path_key = ?`, projectID, lang, pathKey(path)))
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// PutAttachment records a file at a place, instead of the one that was there
// if there was one. It returns the hash of the content the place held before,
// "" for a new place: the caller keeps the contents and may have one to drop.
func (d *DB) PutAttachment(projectID int64, lang, path, hash string, size, userID int64) (replaced string, err error) {
	tx, err := d.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id, hash FROM attachments WHERE project_id = ? AND language = ? AND path_key = ?`,
		projectID, lang, pathKey(path)).Scan(&id, &replaced)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.Exec(`INSERT INTO attachments(project_id, language, path, path_key, hash, size, added_by)
			VALUES(?, ?, ?, ?, ?, ?, ?)`, projectID, lang, path, pathKey(path), hash, size, userID)
	case err == nil:
		// the path too: the same place may be spelled in another case now
		_, err = tx.Exec(`UPDATE attachments SET path = ?, hash = ?, size = ?, added_by = ?, added_at = datetime('now')
			WHERE id = ?`, path, hash, size, userID, id)
	}
	if err != nil {
		return "", err
	}
	return replaced, tx.Commit()
}

// DeleteAttachment removes a file of the project and returns what it was;
// sql.ErrNoRows if the project has no such file.
func (d *DB) DeleteAttachment(projectID, id int64) (*Attachment, error) {
	a, err := d.Attachment(projectID, id)
	if err != nil {
		return nil, err
	}
	if _, err := d.Exec(`DELETE FROM attachments WHERE id = ?`, id); err != nil {
		return nil, err
	}
	return a, nil
}

// AttachmentHashes lists the contents a project's files have, each once: what
// to look at for dropping once the project is gone.
func (d *DB) AttachmentHashes(projectID int64) ([]string, error) {
	rows, err := d.Query(`SELECT DISTINCT hash FROM attachments WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HashInUse says whether any file of any project has this content.
func (d *DB) HashInUse(hash string) (bool, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM attachments WHERE hash = ?`, hash).Scan(&n)
	return n > 0, err
}

// AttachmentsSize is how much the files of a project take, in bytes, and how
// many they are.
func (d *DB) AttachmentsSize(projectID int64) (size int64, count int, err error) {
	err = d.QueryRow(`SELECT COALESCE(SUM(size), 0), COUNT(*) FROM attachments WHERE project_id = ?`, projectID).Scan(&size, &count)
	return size, count, err
}
