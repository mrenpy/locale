package db

import "database/sql"

// Deleting is for good. What is removed here comes back only from a copy of
// the database (see backup.go), which is why the server makes one first.

// DeleteProject removes a project with everything that belongs to it: its
// strings, their translations in every language and the history of those,
// the glossary, the notes on characters, the languages and the members. All
// of them hang on the project by foreign keys, so its row takes them along.
func (d *DB) DeleteProject(id int64) error {
	res, err := d.Exec(`DELETE FROM projects WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = sql.ErrNoRows
		}
		return err
	}
	return nil
}

// SourceFile is a file of the game a project has strings from.
type SourceFile struct {
	File    string
	Engine  bool // a Ren'Py built-in file, not part of the game script
	Strings int  // all of them, obsolete ones too
}

// SourceFiles lists the files a project has strings from, the game's own
// first. Unlike FileStats it counts obsolete strings as well: a file the game
// has dropped altogether is still a file of the project.
func (d *DB) SourceFiles(projectID int64) ([]SourceFile, error) {
	rows, err := d.read.Query(`SELECT ref_file, MIN(ref_rank), COUNT(*) FROM strings
		WHERE project_id = ? AND ref_file != '' GROUP BY ref_file ORDER BY MIN(ref_rank), ref_file`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SourceFile
	for rows.Next() {
		var f SourceFile
		if err := rows.Scan(&f.File, &f.Engine, &f.Strings); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFile removes the strings a project has from one source file —
// obsolete ones too — with their translations in every language and the
// history of those. It returns how many strings went; none for a file the
// project does not have.
//
// The numbers of the strings go with them and are not given out again: the
// project remembers how far it has counted (projects.last_num), so an old
// link to a deleted string finds nothing rather than some other string.
func (d *DB) DeleteFile(projectID int64, file string) (int, error) {
	if file == "" {
		return 0, nil // strings without a location are not a file
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE projects SET last_num = MAX(last_num,
		(SELECT COALESCE(MAX(num), 0) FROM strings WHERE project_id = ?)) WHERE id = ?`, projectID, projectID); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM strings WHERE project_id = ? AND ref_file = ?`, projectID, file)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}
