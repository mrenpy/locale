package web

import (
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strings"

	"locale/internal/db"
)

// ---------- project context ----------

// who is how a speaker is shown: by the name the team gave the character,
// or, until someone does, by the raw code from the script.
type who struct {
	Code  string // character code, "" for narration and string-literal speakers
	Label string // name, or the speaker as written in the script
	Named bool
	Note  string
	Title string // tooltip
}

func describe(chars map[string]db.Character, speaker string) who {
	code := db.SpeakerCode(speaker)
	c := chars[code]
	if c.Name == "" {
		return who{Code: code, Label: speaker, Note: c.Note, Title: "Кто говорит: " + speaker}
	}
	title := c.Name + " (" + speaker + ")"
	if c.Note != "" {
		// a tooltip is for a glance: of a long description, its beginning
		note := strings.Join(strings.Fields(c.Note), " ")
		if r := []rune(note); len(r) > tooltipNoteLen {
			note = strings.TrimSpace(string(r[:tooltipNoteLen])) + "…"
		}
		title += " — " + note
	}
	return who{Code: code, Label: c.Name, Named: true, Note: c.Note, Title: title}
}

// Limits of what is typed on the context page and for the model, in
// characters. A character's description is as much for the model as for
// people — who she is, how she talks, whom she calls what — and takes room.
const (
	maxGameNotes            = 4000
	maxCharacterName        = 80
	maxCharacterNote        = 2000
	maxCharacterSpeechStyle = 200
	maxModelRules           = 4000
	tooltipNoteLen          = 200
)

// modelRules is what the team asks of a model in every project (the server
// page sets it).
func (s *Server) modelRules() string {
	rules, err := s.db.Setting(db.SettingModelRules)
	if err != nil {
		log.Printf("model rules: %v", err)
	}
	return rules
}

// contextURL is the project's context page; lang picks the glossary shown
// there, the one thing on it that is kept per language.
func contextURL(slug, lang string) string {
	v := url.Values{}
	if lang != "" {
		v.Set("lang", lang)
	}
	return withQuery("/"+slug+"/context", v)
}

// clip trims s and cuts it to at most n characters.
func clip(s string, n int) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > n {
		s = string(r[:n])
	}
	return s
}

func (s *Server) contextPage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	speakers, err := s.db.Speakers(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	// the glossary is kept per language; the page edits the one in ?lang=
	langs, _ := s.db.ListLanguages(p.ID)
	lang := r.URL.Query().Get("lang")
	if !contains(langs, lang) {
		lang = ""
		if len(langs) > 0 {
			lang = langs[0]
		}
	}
	langTabs := make([]link, len(langs))
	for i, l := range langs {
		langTabs[i] = link{Label: l, URL: contextURL(p.Slug, l), Cur: l == lang}
	}
	terms, _ := s.db.Glossary(p.ID, lang)
	// room for new entries below the existing ones
	for i := 0; i < glossaryBlankRows; i++ {
		terms = append(terms, db.Term{})
	}
	s.page(w, r, "context", map[string]any{
		"Title":          "Контекст · " + p.Name,
		"Section":        "projects",
		"Project":        p,
		"Speakers":       speakers,
		"Lang":           lang,
		"LangTabs":       langTabs,
		"Terms":          terms,
		"BackURL":        projectURL(p.Slug, db.Filter{Lang: lang}, 1),
		"ContextURL":     contextURL(p.Slug, lang),
		"NotesMax":       maxGameNotes,
		"NameMax":        maxCharacterName,
		"NoteMax":        maxCharacterNote,
		"SpeechStyleMax": maxCharacterSpeechStyle,
	})
}

// contextSave stores the notes and the character list. Any member of the
// project may edit them: translators are the ones who know the characters.
func (s *Server) contextSave(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return
	}
	codes, names, notes := r.PostForm["code"], r.PostForm["name"], r.PostForm["note"]
	styles := r.PostForm["speech_style"]
	if len(names) != len(codes) || len(notes) != len(codes) || (len(styles) != 0 && len(styles) != len(codes)) {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return
	}
	chars := make([]db.Character, 0, len(codes))
	for i, code := range codes {
		if code == "" || len(code) > 100 {
			continue
		}
		style := ""
		if i < len(styles) {
			style = clip(cleanText(styles[i]), maxCharacterSpeechStyle)
		}
		chars = append(chars, db.Character{
			Code:        code,
			Name:        clip(names[i], maxCharacterName),
			Note:        clip(cleanText(notes[i]), maxCharacterNote),
			SpeechStyle: style,
		})
	}
	about := strings.ReplaceAll(r.PostFormValue("about"), "\r\n", "\n")
	if err := s.db.SetProjectNotes(p.ID, clip(about, maxGameNotes)); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.db.SaveCharacters(p.ID, chars); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// the glossary of the language the page was showing
	langs, _ := s.db.ListLanguages(p.ID)
	lang := r.URL.Query().Get("lang")
	if contains(langs, lang) {
		terms, translations, termNotes := r.PostForm["g_term"], r.PostForm["g_translation"], r.PostForm["g_note"]
		if len(translations) != len(terms) || len(termNotes) != len(terms) {
			s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
			return
		}
		glossary := make([]db.Term, 0, len(terms))
		for i := range terms {
			if term := clip(terms[i], 100); term != "" {
				glossary = append(glossary, db.Term{Term: term, Translation: clip(translations[i], 200), Note: clip(termNotes[i], 200)})
			}
		}
		if err := s.db.SaveGlossary(p.ID, lang, glossary); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	}

	s.setFlash(w, "ok", "Контекст сохранён.")
	http.Redirect(w, r, contextURL(p.Slug, lang), http.StatusSeeOther)
}

