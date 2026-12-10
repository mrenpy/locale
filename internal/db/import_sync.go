package db

import (
	"database/sql"
	"errors"

	"locale/internal/rpy"
)

// ImportResult summarizes an import.
type ImportResult struct {
	New          int // source strings created
	Existing     int // source strings that were already known
	TrAdded      int // translations stored for strings that had none
	TrUpdated    int // translations replaced (overwrite mode)
	TrKept       int // file had a different translation, the stored one was kept
	Untranslated int // entries whose translation is missing, empty or a copy of the source

	// What ImportTranslations leaves out. Unknown and Differs count only
	// entries that carry a translation; the rest are Untranslated.
	Unknown      int      // translations of strings the project does not have
	Differs      int      // translations of dialogue whose original in the file is not the project's
	Around       int      // dialogue whose speaker, or what stands around it, differs from the project's
	NoLanguage   []string // languages the project does not have: the first few
	MoreLanguage bool     // and there were more than NoLanguage names
}

// noLanguageShown is how many missing languages are named: a file may name
// any number of them, and the list is only for a message.
const noLanguageShown = 10

func (r *ImportResult) Add(o ImportResult) {
	r.New += o.New
	r.Existing += o.Existing
	r.TrAdded += o.TrAdded
	r.TrUpdated += o.TrUpdated
	r.TrKept += o.TrKept
	r.Untranslated += o.Untranslated
	r.Unknown += o.Unknown
	r.Differs += o.Differs
	r.Around += o.Around
	for _, l := range o.NoLanguage {
		r.noLanguage(l)
	}
	r.MoreLanguage = r.MoreLanguage || o.MoreLanguage
}

func (r *ImportResult) noLanguage(lang string) {
	for _, l := range r.NoLanguage {
		if l == lang {
			return
		}
	}
	if len(r.NoLanguage) >= noLanguageShown {
		r.MoreLanguage = true
		return
	}
	r.NoLanguage = append(r.NoLanguage, lang)
}

// stringUpserter holds prepared statements for upserting source strings across
// bulk imports and syncs inside one transaction.
type stringUpserter struct {
	tx          *sql.Tx
	findDialog  *sql.Stmt
	findStrings *sql.Stmt
	updNoRef    *sql.Stmt
	updRef      *sql.Stmt
	ins         *sql.Stmt
}

func newStringUpserter(tx *sql.Tx) (*stringUpserter, error) {
	u := &stringUpserter{tx: tx}
	var err error
	if u.findDialog, err = tx.Prepare(`SELECT id, obsolete, source_text FROM strings WHERE project_id = ? AND kind = 'dialog' AND renpy_id = ?`); err != nil {
		return nil, err
	}
	if u.findStrings, err = tx.Prepare(`SELECT id, obsolete, source_text FROM strings WHERE project_id = ? AND kind = 'strings' AND renpy_id = '' AND source_text = ?`); err != nil {
		u.Close()
		return nil, err
	}
	if u.updNoRef, err = tx.Prepare(`UPDATE strings SET source_text = ?, speaker = ?, say_flags = ?, say_pre = ?, seq = ?, updated_at = datetime('now') WHERE id = ?`); err != nil {
		u.Close()
		return nil, err
	}
	if u.updRef, err = tx.Prepare(`UPDATE strings SET source_text = ?, speaker = ?, say_flags = ?, say_pre = ?,
		source_ref = ?, ref_file = ?, ref_line = ?, ref_rank = ?, seq = ?, updated_at = datetime('now') WHERE id = ?`); err != nil {
		u.Close()
		return nil, err
	}
	if u.ins, err = tx.Prepare(`INSERT INTO strings(project_id, kind, renpy_id, source_text, speaker, say_flags, say_pre, source_ref, ref_file, ref_line, ref_rank, seq, num)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?, MAX(
			COALESCE((SELECT MAX(num) FROM strings WHERE project_id = ?), 0),
			COALESCE((SELECT last_num FROM projects WHERE id = ?), 0)) + 1)`); err != nil {
		u.Close()
		return nil, err
	}
	return u, nil
}

