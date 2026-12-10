package web

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"locale/internal/db"
)

// ---------- server page & backups ----------

func (s *Server) adminServer(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	type backup struct {
		Name string
		Size string
		Time string // UTC, as the timestamps from the database
	}
	list, err := db.ListBackups(s.backupDir)
	if err != nil {
		log.Printf("backup: %v", err)
	}
	backups := make([]backup, len(list))
	for i, b := range list {
		backups[i] = backup{b.Name, fileSize(b.Size), b.Time.UTC().Format("2006-01-02 15:04:05")}
	}
	dir, err := filepath.Abs(s.backupDir)
	if err != nil {
		dir = s.backupDir
	}
	model := ""
	if s.llm != nil {
		model = s.llm.Describe()
	}
	quota, _ := s.db.SuggestQuota()
	usage, err := s.db.SuggestionsOn(db.Today())
	if err != nil {
		log.Printf("model usage: %v", err)
	}
	more := 0
	if len(usage) > usageShown {
		usage, more = usage[:usageShown], len(usage)-usageShown
	}
	s.page(w, r, "admin_server", map[string]any{
		"Title":     "Сервер",
		"Section":   "server",
		"Backups":   backups,
		"BackupDir": dir,
		"Keep":      s.backupKeep,
		"Model":     model,
		"Rules":     s.modelRules(),
		"RulesMax":  maxModelRules,
		"Quota":     quota,
		"QuotaMax":  maxSuggestQuota,
		"Usage":     usage,
		"UsageMore": more,
		"Version":   s.version,
	})
}

// Limits of the model's suggestions on the Server page.
const (
	maxSuggestQuota = 100000 // suggestions a day; more is no limit, and 0 says so
	usageShown      = 10     // people listed with today's count, the rest summed up
)

// modelQuotaSave sets how many suggestions of the model a translator may ask
// for a day (see db.TakeSuggestion).
func (s *Server) modelQuotaSave(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("quota")))
	if err != nil || n < 0 || n > maxSuggestQuota {
		s.setFlash(w, "err", fmt.Sprintf("Лимит — число от 0 до %d; 0 — без ограничения.", maxSuggestQuota))
		http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
		return
	}
	was, _ := s.db.SuggestQuota()
	if err := s.db.SetSuggestQuota(n); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if n != was {
		s.audit(r, "model quota set", "daily=%d was=%d", n, was)
	}
	if n == 0 {
		s.setFlash(w, "ok", "Подсказки модели больше не ограничены.")
	} else {
		s.setFlash(w, "ok", fmt.Sprintf("Лимит сохранён: переводчику — %s модели в сутки.", plural(n, "подсказка", "подсказки", "подсказок")))
	}
	http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
}

// modelRulesSave stores what the model is told in every project. Admins
// only: it changes what every translator's suggestions come out like.
func (s *Server) modelRulesSave(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	rules := clip(cleanText(r.PostFormValue("rules")), maxModelRules)
	was := s.modelRules()
	if err := s.db.SetSetting(db.SettingModelRules, rules); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if rules != was {
		s.audit(r, "model rules set", "chars=%d", utf8.RuneCountInString(rules))
	}
	if rules == "" {
		s.setFlash(w, "ok", "Общих указаний для модели больше нет.")
	} else {
		s.setFlash(w, "ok", "Указания сохранены. Модель получит их со следующего запроса; перевод файла, который уже идёт, закончится с прежними.")
	}
	http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
}

func (s *Server) backupNow(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	b, err := func() (db.BackupFile, error) {
		s.backupMu.Lock()
		defer s.backupMu.Unlock() // a panic in the copy must not leave every later copy waiting
		return s.db.BackupContext(r.Context(), s.backupDir, s.backupKeep)
	}()
	if err != nil {
		log.Printf("backup: %v", err)
		s.setFlash(w, "err", "Не удалось сделать копию: "+err.Error())
	} else {
		s.audit(r, "backup made", "file=%s", b.Name)
		s.setFlash(w, "ok", "Копия создана: "+b.Name)
	}
	http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
}

func (s *Server) backupDownload(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	// every account's password hash goes with it: the password again
	if !s.confirmed(w, r, "/admin/server") {
		return
	}
	name := r.PathValue("name")
	path := filepath.Join(s.backupDir, name)
	if !db.IsBackupName(name) { // also keeps the path inside the backup directory
		s.fail(w, r, http.StatusNotFound, "Такой копии нет.")
		return
	}
	if _, err := os.Stat(path); err != nil {
		s.fail(w, r, http.StatusNotFound, "Такой копии нет.")
		return
	}
	// every account's password hash and every session goes with it
	s.audit(r, "backup downloaded", "file=%s", name)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	allowLong(w, false)
	http.ServeFile(w, r, path)
}