// glossaryFor returns the glossary terms that occur in a source text and have
// a translation into lang.
func (s *Server) glossaryFor(projectID int64, lang, source string) []db.Term {
	all, _ := s.db.Glossary(projectID, lang)
	var out []db.Term
	for _, t := range db.MatchTerms(all, source) {
		if t.Translation != "" {
			out = append(out, t)
		}
	}
	return out
}

// ---------- search and replace ----------

// replaceOptions reads the search-and-replace form.
func replaceOptions(v url.Values) db.ReplaceOptions {
	return db.ReplaceOptions{
		Find:      cleanText(v.Get("find")),
		Replace:   cleanText(v.Get("replace")),
		MatchCase: v.Get("case") == "1",
		WholeWord: v.Get("word") == "1",
		File:      v.Get("file"),
	}
}

// marked renders text with the given stretches highlighted.
func marked(text string, spans []db.Span, class string) template.HTML {
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.Start < last || s.End > len(text) {
			continue
		}
		b.WriteString(template.HTMLEscapeString(text[last:s.Start]))
		b.WriteString(`<mark class="` + class + `">`)
		b.WriteString(template.HTMLEscapeString(text[s.Start:s.End]))
		b.WriteString(`</mark>`)
		last = s.End
	}
	b.WriteString(template.HTMLEscapeString(text[last:]))
	return template.HTML(b.String())
}

// replacePage is the search-and-replace form and, once something is searched
// for, a preview of every translation it would change.
func (s *Server) replacePage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	o := replaceOptions(r.URL.Query())

	type hit struct {
		db.ReplaceHit
		URL           string
		Before, After template.HTML
	}
	var shown []hit
	total, occurrences := 0, 0
	if lang != "" && o.Find != "" {
		hits, err := s.db.FindReplace(p.ID, lang, o)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		total = len(hits)
		for i, h := range hits {
			occurrences += h.Count
			if i < replaceShown {
				shown = append(shown, hit{h, stringURL(p.Slug, h.Num, db.Filter{Lang: lang}),
					marked(h.Before, h.Old, "old"), marked(h.After, h.New, "new")})
			}
		}
	}
	// the same search in another language
	langTabs := make([]link, len(langs))
	for i, l := range langs {
		langTabs[i] = link{Label: l, URL: withQuery(toolURL(p.Slug, l, "replace"), r.URL.Query()), Cur: l == lang}
	}
	files, _, _ := s.db.FileStats(p.ID, lang)
	s.page(w, r, "replace", map[string]any{
		"Title":       "Найти и заменить · " + p.Name,
		"Section":     "projects",
		"Project":     p,
		"Lang":        lang,
		"LangTabs":    langTabs,
		"ReplaceURL":  toolURL(p.Slug, lang, "replace"),
		"O":           o,
		"Files":       files,
		"Searched":    o.Find != "",
		"Hits":        shown,
		"Total":       total,
		"Occurrences": occurrences,
		"BackURL":     projectURL(p.Slug, db.Filter{Lang: lang}, 1),
	})
}

// replaceApply carries the replacement out. It is computed again here from
// the same form, so what is replaced is what matches now, not what a preview
// showed a while ago.
func (s *Server) replaceApply(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	o := replaceOptions(r.PostForm)
	back := toolURL(p.Slug, lang, "replace")
	if o.Find == "" {
		s.setFlash(w, "err", "Укажите, что искать.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk)
	}
	n, occurrences, err := s.db.ApplyReplace(p.ID, lang, o, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if n == 0 {
		s.setFlash(w, "err", "Ничего не заменено: совпадений нет.")
	} else {
		s.setFlash(w, "ok", fmt.Sprintf("Заменено: %s в %s. Прежний текст каждого есть в истории строки.",
			plural(occurrences, "вхождение", "вхождения", "вхождений"), plural(n, "переводе", "переводах", "переводах")))
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