func (u *stringUpserter) Close() {
	for _, s := range []*sql.Stmt{u.findDialog, u.findStrings, u.updNoRef, u.updRef, u.ins} {
		if s != nil {
			_ = s.Close()
		}
	}
}

// upsert finds the source string an entry belongs to — by renpy_id for
// dialogue, by source text for strings blocks, as Ren'Py does — and refreshes
// it, or creates it. It reports whether the string is new and whether it was
// marked obsolete; the mark itself is left alone.
func (u *stringUpserter) upsert(projectID int64, e rpy.Entry) (id int64, isNew, wasObsolete bool, err error) {
	var oldSource string
	if e.Kind == rpy.KindDialog {
		err = u.findDialog.QueryRow(projectID, e.RenpyID).Scan(&id, &wasObsolete, &oldSource)
	} else {
		err = u.findStrings.QueryRow(projectID, e.Source).Scan(&id, &wasObsolete, &oldSource)
	}
	file, line, rank := splitRef(e.SourceRef)
	switch err {
	case nil:
		// a strings entry seen again without a location keeps its old one
		if e.SourceRef == "" {
			_, err = u.updNoRef.Exec(e.Source, e.Speaker, e.SayFlags, e.Pre, e.Seq, id)
		} else {
			_, err = u.updRef.Exec(e.Source, e.Speaker, e.SayFlags, e.Pre, e.SourceRef, file, line, rank, e.Seq, id)
		}
		if err == nil && oldSource != e.Source {
			// the translations were checked against the old source
			err = recheckString(u.tx, id, e.Kind, e.Source)
		}
		return id, false, wasObsolete, err
	case sql.ErrNoRows:
		// the next number of the project: after the highest in use, and after
		// the highest ever deleted, which is not given out a second time
		r, err := u.ins.Exec(projectID, e.Kind, e.RenpyID, e.Source, e.Speaker, e.SayFlags, e.Pre, e.SourceRef, file, line, rank, e.Seq, projectID, projectID)
		if err != nil {
			return 0, false, false, err
		}
		id, err = r.LastInsertId()
		return id, true, false, err
	default:
		return 0, false, false, err
	}
}

// SyncResult summarizes a sync with the game's current strings.
type SyncResult struct {
	Current   int      // strings in the set that was synced against
	New       int      // of them, not known before
	Obsoleted int      // strings the game no longer has, now marked obsolete
	Revived   int      // obsolete strings that are back in the game
	Files     []string // source files the set covers
	Untouched []string // source files of the project the set says nothing about
	// Retired: files of the game that a complete set does not have — gone
	// from the game, so all their strings were marked obsolete.
	Retired []string
	// Refused: the set was called complete but lacks more than half of the
	// project's files, listed in Retired. Nothing was changed.
	Refused bool
}