// ---------- admin ----------

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	users, _ := s.db.ListUsers()
	byUser, _ := s.db.AllUserProjects()
	type row struct {
		db.User
		Projects  []db.Project
		RemovedAt string // when a request nobody answers goes (StartHousekeeping)
	}
	rows := make([]row, 0, len(users))
	pending := 0
	for _, u := range users {
		projs := byUser[u.ID]
		removed := ""
		if at, err := time.Parse(time.DateTime, u.AppliedAt); err == nil && u.Role == "pending" {
			removed = at.Add(pendingKept).Format(time.DateTime)
		}
		rows = append(rows, row{u, projs, removed})
		if u.Role == "pending" {
			pending++
		}
	}
	invites, err := s.db.OpenInvites()
	if err != nil {
		log.Printf("invites: %v", err)
	}
	s.page(w, r, "admin_users", map[string]any{
		"Title":   "Пользователи",
		"Section": "users",
		"Users":   rows,
		"Pending": pending,
		"Me":      s.currentUser(r).ID,
		"Mode":    s.registrationMode(),
		"Invites": invites,
		"Program": Program(),
	})
}

func (s *Server) setRole(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	// giving and taking rights asks for the password again; keeping a
	// request waiting does not
	if r.FormValue("keep") == "" && !s.confirmed(w, r, "/admin/users") {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	role := r.FormValue("role")
	target, err := s.db.UserByID(id)
	switch {
	case err != nil:
		s.setFlash(w, "err", "Такого пользователя нет.")
	case r.FormValue("keep") != "":
		// "не удалять": a request kept waiting by an admin is no longer one
		// that runs out — if it is still a request: another admin may have
		// answered it meanwhile, and that answer stands
		if !s.db.IsApplicant(id) {
			s.setFlash(w, "err", fmt.Sprintf("Заявки %s уже нет — роль не изменена.", target.Username))
		} else if err := s.db.SetUserRole(id, "pending"); err != nil {
			s.setFlash(w, "err", err.Error())
		} else {
			s.setFlash(w, "ok", fmt.Sprintf("%s ждёт дальше: заявку не удалят через две недели.", target.Username))
		}
	case role != "admin" && role != "translator" && role != "pending":
		s.setFlash(w, "err", "Неизвестная роль.")
	case target.Role == role:
	default:
		if target.Role == "admin" {
			if n, _ := s.db.CountAdmins(); n <= 1 {
				s.setFlash(w, "err", "Это единственный админ. Сначала назначьте админом кого-то ещё.")
				break
			}
		}
		if err := s.db.SetUserRole(id, role); err != nil {
			s.setFlash(w, "err", err.Error())
		} else {
			s.audit(r, "role changed", "account=%s role=%s was=%s", loggedName(target.Username), role, target.Role)
			s.setFlash(w, "ok", fmt.Sprintf("Роль %s: %s.", target.Username, roleLabel(role)))
		}
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- a person's edits ----------

// editsShown is how many of a person's versions their page lists.
const editsShown = 300

// editsSince reads the day a person's page starts from, "ГГГГ-ММ-ДД" in
// UTC, as a time.DateTime; "" with ok for none given, !ok for one that is
// not a day.
func editsSince(day string) (since string, ok bool) {
	if day == "" {
		return "", true
	}
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return "", false
	}
	return t.Format(time.DateTime), true
}

func editsURL(id int64, day string) string {
	v := url.Values{}
	if day != "" {
		v.Set("since", day)
	}
	return withQuery("/admin/users/"+strconv.FormatInt(id, 10)+"/edits", v)
}

// userEdits lists what one person changed in translations, newest first,
// and offers to undo it.
func (s *Server) userEdits(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := s.db.UserByID(id)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Такого пользователя нет.")
		return
	}
	day := r.URL.Query().Get("since")
	since, ok := editsSince(day)
	if !ok {
		day, since = "", ""
	}
	edits, total, err := s.db.UserEdits(id, since, editsShown)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	type row struct {
		db.Edit
		URL string
		How string // how the version was made, when not in the editor
	}
	rows := make([]row, len(edits))
	for i, e := range edits {
		rows[i] = row{Edit: e, URL: stringURL(e.Slug, e.Num, db.Filter{Lang: e.Language})}
		if e.Source != db.SourceEdit {
			rows[i].How = versionAuthor(db.Version{Source: e.Source})
		}
	}
	s.page(w, r, "user_edits", map[string]any{
		"Title":   "Правки · " + target.Username,
		"Section": "users",
		"Target":  target,
		"Edits":   rows,
		"Total":   total,
		"Shown":   len(rows),
		"Since":   day,
		"Today":   time.Now().UTC().Format(time.DateOnly),
		"Backups": s.backupKeep > 0,
	})
}

// revertEdits undoes what one person changed since a day (see
// db.RevertEdits). A copy of the database is made first.
func (s *Server) revertEdits(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := s.db.UserByID(id)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Такого пользователя нет.")
		return
	}
	day := r.FormValue("since")
	since, ok := editsSince(day)
	back := editsURL(id, day)
	if !ok || since == "" {
		s.setFlash(w, "err", "Выберите день, с которого откатить правки.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if s.backupKeep > 0 {
		if err := s.backupIfOlder(backupBeforeBulk); err != nil {
			s.setFlash(w, "err", "Не удалось сделать копию базы перед откатом, поэтому ничего не изменено: "+err.Error())
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
	}
	reverted, left, err := s.db.RevertEdits(id, since, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if reverted > 0 {
		s.audit(r, "edits reverted", "account=%s since=%s strings=%d left=%d", loggedName(target.Username), day, reverted, left)
	}
	msg := fmt.Sprintf("Правки %s с %s откачены: %s.", target.Username, day, plural(reverted, "перевод", "перевода", "переводов"))
	if reverted == 0 {
		msg = fmt.Sprintf("Откатывать нечего: с %s нет переводов, где последняя версия — от %s.", day, target.Username)
	}
	if left > 0 {
		msg += " " + fmt.Sprintf("Не тронуто: %s — их потом меняли другие или их уже откатили.", plural(left, "перевод", "перевода", "переводов"))
	}
	s.setFlash(w, "ok", msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if !s.isAdmin(u) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	if !s.confirmed(w, r, "/admin/users") {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id == u.ID {
		s.setFlash(w, "err", "Нельзя удалить собственный аккаунт.")
	} else if target, err := s.db.UserByID(id); err == nil {
		if err := s.db.DeleteUser(id); err != nil {
			s.setFlash(w, "err", err.Error())
		} else {
			s.audit(r, "account deleted", "account=%s role=%s", loggedName(target.Username), target.Role)
			s.setFlash(w, "ok", "Пользователь "+target.Username+" удалён.")
		}
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- account ----------

func (s *Server) accountForm(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "account", map[string]any{"Title": "Аккаунт", "Section": "account", "MinPassword": minPassword})
}

func (s *Server) accountSave(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	username := strings.TrimSpace(r.FormValue("username"))
	current := r.FormValue("current_password")
	newPass := r.FormValue("new_password")
	back := func(kind, msg string) {
		s.setFlash(w, kind, msg)
		http.Redirect(w, r, "/account", http.StatusSeeOther)
	}

	if !reUsername.MatchString(username) {
		back("err", "Имя пользователя: 3–32 символа, только латинские буквы, цифры и _ . -")
		return
	}
	if username == u.Username && newPass == "" {
		back("ok", "Менять нечего.")
		return
	}
	if newPass != "" {
		if problem := PasswordProblem(newPass, username); problem != "" {
			back("err", problem)
			return
		}
	}
	checked, problem, done := s.checkPassword(w, r, u, current)
	if done {
		return
	} else if problem != "" {
		back("err", problem)
		return
	}
	// the password was given: actions that ask for it again need it not now
	_ = s.db.ConfirmSession(s.sessionToken(r), time.Now())
	// a new name must not be the password either
	if newPass == "" && strings.EqualFold(current, username) {
		back("err", "Имя пользователя не должно совпадать с паролем.")
		return
	}
	if username != u.Username {
		if other, err := s.db.UserByName(username); err == nil && other.ID != u.ID {
			back("err", "Это имя уже занято.")
			return
		}
	}
	var newHash []byte
	if newPass != "" {
		release, ok := s.passwordSlot(w, r)
		if !ok {
			return
		}
		var err error
		newHash, err = bcrypt.GenerateFromPassword([]byte(newPass), bcrypt.DefaultCost)
		release()
		if err != nil {
			back("err", "Новый пароль слишком длинный.")
			return
		}
	}

	// the password first: if another was set meanwhile, nothing changes
	if newHash != nil {
		// only over the password just checked: if another was set meanwhile
		// ("locale passwd", another browser), that one stands
		changed, err := s.db.ChangePassword(u.ID, checked, string(newHash))
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if !changed {
			msg := "Пароль этого аккаунта только что сменили в другом месте, поэтому новый не сохранён."
			if username != u.Username {
				msg = "Пароль этого аккаунта только что сменили в другом месте, поэтому ни новый пароль, ни новое имя не сохранены."
			}
			back("err", msg+" Если вход завершился, войдите с тем паролем.")
			return
		}
		// whoever got hold of the old password, or of a session, is out now,
		// and no browser is known to the account any more; this one stays
		// logged in and known
		if c, err := r.Cookie(s.sessionCookie()); err == nil {
			if err := s.db.EndOtherSessions(u.ID, c.Value); err != nil {
				log.Printf("account %s: ending other sessions: %v", u.Username, err)
			}
		}
		codes, _ := s.db.Codes(u.ID)
		s.markDevice(w, r, u.ID, deviceProof(string(newHash), codes))
		s.audit(r, "password changed", "")
	}
	if username != u.Username {
		if err := s.db.UpdateUsername(u.ID, username); err != nil {
			msg := "Это имя уже занято."
			if newHash != nil {
				msg = "Пароль сменён, вход на других устройствах завершён. А имя уже занято — выберите другое."
			}
			back("err", msg)
			return
		}
		s.audit(r, "name changed", "new=%s", loggedName(username))
	}
	if newHash != nil {
		back("ok", "Сохранено. Вход на других устройствах завершён.")
		return
	}
	back("ok", "Сохранено.")
}
