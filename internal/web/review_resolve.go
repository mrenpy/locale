package web

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"locale/internal/db"
	"locale/internal/qa"
	"locale/internal/rpy"
)

// Resolving review findings in the editor (accept, reject, dismiss).
//
// Permissions match ordinary translation editing (s.project with adminOnly=false):
// any project member or admin may accept or reject a suggestion, because
// accepting writes a translation through SetTranslation with source=review.

// findingCtx resolves the project, language, finding and target string for
// POST /{project}/{lang}/review/{finding_id}/{action}. On failure it has
// already written the response.
func (s *Server) findingCtx(w http.ResponseWriter, r *http.Request) (*db.Project, string, db.Filter, *db.Finding, *db.String, bool) {
	var f db.Filter
	p, ok := s.project(w, r, false)
	if !ok {
		return nil, "", f, nil, nil, false
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return nil, "", f, nil, nil, false
	}
	rawID := r.PathValue("num")
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != rawID {
		s.fail(w, r, http.StatusNotFound, "Такой страницы нет.")
		return nil, "", f, nil, nil, false
	}
	finding, err := s.db.Finding(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.fail(w, r, http.StatusNotFound, "Такого замечания нет.")
		} else {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
		}
		return nil, "", f, nil, nil, false
	}
	if finding.ProjectID != p.ID || finding.Language != lang {
		s.fail(w, r, http.StatusNotFound, "Такого замечания нет.")
		return nil, "", f, nil, nil, false
	}
	row, err := s.db.StringByID(finding.StringID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.fail(w, r, http.StatusNotFound, "Строка не найдена.")
		} else {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
		}
		return nil, "", f, nil, nil, false
	}
	if row.ProjectID != p.ID {
		s.fail(w, r, http.StatusNotFound, "Строка не найдена.")
		return nil, "", f, nil, nil, false
	}
	return p, lang, filterFrom(lang, r.URL.Query(), langs), finding, row, true
}

// nextFindingURL returns the editor URL of the next string after cur in script
// order that has a live review finding (preserving filter f), or the project
// review list if no later finding remains.
func (s *Server) nextFindingURL(p *db.Project, lang string, cur *db.String, f db.Filter) string {
	nextNum, err := s.db.NextFindingStringID(p.ID, lang, cur.ID)
	if err != nil {
		log.Printf("next finding after %s/%s/%d: %v", p.Slug, lang, cur.Num, err)
		return stringURL(p.Slug, cur.Num, f)
	}
	if nextNum > 0 {
		return stringURL(p.Slug, nextNum, f)
	}
	return projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusReview}, 1)
}

// acceptFinding applies a suggested review fix through SetTranslation with
// source=review (machine=0). Before writing, it verifies TextMark so a manual
// edit made after the review is never overwritten, and re-runs qa.Check as
// defense in depth.
func (s *Server) acceptFinding(w http.ResponseWriter, r *http.Request) {
	p, lang, f, finding, row, ok := s.findingCtx(w, r)
	if !ok {
		return
	}
	back := stringURL(p.Slug, row.Num, f)
	if finding.State != db.FindingSuggested {
		s.setFlash(w, "err", "Это предложение больше нельзя применить.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	cur, err := s.db.TranslationFor(finding.StringID, lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if db.TextMark(cur.Text) != finding.TranslationMark {
		if err := s.db.MarkOutdated(finding.ID); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.setFlash(w, "err", "Строка изменилась после проверки, предложение устарело. Откройте редактор, чтобы увидеть текущее состояние.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	suggestion := cleanText(finding.Suggestion)
	if strings.TrimSpace(suggestion) == "" || len(suggestion) > maxTranslation {
		s.setFlash(w, "err", "Предложение пустое или превышает допустимую длину.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if qa.Verdict(row.SourceText, suggestion, row.Kind == rpy.KindDialog) == qa.Error {
		s.setFlash(w, "err", "Предложение ломает разметку Ren'Py, применять нельзя.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	approve := r.URL.Query().Get("approve") == "1" || r.FormValue("approve") == "1"
	finalStatus := "translated"
	if approve {
		finalStatus = "approved"
	}
	u := s.currentUser(r)
	if err := s.db.SetTranslation(row.ID, lang, suggestion, finalStatus, u.ID, db.SourceReview); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.db.ResolveFinding(finding.ID, db.FindingAccepted, u.ID); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	back = s.nextFindingURL(p, lang, row, f)
	s.audit(r, "review finding accepted", "project=%s lang=%s finding=%d string=%d status=%s",
		p.Slug, lang, finding.ID, row.Num, finalStatus)

	switch {
	case approve:
		s.setFlash(w, "toast", "Предложение принято и одобрено")
	case finding.WasApproved:
		s.setFlash(w, "ok", "Предложение принято. Строка переведена в статус «переведено» и требует повторного одобрения.")
	default:
		s.setFlash(w, "toast", "Предложение принято")
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// rejectFinding rejects a suggested, open or outdated finding without altering
// the current translation.
func (s *Server) rejectFinding(w http.ResponseWriter, r *http.Request) {
	p, lang, f, finding, row, ok := s.findingCtx(w, r)
	if !ok {
		return
	}
	back := stringURL(p.Slug, row.Num, f)
	switch finding.State {
	case db.FindingSuggested, db.FindingOpen, db.FindingOutdated:
	default:
		s.setFlash(w, "err", "Это замечание уже закрыто.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	u := s.currentUser(r)
	if err := s.db.ResolveFinding(finding.ID, db.FindingRejected, u.ID); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	back = s.nextFindingURL(p, lang, row, f)
	s.audit(r, "review finding rejected", "project=%s lang=%s finding=%d string=%d",
		p.Slug, lang, finding.ID, row.Num)
	s.setFlash(w, "toast", "Замечание отклонено")
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// dismissOpenFinding dismisses an open Phase A finding before Phase B has run.
func (s *Server) dismissOpenFinding(w http.ResponseWriter, r *http.Request) {
	p, lang, f, finding, row, ok := s.findingCtx(w, r)
	if !ok {
		return
	}
	back := stringURL(p.Slug, row.Num, f)
	if finding.State != db.FindingOpen {
		s.setFlash(w, "err", "Это замечание уже обработано.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	u := s.currentUser(r)
	if err := s.db.ResolveFinding(finding.ID, db.FindingRejected, u.ID); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	back = s.nextFindingURL(p, lang, row, f)
	s.audit(r, "review finding rejected", "project=%s lang=%s finding=%d string=%d",
		p.Slug, lang, finding.ID, row.Num)
	s.setFlash(w, "toast", "Замечание отклонено")
	http.Redirect(w, r, back, http.StatusSeeOther)
}
