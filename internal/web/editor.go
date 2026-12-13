package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/rpy"
)

// ---------- strings ----------

// stringCtx resolves the project, language and string of a
// /{project}/{lang}/{num} request, plus the list filter the editor was opened
// with.
func (s *Server) stringCtx(w http.ResponseWriter, r *http.Request) (*db.Project, *db.String, db.Filter, []string, bool) {
	var f db.Filter
	p, ok := s.project(w, r, false)
	if !ok {
		return nil, nil, f, nil, false
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return nil, nil, f, nil, false
	}
	// "37", not "037" or "+37": one string, one address
	num, err := strconv.Atoi(r.PathValue("num"))
	if err != nil || num < 1 || strconv.Itoa(num) != r.PathValue("num") {
		s.fail(w, r, http.StatusNotFound, "Такой страницы нет.")
		return nil, nil, f, nil, false
	}
	var row *db.String
	if isReadOnly(r) {
		row, err = s.db.StringByNumRead(p.ID, num)
	} else {
		row, err = s.db.StringByNum(p.ID, num)
	}
	if err != nil {
		s.fail(w, r, http.StatusNotFound, fmt.Sprintf("В проекте «%s» нет строки № %d.", p.Name, num))
		return nil, nil, f, nil, false
	}
	return p, row, filterFrom(lang, r.URL.Query(), langs), langs, true
}