// SyncSources compares the project with a fresh, complete set of the game's
// strings — what Ren'Py generates for a language it has no translations for.
//
// Ren'Py identifies a line of dialogue by a hash of its text, and never
// removes a translation block once written. So when a line is edited in the
// game, the tl files of an existing language keep the old block next to the
// new one, and nothing in them says which is dead. A fresh set has no such
// leftovers: any string of the project that it lacks is gone from the game.
//
// Only source files the set mentions are judged, so syncing a part of the
// game is safe; files it does not mention are reported as untouched. Strings
// are only marked, never deleted, and a later sync that has a string again
// brings it back. Translations and languages in the set are ignored.
//
// With complete, the set is the whole game: a file of the game that it does
// not mention has been deleted or renamed there, and what the project still
// keeps under its name is marked obsolete as well. (Strings of a renamed file
// are not lost: found by id in the set, they have moved to the new name
// already.) Ren'Py's own files are left out of this — their strings come from
// the engine, which a set of the game's files says nothing about. A set that
// lacks more than half of the project's files is refused: that is a partial
// upload with the box ticked by mistake, not a game that shed most of its
// script.
func (d *DB) SyncSources(projectID int64, entries []rpy.Entry, complete bool) (SyncResult, error) {
	var res SyncResult
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DROP TABLE IF EXISTS temp.sync_seen;
		CREATE TEMP TABLE sync_seen(id INTEGER PRIMARY KEY);
		DROP TABLE IF EXISTS temp.sync_files;
		CREATE TEMP TABLE sync_files(file TEXT PRIMARY KEY)`); err != nil {
		return res, err
	}
	up, err := newStringUpserter(tx)
	if err != nil {
		return res, err
	}
	defer up.Close()
	insSeen, err := tx.Prepare(`INSERT OR IGNORE INTO sync_seen(id) VALUES(?)`)
	if err != nil {
		return res, err
	}
	defer insSeen.Close()
	insFile, err := tx.Prepare(`INSERT OR IGNORE INTO sync_files(file) VALUES(?)`)
	if err != nil {
		return res, err
	}
	defer insFile.Close()

	for _, e := range entries {
		id, isNew, wasObsolete, err := up.upsert(projectID, e)
		if err != nil {
			return res, err
		}
		var first int64
		if r, err := insSeen.Exec(id); err != nil {
			return res, err
		} else if first, _ = r.RowsAffected(); first == 0 {
			continue // the same string twice in the set
		}
		res.Current++
		if isNew {
			res.New++
		}
		if wasObsolete {
			res.Revived++
		}
		if file, _, _ := splitRef(e.SourceRef); file != "" {
			if _, err := insFile.Exec(file); err != nil {
				return res, err
			}
		}
	}
	up.Close()
	_ = insSeen.Close()
	_ = insFile.Close()

	if _, err := tx.Exec(`UPDATE strings SET obsolete = 0 WHERE obsolete = 1 AND id IN (SELECT id FROM sync_seen)`); err != nil {
		return res, err
	}
	r, err := tx.Exec(`UPDATE strings SET obsolete = 1
		WHERE project_id = ? AND obsolete = 0
		  AND ref_file IN (SELECT file FROM sync_files)
		  AND id NOT IN (SELECT id FROM sync_seen)`, projectID)
	if err != nil {
		return res, err
	}
	n, _ := r.RowsAffected()
	res.Obsoleted = int(n)

	if complete {
		// the game's own files that still have living strings but are not in the set
		const gone = ` FROM strings WHERE project_id = ? AND obsolete = 0 AND ref_rank = 0 AND ref_file != ''
			AND ref_file NOT IN (SELECT file FROM sync_files)`
		if res.Retired, err = textColumn(tx, `SELECT DISTINCT ref_file`+gone+` ORDER BY ref_file`, projectID); err != nil {
			return res, err
		}
		var files int
		if err := tx.QueryRow(`SELECT COUNT(DISTINCT ref_file) FROM strings
			WHERE project_id = ? AND obsolete = 0 AND ref_rank = 0 AND ref_file != ''`, projectID).Scan(&files); err != nil {
			return res, err
		}
		if missing := len(res.Retired); missing*2 > files {
			// the transaction is rolled back: nothing of the above is kept
			return SyncResult{Retired: res.Retired, Refused: true}, nil
		}
		r, err := tx.Exec(`UPDATE strings SET obsolete = 1 WHERE id IN (SELECT id`+gone+`)`, projectID)
		if err != nil {
			return res, err
		}
		n, _ := r.RowsAffected()
		res.Obsoleted += int(n)
	}

	if res.Files, err = textColumn(tx, `SELECT file FROM sync_files ORDER BY file`); err != nil {
		return res, err
	}
	if res.Untouched, err = textColumn(tx, `SELECT DISTINCT ref_file FROM strings
		WHERE project_id = ? AND obsolete = 0 AND ref_file != ''
		  AND ref_file NOT IN (SELECT file FROM sync_files) ORDER BY ref_file`, projectID); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`DROP TABLE temp.sync_seen; DROP TABLE temp.sync_files`); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

func textColumn(tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetObsolete marks a string as gone from the game, or brings it back.
func (d *DB) SetObsolete(stringID int64, obsolete bool) error {
	_, err := d.Exec(`UPDATE strings SET obsolete = ? WHERE id = ?`, obsolete, stringID)
	return err
}

// ObsoleteCount returns how many strings of a project (or of one of its
// files, if file is not empty) are marked obsolete.
func (d *DB) ObsoleteCount(projectID int64, file string) (int, error) {
	q, args := `SELECT COUNT(*) FROM strings WHERE project_id = ? AND obsolete = 1`, []any{projectID}
	if file != "" {
		q += ` AND ref_file = ?`
		args = append(args, file)
	}
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}

// ImportEntries stores parsed .rpy entries in one transaction.
//
// Source strings are matched by renpy_id (dialogue) or by source text
// (strings blocks, as Ren'Py does). Translations found in the file fill in
// strings that have none; a translation that already exists is only replaced
// when overwrite is set, and never by an empty one. A translation identical
// to its source is what Ren'Py generates as a placeholder, so it counts as
// untranslated — unless the text has no words to translate ("...", "[name]").
//
// Every translation the import writes goes into the history, attributed to
// userID (0 for none), so an overwrite can be undone string by string.
func (d *DB) ImportEntries(projectID int64, entries []rpy.Entry, overwrite bool, userID int64) (ImportResult, error) {
	var res ImportResult
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	up, err := newStringUpserter(tx)
	if err != nil {
		return res, err
	}
	defer up.Close()
	imp, err := newTranslationImporter(tx)
	if err != nil {
		return res, err
	}
	defer imp.Close()

	langSeen := map[string]bool{}
	for _, e := range entries {
		if !langSeen[e.Lang] {
			langSeen[e.Lang] = true
			if _, err := tx.Exec(`INSERT OR IGNORE INTO languages(project_id, code, name) VALUES(?,?,?)`, projectID, e.Lang, e.Lang); err != nil {
				return res, err
			}
		}

		id, isNew, _, err := up.upsert(projectID, e)
		if err != nil {
			return res, err
		}
		if isNew {
			res.New++
		} else {
			res.Existing++
		}
		if err := imp.put(id, e, overwrite, userID, &res); err != nil {
			return res, err
		}
	}
	up.Close()
	imp.Close()
	return res, tx.Commit()
}

// ImportTranslations brings in what a file translates for strings the
// project has, into languages it has — and nothing else: no new strings or
// languages, and no change to a string's original, speaker or the
// statements around it. Those go into the game as code, so only an admin
// changes them (ImportEntries, SyncSources); this is the import of everyone
// else. A line of dialogue whose original in the file differs from the
// project's is left out: its translation was made for other words.
func (d *DB) ImportTranslations(projectID int64, entries []rpy.Entry, overwrite bool, userID int64) (ImportResult, error) {
	var res ImportResult
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	langs := map[string]bool{}
	rows, err := tx.Query(`SELECT code FROM languages WHERE project_id = ?`, projectID)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			rows.Close()
			return res, err
		}
		langs[code] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	findDialog, err := tx.Prepare(`SELECT id, source_text, speaker, say_flags, say_pre FROM strings WHERE project_id = ? AND kind = 'dialog' AND renpy_id = ?`)
	if err != nil {
		return res, err
	}
	defer findDialog.Close()
	findStrings, err := tx.Prepare(`SELECT id, source_text, speaker, say_flags, say_pre FROM strings WHERE project_id = ? AND kind = 'strings' AND renpy_id = '' AND source_text = ?`)
	if err != nil {
		return res, err
	}
	defer findStrings.Close()
	imp, err := newTranslationImporter(tx)
	if err != nil {
		return res, err
	}
	defer imp.Close()

	for _, e := range entries {
		if !langs[e.Lang] {
			res.noLanguage(e.Lang)
			continue
		}
		var id int64
		var source, speaker, flags, pre string
		if e.Kind == rpy.KindDialog {
			err = findDialog.QueryRow(projectID, e.RenpyID).Scan(&id, &source, &speaker, &flags, &pre)
		} else {
			err = findStrings.QueryRow(projectID, e.Source).Scan(&id, &source, &speaker, &flags, &pre)
		}
		// a line with nothing translated in it — Ren'Py's template — is not
		// a translation left out
		lost := func(n *int) {
			if carriesTranslation(e) {
				*n++
			} else {
				res.Untranslated++
			}
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			lost(&res.Unknown)
			continue
		case err != nil:
			return res, err
		case source != e.Source:
			lost(&res.Differs)
			continue
		}
		if e.Kind == rpy.KindDialog && (e.Speaker != speaker || e.SayFlags != flags || e.Pre != pre) {
			res.Around++ // the translation is taken; the rest stays as the project has it
		}
		res.Existing++
		if err := imp.put(id, e, overwrite, userID, &res); err != nil {
			return res, err
		}
	}
	_ = findDialog.Close()
	_ = findStrings.Close()
	imp.Close()
	return res, tx.Commit()
}

// carriesTranslation says whether an entry of a file has a translation in
// it: Ren'Py's templates leave lines empty, or copy the original, where
// nothing is translated yet — a copy is a translation only of a line
// without words.
func carriesTranslation(e rpy.Entry) bool {
	return e.HasTarget && e.Target != "" && (e.Target != e.Source || !rpy.HasWords(e.Source))
}

// translationImporter holds prepared statements for writing imported
// translations and their history versions inside one transaction.
type translationImporter struct {
	sel    *sql.Stmt
	upsert *sql.Stmt
	hist   *sql.Stmt
}

func newTranslationImporter(tx *sql.Tx) (*translationImporter, error) {
	t := &translationImporter{}
	var err error
	if t.sel, err = tx.Prepare(`SELECT text FROM translations WHERE string_id = ? AND language = ?`); err != nil {
		return nil, err
	}
	if t.upsert, err = tx.Prepare(`INSERT INTO translations(string_id, language, text, status, qa, updated_at)
		VALUES(?,?,?,'translated',?,datetime('now'))
		ON CONFLICT(string_id, language) DO UPDATE SET
			text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 0,
			updated_by = NULL, updated_at = excluded.updated_at`); err != nil {
		t.Close()
		return nil, err
	}
	if t.hist, err = tx.Prepare(`INSERT INTO translation_history(string_id, language, text, status, user_id, source, machine)
		VALUES(?,?,?,?,?,?,?)`); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *translationImporter) Close() {
	for _, s := range []*sql.Stmt{t.sel, t.upsert, t.hist} {
		if s != nil {
			_ = s.Close()
		}
	}
}

// put stores what an entry of a file translates string id into, if it is a
// translation: a file of Ren'Py's own making has empty lines and copies of the
// original where nothing is translated yet. A translation the project has
// already is replaced only with overwrite.
func (t *translationImporter) put(id int64, e rpy.Entry, overwrite bool, userID int64, res *ImportResult) error {
	if !e.HasTarget {
		res.Untranslated++
		return nil
	}
	var curText string
	if err := t.sel.QueryRow(id, e.Lang).Scan(&curText); err != nil && err != sql.ErrNoRows {
		return err
	}
	genuine := carriesTranslation(e)
	var user any
	if userID > 0 {
		user = userID
	}
	store := func() error {
		if _, err := t.upsert.Exec(id, e.Lang, e.Target, verdict(e.Kind, e.Source, e.Target)); err != nil {
			return err
		}
		_, err := t.hist.Exec(id, e.Lang, e.Target, "translated", user, SourceImport, false)
		return err
	}
	switch {
	case curText != "":
		switch {
		case curText == e.Target || !genuine:
			// nothing to do: same text, or the file only has a placeholder
		case overwrite:
			if err := store(); err != nil {
				return err
			}
			res.TrUpdated++
		default:
			res.TrKept++
		}
	case genuine:
		if err := store(); err != nil {
			return err
		}
		res.TrAdded++
	default:
		// an empty line or a copy of the original: a template, not a translation
		res.Untranslated++
	}
	return nil
}