func (s *Server) stringEdit(w http.ResponseWriter, r *http.Request) {
	p, row, f, langs, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	u := s.currentUser(r)
	tr, err := s.db.TranslationForRead(row.ID, f.Lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	nav, err := s.db.Navigate(row, f)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// next untranslated string after this one, wrapping around to the start
	uf := db.Filter{Lang: f.Lang, Status: "untranslated"}
	nextUntr, _ := s.db.NextMatch(row, uf)
	if nextUntr == 0 {
		if first, _ := s.db.FirstMatch(p.ID, uf); first != row.Num {
			nextUntr = first
		}
	}

	chars, _ := s.db.Characters(p.ID)
	type ctxRow struct {
		db.StringRow
		URL string
		Who who
	}
	before, after, _ := s.db.Context(row, f.Lang, contextLines)
	wrap := func(rows []db.StringRow) []ctxRow {
		out := make([]ctxRow, len(rows))
		for i, sr := range rows {
			out[i] = ctxRow{sr, stringURL(p.Slug, sr.Num, f), describe(chars, sr.Speaker)}
		}
		return out
	}

	type sugg struct {
		db.Suggestion
		URL string // empty if the user may not open the other project
	}
	// the wording this line had before it was edited in the game, if the old
	// string is still around with a translation
	type similar struct {
		db.Similar
		URL string
	}
	var earlier []similar
	if !row.Obsolete && (tr == nil || tr.Status != "approved") {
		near, _ := s.db.SimilarObsolete(row, f.Lang, similarMinScore, 3)
		for _, c := range near {
			earlier = append(earlier, similar{c, stringURL(p.Slug, c.Num, db.Filter{Lang: f.Lang, Status: db.StatusObsolete})})
		}
	}

	found, _ := s.db.FindSuggestions(row, f.Lang, 8, u.ID, s.isAdmin(u))
	suggestions := make([]sugg, len(found))
	for i, sg := range found {
		suggestions[i].Suggestion = sg
		if sg.SameProject || s.isAdmin(u) {
			suggestions[i].URL = stringURL(sg.Slug, sg.Num, db.Filter{Lang: f.Lang})
		}
	}

	// other live strings in this project with the exact same source text whose
	// translation differs from this string's current text
	type dupRow struct {
		db.StringRow
		URL string
	}
	var duplicates []dupRow
	if occ, err := s.db.DuplicateOccurrences(p.ID, f.Lang, row.SourceText, row.ID, tr.Text); err == nil && len(occ) > 0 {
		duplicates = make([]dupRow, len(occ))
		for i, sr := range occ {
			duplicates[i] = dupRow{sr, stringURL(p.Slug, sr.Num, db.Filter{Lang: f.Lang})}
		}
	}

	langTabs := make([]link, len(langs))
	for i, l := range langs {
		lf := f
		lf.Lang = l
		langTabs[i] = link{Label: l, URL: stringURL(p.Slug, row.Num, lf), Cur: l == f.Lang}
	}

	var filterDesc []string
	if f.Status != "" {
		filterDesc = append(filterDesc, statusLabel(f.Status))
	}
	if f.File != "" {
		filterDesc = append(filterDesc, f.File)
	}
	if f.Q != "" {
		filterDesc = append(filterDesc, "«"+f.Q+"»")
	}

	urlOr := func(num int) string {
		if num == 0 {
			return ""
		}
		return stringURL(p.Slug, num, f)
	}
	// earlier versions of this translation; nothing to show while the only
	// version is the one in the field
	type version struct {
		db.Version
		Current    bool   // the newest: what the translation is now
		CanRestore bool   // its text differs from the current one
		By         string // who or what made it
	}
	history, _ := s.db.History(row.ID, f.Lang, historyShown)
	versions := make([]version, len(history))
	for i, v := range history {
		versions[i] = version{v, i == 0, v.Text != tr.Text, versionAuthor(v)}
	}
	if len(versions) == 1 && !versions[0].CanRestore {
		versions = nil
	}

	// live review finding for this string, with lazy outdated check against current TextMark
	type findingView struct {
		db.Finding
		Outdated bool
	}
	var finding *findingView
	var acceptURL, acceptApproveURL, rejectURL, dismissURL string
	if fmap, err := s.db.FindingsForStrings(p.ID, f.Lang, []int64{row.ID}); err == nil {
		if fnd, ok := fmap[row.ID]; ok {
			outdated := fnd.State == db.FindingOutdated || db.TextMark(tr.Text) != fnd.TranslationMark
			finding = &findingView{Finding: fnd, Outdated: outdated}
			fv := filterValues(f)
			base := fmt.Sprintf("/%s/%s/review/%d", p.Slug, f.Lang, fnd.ID)
			acceptURL = withQuery(base+"/accept", fv)
			fvAppr := filterValues(f)
			fvAppr.Set("approve", "1")
			acceptApproveURL = withQuery(base+"/accept", fvAppr)
			rejectURL = withQuery(base+"/reject", fv)
			dismissURL = withQuery(base+"/dismiss", fv)
		}
	}

	title := row.RenpyID
	if title == "" {
		title = "Строка"
	}
	s.page(w, r, "string_edit", map[string]any{
		"History":          versions,
		"HistoryShown":     historyShown,
		"RestoreURL":       withQuery(stringPath(p.Slug, f.Lang, row.Num, "restore"), filterValues(f)),
		"Title":            title + " · " + p.Name,
		"Section":          "projects",
		"Project":          p,
		"String":           row,
		"Trans":            tr,
		"Translation":      tr.Text,
		"Finding":          finding,
		"AcceptURL":        acceptURL,
		"AcceptApproveURL": acceptApproveURL,
		"RejectURL":        rejectURL,
		"DismissURL":       dismissURL,
		"F":                f,
		"LangTabs":         langTabs,
		"Nav":              nav,
		"Pos":              nav.Pos + 1,
		"FilterDesc":       strings.Join(filterDesc, " · "),
		"BackURL":          projectURL(p.Slug, f, nav.Pos/perPage+1),
		"PrevURL":          urlOr(nav.Prev),
		"NextURL":          urlOr(nav.Next),
		"NextUntrURL":      urlOr(nextUntr),
		"SaveURL":          withQuery(stringPath(p.Slug, f.Lang, row.Num, "save"), filterValues(f)),
		"Before":           wrap(before),
		"After":            wrap(after),
		"Duplicates":       duplicates,
		"Suggestions":      suggestions,
		"Earlier":          earlier,
		"Glossary":         s.glossaryFor(p.ID, f.Lang, row.SourceText),
		"ObsoleteURL":      withQuery(stringPath(p.Slug, f.Lang, row.Num, "obsolete"), filterValues(f)),
		"Who":              describe(chars, row.Speaker),
		"ContextURL":       contextURL(p.Slug, f.Lang),
		"MT":               s.machineBlock(p, row, f.Lang, s.isAdmin(u), ""),
	})
}

// ---------- machine suggestions ----------

// machineBlock is the data of the "mt" template: the model's last answer for
// a string, and the button that asks for a new one.
func (s *Server) machineBlock(p *db.Project, row *db.String, lang string, admin bool, problem string) map[string]any {
	m := map[string]any{
		"Enabled":    s.llm != nil,
		"IsAdmin":    admin,
		"Error":      problem,
		"SuggestURL": stringPath(p.Slug, lang, row.Num, "suggest"),
	}
	if saved, _ := s.db.MachineSuggestionsFor(row.ID, lang); saved != nil {
		m["Variants"], m["Model"], m["At"] = saved.Variants, saved.Model, saved.CreatedAt
	}
	return m
}

// stringSuggest asks the model for translations of one string and answers
// with the "mt" block, which the editor swaps in place.
func (s *Server) stringSuggest(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	u := s.currentUser(r)
	reply := func(problem string) {
		var buf bytes.Buffer
		data := s.machineBlock(p, row, f.Lang, s.isAdmin(u), problem)
		if err := s.tmpls["string_edit"].ExecuteTemplate(&buf, "mt", data); err != nil {
			log.Printf("render mt: %v", err)
			http.Error(w, "template error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(buf.Bytes())
	}
	if s.llm == nil {
		reply("Подсказки модели на этом сервере выключены.")
		return
	}
	select {
	case s.llmSlots <- struct{}{}:
		defer func() { <-s.llmSlots }()
	default:
		if s.suggestWait <= 0 {
			reply("Модель занята другими запросами. Попробуйте через несколько секунд.")
			return
		}
		t := time.NewTimer(s.suggestWait)
		defer t.Stop()
		select {
		case s.llmSlots <- struct{}{}:
			defer func() { <-s.llmSlots }()
		case <-t.C:
			reply("Модель занята другими запросами. Попробуйте через несколько секунд.")
			return
		case <-r.Context().Done():
			return
		}
	}

	// what the translator has typed so far, saved or not
	draft := cleanText(r.FormValue("text"))
	if len(draft) > maxTranslation {
		reply(fmt.Sprintf("Набранный перевод длиннее %d КБ — модели его не отправить.", maxTranslation>>10))
		return
	}
	tr, _ := s.db.TranslationForRead(row.ID, f.Lang)
	if draft == "" && tr != nil {
		draft = tr.Text
	}
	req := llm.Request{
		Lang:      f.Lang,
		Interface: row.Kind != rpy.KindDialog,
		Rules:     s.modelRules(),
		GameNotes: p.Notes,
		Line:      llm.Line{Speaker: row.Speaker, Text: row.SourceText, Translation: draft},
	}
	chars, _ := s.db.Characters(p.ID)
	for _, c := range chars {
		req.Characters = append(req.Characters, llm.Character{Code: c.Code, Name: c.Name, Note: c.Note, SpeechStyle: c.SpeechStyle})
	}
	before, after, _ := s.db.Context(row, f.Lang, llmLinesBefore)
	if len(after) > llmLinesAfter {
		after = after[:llmLinesAfter]
	}
	lines := func(rows []db.StringRow) []llm.Line {
		out := make([]llm.Line, len(rows))
		for i, sr := range rows {
			out[i] = llm.Line{Speaker: sr.Speaker, Text: sr.SourceText, Translation: sr.Text}
		}
		return out
	}
	req.Before, req.After = lines(before), lines(after)
	for _, t := range s.glossaryFor(p.ID, f.Lang, row.SourceText) {
		req.Glossary = append(req.Glossary, llm.Term{Term: t.Term, Translation: t.Translation, Note: t.Note})
	}
	if !row.Obsolete && (tr == nil || tr.Status != "approved") {
		near, _ := s.db.SimilarObsolete(row, f.Lang, similarMinScore, 2)
		for _, c := range near {
			req.Earlier = append(req.Earlier, llm.Line{Speaker: c.Speaker, Text: c.SourceText, Translation: c.Text})
		}
	}

	// counted before the model is asked (see db.TakeSuggestion); admins have
	// no limit: running the model over whole files is theirs anyway
	day, quota := db.Today(), 0
	if !s.isAdmin(u) {
		quota, _ = s.db.SuggestQuota()
	}
	took, err := s.db.TakeSuggestion(u.ID, day, quota)
	if err != nil {
		log.Printf("suggest string %d (%s): count: %v", row.ID, f.Lang, err)
		reply("Не удалось получить ответ модели.")
		return
	}
	if !took {
		reply(quotaProblem(quota, time.Now()))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), llmTimeout)
	defer cancel()
	res, err := s.llm.Suggest(ctx, req)
	if err != nil {
		log.Printf("suggest string %d (%s): %v", row.ID, f.Lang, err)
		if turnedAway(err) {
			if err := s.db.GiveBackSuggestion(u.ID, day); err != nil {
				log.Printf("suggest string %d (%s): give back: %v", row.ID, f.Lang, err)
			}
		}
		reply(suggestProblem(err))
		return
	}
	variants := make([]db.MachineVariant, len(res.Variants))
	for i, v := range res.Variants {
		variants[i] = db.MachineVariant{Text: v.Text, Note: v.Note}
	}
	if err := s.db.SaveMachineSuggestions(row.ID, f.Lang, variants, res.Model, u.ID); err != nil {
		log.Printf("save suggestions for string %d: %v", row.ID, err)
		reply("Не удалось сохранить ответ модели.")
		return
	}
	reply("")
}

// turnedAway tells a request the API refused, or that never reached it, as
// far as the error shows: it does not count against the day's limit. A
// connection lost halfway through the answer looks the same and is given
// back too: rare, and nothing a translator can bring about. A request that
// timed out, met an overloaded API or was given up on counts: the model may
// have done the work all the same, and the limit would not hold if dropping
// requests halfway were free.
func turnedAway(err error) bool {
	var e *llm.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Kind {
	case llm.KindAuth, llm.KindRateLimit, llm.KindRequest, llm.KindNetwork, llm.KindTooLong:
		return true
	}
	return false
}

// quotaProblem tells a translator that the day's suggestions are spent, and
// when there will be new ones.
func quotaProblem(quota int, now time.Time) string {
	now = now.UTC()
	left := now.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now)
	in := plural(int(math.Ceil(left.Hours())), "час", "часа", "часов")
	if left < time.Hour {
		in = plural(int(math.Ceil(left.Minutes())), "минуту", "минуты", "минут")
	}
	return fmt.Sprintf("На сегодня подсказки модели закончились: переводчику — %s в сутки. Новые будут через %s, в полночь по UTC. Лимит задаёт админ на странице «Сервер».",
		plural(quota, "подсказка", "подсказки", "подсказок"), in)
}

// suggestProblem says in the user's words why the model gave no answer.
func suggestProblem(err error) string {
	var e *llm.Error
	if !errors.As(err, &e) {
		return "Не удалось получить ответ модели."
	}
	switch e.Kind {
	case llm.KindAuth:
		return "API не принял ключ. Проверьте ключ в окружении сервера (LLM_API_KEY или ANTHROPIC_API_KEY)."
	case llm.KindRateLimit:
		return "Превышен лимит запросов к API. Попробуйте чуть позже."
	case llm.KindRefused:
		return "Модель отказалась переводить эту строку."
	case llm.KindRequest:
		return "API отклонил запрос — возможно, в LLM_MODEL неверное имя модели или в LLM_BASE_URL неверный адрес. Подробности в журнале сервера."
	case llm.KindUnavailable:
		return "API перегружен или не отвечает. Попробуйте позже."
	case llm.KindTooLong:
		return "Запрос слишком длинный для окна этой модели."
	case llm.KindNetwork:
		return "Нет связи с API."
	default:
		return "Модель ответила не по форме. Попробуйте ещё раз."
	}
}

// cleanText normalizes text typed into a textarea: browsers submit line
// breaks as CRLF, and NUL bytes cannot appear in a Ren'Py source file.
func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	return strings.ToValidUTF8(s, "�")
}

func (s *Server) stringSave(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	u := s.currentUser(r)
	cur, err := s.db.TranslationFor(row.ID, f.Lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	text := cleanText(r.FormValue("text"))
	if len(text) > maxTranslation {
		// every version goes into the history, and the editor compares it with the rest
		s.setFlash(w, "err", fmt.Sprintf("Перевод не сохранён: он длиннее %d КБ. Строка игры столько не вмещает — проверьте, не вставилось ли лишнее.", maxTranslation>>10))
		http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
		return
	}

	action := r.FormValue("action") // save | next | approve | approve_next | unapprove
	status := "translated"
	switch {
	case action == "approve" || action == "approve_next":
		status = "approved"
	case action == "unapprove":
	case cur.Status == "approved" && text == cur.Text:
		status = "approved" // saving without changes keeps the approval
	}
	if text == "" {
		status = "untranslated"
	}

	// a model's translation saved as it is has been read by a person: it
	// becomes theirs, with a version in the history to say who took it
	if text != cur.Text || status != cur.Status || cur.Machine {
		if err := s.db.SetTranslation(row.ID, f.Lang, text, status, u.ID, db.SourceEdit); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		switch {
		case status == "approved" && cur.Status != "approved":
			s.setFlash(w, "toast", "Одобрено")
		case text == "" && cur.Text != "":
			s.setFlash(w, "toast", "Перевод очищен")
		default:
			s.setFlash(w, "toast", "Сохранено")
		}
	}

	if action == "next" || action == "approve_next" {
		next, _ := s.db.NextMatch(row, f)
		if next == 0 {
			s.setFlash(w, "ok", "Это была последняя строка списка.")
			nav, _ := s.db.Navigate(row, f)
			http.Redirect(w, r, projectURL(p.Slug, f, nav.Pos/perPage+1), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, stringURL(p.Slug, next, f), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
}

// versionAuthor says who or what made a version of a translation.
func versionAuthor(v db.Version) string {
	switch v.Source {
	case db.SourceImport:
		if v.User != "" {
			return "импорт · " + v.User
		}
		return "импорт"
	case db.SourceInitial:
		if v.User != "" {
			return v.User + " · до ведения истории"
		}
		return "до ведения истории"
	case db.SourceReplace:
		if v.User != "" {
			return v.User + " · поиск и замена"
		}
		return "поиск и замена"
	case db.SourceRestore:
		if v.User != "" {
			return v.User + " · возврат версии"
		}
		return "возврат версии"
	case db.SourceMachine:
		if v.User != "" {
			return "модель · запустил " + v.User
		}
		return "модель"
	case db.SourceAuto:
		if v.User != "" {
			return "автоподстановка · " + v.User
		}
		return "автоподстановка"
	case db.SourceRevert:
		if v.User != "" {
			return v.User + " · откат правок"
		}
		return "откат правок"
	case db.SourceReview:
		if v.User != "" {
			return v.User + " · проверка модели"
		}
		return "проверка модели"
	}
	if v.User != "" {
		return v.User
	}
	return "пользователь удалён"
}

// stringRestore brings an earlier version of a translation back. The current
// text is not lost: it stays in the history as a version of its own.
func (s *Server) stringRestore(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.FormValue("version"), 10, 64)
	v, err := s.db.VersionByID(id)
	if err != nil || v.StringID != row.ID || v.Language != f.Lang {
		s.fail(w, r, http.StatusNotFound, "У этой строки нет такой версии.")
		return
	}
	cur, err := s.db.TranslationFor(row.ID, f.Lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if v.Text != cur.Text {
		// a restored text is a translation again, to be approved anew
		if err := s.db.SetTranslation(row.ID, f.Lang, v.Text, "translated", s.currentUser(r).ID, db.SourceRestore); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.setFlash(w, "toast", "Версия возвращена")
	}
	http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
}

// stringObsolete marks one string as gone from the game, or brings it back,
// by hand — for what a sync cannot know, such as a file deleted from the game.
func (s *Server) stringObsolete(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Это может делать только админ.")
		return
	}
	obsolete := r.FormValue("value") == "1"
	if err := s.db.SetObsolete(row.ID, obsolete); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if obsolete {
		s.setFlash(w, "toast", "Строка помечена устаревшей")
	} else {
		s.setFlash(w, "toast", "Строка возвращена в работу")
	}
	http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
}

var reGroupAnchor = regexp.MustCompile(`^group-[0-9a-f]{12}$`)

// duplicateAnchor returns a deterministic HTML element id for a duplicate group
// card so the page can scroll back to the next group after a merge or ignore.
func duplicateAnchor(sourceText string) string {
	sum := sha256.Sum256([]byte(sourceText))
	return "group-" + hex.EncodeToString(sum[:6])
}

// mergeDuplicates handles POST /{project}/{lang}/merge-duplicates from the
// Duplicates tab: action=merge unifies every live occurrence of source_text in
// lang to winning_text; action=ignore marks source_text as an intentional
// contextual divergence.
func (s *Server) mergeDuplicates(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	f := filterFrom(lang, r.URL.Query(), langs)
	f.Status = db.StatusDuplicates
	page := atoiDef(r.URL.Query().Get("page"), 1)
	back := projectURL(p.Slug, f, page)
	if anchor := r.FormValue("anchor"); reGroupAnchor.MatchString(anchor) {
		back += "#" + anchor
	}

	sourceText := cleanText(r.FormValue("source_text"))
	if sourceText == "" {
		s.setFlash(w, "err", "Не указан исходный текст для объединения.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	switch r.FormValue("action") {
	case "merge":
		winningText := cleanText(r.FormValue("winning_text"))
		if strings.TrimSpace(winningText) == "" {
			s.setFlash(w, "err", "Введите непустой вариант перевода.")
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		if len(winningText) > maxTranslation {
			s.setFlash(w, "err", fmt.Sprintf("Перевод длиннее %d КБ — применить нельзя.", maxTranslation>>10))
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		u := s.currentUser(r)
		updated, err := s.db.MergeDuplicates(p.ID, lang, sourceText, winningText, u.ID)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.audit(r, "strings merged", "project=%s lang=%s strings=%d", p.Slug, lang, updated)
		if updated > 0 {
			s.setFlash(w, "toast", fmt.Sprintf("Объединено: %s", plural(updated, "строка", "строки", "строк")))
		} else {
			s.setFlash(w, "toast", "Изменений нет")
		}
		http.Redirect(w, r, back, http.StatusSeeOther)
	case "ignore":
		if err := s.db.IgnoreDuplicate(p.ID, sourceText); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.audit(r, "duplicate ignored", "project=%s lang=%s", p.Slug, lang)
		s.setFlash(w, "toast", "Помечено как корректное расхождение")
		http.Redirect(w, r, back, http.StatusSeeOther)
	default:
		s.fail(w, r, http.StatusBadRequest, "Неизвестное действие.")
	}
}
