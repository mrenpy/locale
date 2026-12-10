package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"locale/internal/db"
	"locale/internal/web"
)

// Commands run on the server itself, instead of serving:
//
//	locale adduser [-admin] NAME   make an account (an admin with -admin)
//	locale passwd NAME             give an account a new password
//	locale totp-off NAME           turn off two-factor codes for an account
//	locale backup DIR              a whole copy, for taking off the server
//
// The first admin is made this way and only this way: through the website
// whoever opened it first would be admin. A locked-out admin gets back in
// the same way. They work on the database the server uses (DB), and may be
// run while it runs.

// self is the program as it was started this time, to repeat in hints: they
// then work wherever the command did.
func self() string {
	p := os.Args[0]
	if runtime.GOOS == "windows" {
		if strings.ContainsAny(p, " '\u2018\u2019\u201A\u201B&()%^;,`$@{}[]") {
			return "& " + psQuote(p) // PowerShell's way to run a quoted path
		}
		return p
	}
	return shQuote(p)
}

// usage is the help, with the program as it is started here.
func usage() string {
	p := self()
	return fmt.Sprintf(`Команды:
  %-30s запустить сервер
  %-30s создать пользователя; с -admin — админа
  %-30s задать пользователю новый пароль (его входы завершатся)
  %-30s выключить вход с кодом (потерян телефон); его входы завершатся
  %-30s целая копия — база и вложения — в папку, чтобы унести её с сервера
  %-30s показать версию

Пароль спрашивается в консоли. Если ввод не из консоли, пароль — первая строка ввода.
База — та же, что у сервера: DB (по умолчанию data/locale.db от папки, где запускают).
Имя, которое начинается с «-», пишут после «--»: %s adduser -- -имя
`, p, p+" adduser [-admin] ИМЯ", p+" passwd ИМЯ", p+" totp-off ИМЯ", p+" backup ПАПКА", p+" --version", p)
}

// command runs the command args name, if they name one. It returns false
// when args are for the server.
func command(args []string, dbPath string, in io.Reader, out io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "adduser":
		// -admin may come before the name or after it; after "--" all is names
		admin, names, flags := false, []string{}, true
		for _, a := range args[1:] {
			switch {
			case flags && a == "--":
				flags = false
			case flags && (a == "-admin" || a == "--admin"):
				admin = true
			case flags && strings.HasPrefix(a, "-"):
				return true, fmt.Errorf("неизвестный флаг %s: %s adduser [-admin] ИМЯ (имя с «-» в начале пишут после «--»)", a, self())
			default:
				names = append(names, a)
			}
		}
		if len(names) != 1 {
			return true, fmt.Errorf("укажите одно имя: %s adduser [-admin] ИМЯ", self())
		}
		return true, addUser(dbPath, names[0], admin, in, out)
	case "passwd":
		if len(args) == 3 && args[1] == "--" {
			args = args[1:]
		}
		if len(args) != 2 {
			return true, fmt.Errorf("укажите имя: %s passwd ИМЯ", self())
		}
		return true, setPassword(dbPath, args[1], in, out)
	case "totp-off":
		if len(args) == 3 && args[1] == "--" {
			args = args[1:]
		}
		if len(args) != 2 {
			return true, fmt.Errorf("укажите имя: %s totp-off ИМЯ", self())
		}
		return true, totpOff(dbPath, args[1], out)
	case "backup":
		if len(args) != 2 {
			return true, fmt.Errorf("укажите папку: %s backup ПАПКА", self())
		}
		return true, backupTo(dbPath, args[1], out)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(out, usage())
		return true, nil
	}
	return true, fmt.Errorf("неизвестная команда %q\n\n%s", args[0], usage())
}

// openDB opens the server's database for a command (data.go): it refuses
// one that is gone or not the one its folder had, and notes nothing next
// to it — that is the server's.
func openDB(dbPath string, out io.Writer) (*db.DB, error) {
	abs, _ := filepath.Abs(dbPath)
	_, statErr := os.Stat(dbPath)
	d, st, err := openData(dbPath, false)
	if err != nil {
		return nil, identityProblem(err)
	}
	if errors.Is(statErr, os.ErrNotExist) {
		// most likely run from another folder than the server, or without its DB
		fmt.Fprintf(out, "База: %s — её не было, создана новая.\nЕсли сервер работает с другой базой, укажите её в DB, как у сервера.\n", abs)
	} else {
		fmt.Fprintf(out, "База: %s\n", abs)
	}
	if st.adopted {
		fmt.Fprintf(out, "База сделана прежней версией и номера не имела; она получила номер из %s.\n", db.IdentityFile(dbPath))
	}
	if len(st.narrowed) > 0 {
		fmt.Fprintf(out, "Доступ к ним теперь только у этого пользователя: %s\n", strings.Join(st.narrowed, ", "))
	}
	return d, nil
}

// identityProblem words a refusal of openData for a command.
func identityProblem(err error) error {
	var ie *db.IdentityError
	if !errors.As(err, &ie) {
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("%v\nЭтому пользователю не прочитать файл данных — возможно, его сделала команда, запущенная от другого (root). Отдайте файл пользователю сервера (chown) или, если это метка .id, удалите её", err)
		}
		return err
	}
	what := "Базы " + ie.Path + " нет, а " + ie.Marker + " говорит, что здесь была база."
	if ie.Have != "" {
		what = "База " + ie.Path + " — не та, что была в этой папке (так говорит " + ie.Marker + ")."
	}
	return fmt.Errorf("%s\nЕсли база потерялась, восстановите копию из %s (остановите сервер, положите копию на место %s и удалите рядом -wal и -shm) или укажите в DB путь к нужной базе.\nЧтобы нарочно начать здесь с новой или другой базой, удалите %s.",
		what, filepath.Join(filepath.Dir(ie.Path), "backups"), ie.Path, ie.Marker)
}

// backupTo makes a whole copy in dir — the database and the contents of
// the attachments, which copies of the database alone do not hold — for
// taking off the server: rclone, restic or rsync pick the folder up
// (README). Copies in dir are kept as in the server's own backups folder,
// by BACKUP_KEEP; the attachments' contents only ever grow there, one file
// per content.
func backupTo(dbPath, dir string, out io.Writer) error {
	abs, _ := filepath.Abs(dbPath)
	if _, err := os.Stat(dbPath); err != nil {
		return fmt.Errorf("базы %s нет — копировать нечего; если сервер работает с другой базой, укажите её в DB, как у сервера", abs)
	}
	// the copy must not land among the live data: inside files/ it would
	// copy itself again on every run; in the server's own backups/ its
	// BACKUP_KEEP, not the server's, would decide which copies stay
	data := filepath.Dir(dbPath)
	switch {
	case within(dir, filepath.Join(data, "files")):
		return fmt.Errorf("папка для копии не может лежать в папке вложений %s — возьмите отдельную", filepath.Join(data, "files"))
	case samePlace(dir, filepath.Join(data, "backups")):
		return fmt.Errorf("в %s сервер хранит свои копии — для целой копии возьмите отдельную папку", filepath.Join(data, "backups"))
	}
	days, err := backupDays()
	if err != nil {
		return err
	}
	d, err := openDB(dbPath, out)
	if err != nil {
		return err
	}
	defer d.Close()
	b, err := d.Backup(dir, days)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Копия базы: %s\n", filepath.Join(dir, b.Name))
	added, total, err := copyContents(filepath.Join(filepath.Dir(dbPath), "files"), filepath.Join(dir, "files"), dir)
	if err != nil {
		return fmt.Errorf("вложения скопированы не все: %w", err)
	}
	fmt.Fprintf(out, "Вложения: всего файлов %d, скопировано новых %d.\n", total, added)
	return nil
}

// backupDays is BACKUP_KEEP as the server reads it: days of copies to keep.
func backupDays() (int, error) {
	v := os.Getenv("BACKUP_KEEP")
	if v == "" {
		return 14, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("BACKUP_KEEP=%q: нужно число дней, за которые хранить копии, или 0 — хранить все", v)
	}
	return n, nil
}

// copyContents copies the attachments' contents from src to dst, past the
// ones dst has already: a content's name is its hash, so a file of that
// name and size is the same file. Each is written whole under a temporary
// name in tmpDir first, where the next copy clears what a crash left
// (db.Backup). A content the server deletes meanwhile is passed over.
func copyContents(src, dst, tmpDir string) (added, total int, err error) {
	// files/ may be a link to a bigger disk; WalkDir does not follow a link
	// at its root, but a root ending in a separator is followed (on Linux by
	// path rules, on Windows for a junction too)
	root := filepath.Clean(src) + string(filepath.Separator)
	err = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			if path == root {
				return filepath.SkipDir // no attachments yet
			}
			return nil // deleted meanwhile
		}
		if err != nil || e.IsDir() || strings.HasPrefix(e.Name(), "upload-") { // an upload under way
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil // deleted meanwhile
		}
		if err != nil {
			return err
		}
		total++
		if have, err := os.Stat(target); err == nil && have.Size() == info.Size() {
			return nil
		}
		if err := db.MakeDir(filepath.Dir(target)); err != nil {
			return err
		}
		switch err := copyFile(path, target, tmpDir); {
		case errors.Is(err, errSourceGone):
			total--
			return nil
		case err != nil:
			return err
		}
		added++
		return nil
	})
	return added, total, err
}

// errSourceGone says the file to copy was deleted before it could be read.
var errSourceGone = errors.New("the source is gone")

// within says whether path is dir or inside it. Folders are told apart as
// the system sees them (os.SameFile), not by how they are spelt: the same
// folder may be reached through a link or a junction, or spelt with a short
// name (C:\Users\RUNNER~1) or through /var for /private/var on macOS. Of
// what is not made yet, the nearest folder above it that exists is compared,
// and the rest by name.
func within(path, dir string) bool {
	base, below := existingPart(dir)
	p, rest := absolute(path), ""
	for {
		if fi, err := os.Stat(p); err == nil && base != nil && os.SameFile(fi, base) {
			return under(rest, below)
		}
		up := filepath.Dir(p)
		if up == p {
			break
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = up
	}
	// nothing of dir exists, not even its disk: only the names are left
	return base == nil && under(absolute(path), absolute(dir))
}

func samePlace(a, b string) bool { return within(a, b) && within(b, a) }

// existingPart splits path into the nearest folder that exists on the way
// to it, and the rest below that folder.
func existingPart(path string) (os.FileInfo, string) {
	p, below := absolute(path), ""
	for {
		if fi, err := os.Stat(p); err == nil {
			return fi, below
		}
		up := filepath.Dir(p)
		if up == p {
			return nil, ""
		}
		below = filepath.Join(filepath.Base(p), below)
		p = up
	}
}

// under compares by name only: path is dir or below it.
func under(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

func copyFile(src, dst, tmpDir string) error {
	in, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return errSourceGone
	}
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(tmpDir, ".copy-*.tmp") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // nothing to remove once it has been moved into place
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// readPassword asks for a new password: twice and unseen in a console,
// otherwise as the first line of the input.
func readPassword(in io.Reader, out io.Writer) (string, error) {
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(out, "Пароль: ")
		first, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		fmt.Fprint(out, "Ещё раз: ")
		second, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		if string(first) != string(second) {
			return "", errors.New("пароли не совпали")
		}
		// in the Windows console Backspace takes off one byte, which is half
		// a Cyrillic letter
		if !utf8.Valid(first) || bytes.ContainsRune(first, utf8.RuneError) {
			return "", errors.New("пароль получился битым — так бывает, если стереть русскую букву Backspace'ом в консоли Windows. Введите его заново, не исправляя")
		}
		return string(first), nil
	}
	// piped in — or typed where the program cannot tell a console (Git Bash
	// runs programs so), and then it shows as typed
	hint := ""
	if runtime.GOOS == "windows" {
		hint = " В Git Bash запустите команду через winpty, чтобы пароль спрашивался скрыто."
	}
	fmt.Fprintf(out, "Пароль (ввод не из консоли: одной строкой, он виден на экране).%s\n", hint)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	// PowerShell puts a byte order mark before text it pipes — two, at times
	line = strings.TrimLeft(line, "\uFEFF")
	if !utf8.ValidString(line) || strings.ContainsRune(line, utf8.RuneError) {
		return "", errors.New("пароль пришёл искажённым: введите его в консоли, а не через конвейер")
	}
	// and Windows PowerShell 5.1 sends letters it has no code for as "?":
	// a password that came so is not the one typed, and nothing tells
	if runtime.GOOS == "windows" && strings.Contains(line, "?") {
		return "", errors.New("в пароле есть «?»: так Windows PowerShell 5.1 передаёт через конвейер буквы, которых не знает (кириллицу). Введите пароль в консоли")
	}
	return line, nil
}

func newHash(name string, in io.Reader, out io.Writer) (string, error) {
	password, err := readPassword(in, out)
	if err != nil {
		return "", err
	}
	if problem := web.PasswordProblem(password, name); problem != "" {
		return "", errors.New(problem)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(hash), err
}

func addUser(dbPath, name string, admin bool, in io.Reader, out io.Writer) error {
	if !web.ValidUsername(name) {
		return errors.New("имя: 3–32 символа, только латинские буквы, цифры и _ . -")
	}
	d, err := openDB(dbPath, out)
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.UserByName(name); err == nil {
		return fmt.Errorf("пользователь %s уже есть; новый пароль ему — %s passwd %s", name, self(), name)
	}
	if n, err := d.CountAdmins(); err == nil && n == 0 && !admin {
		return fmt.Errorf("в базе ещё нет админа, а без него на сайте некому управлять: первым создайте админа — %s adduser -admin ИМЯ", self())
	}
	hash, err := newHash(name, in, out)
	if err != nil {
		return err
	}
	role, what := "translator", "переводчик"
	if admin {
		role, what = "admin", "админ"
	}
	if _, err := d.CreateUser(name, hash, role); err != nil {
		return err
	}
	fmt.Fprintf(out, "Создан пользователь %s (%s). Войти можно на сайте.\n", name, what)
	return nil
}

func setPassword(dbPath, name string, in io.Reader, out io.Writer) error {
	d, err := openDB(dbPath, out)
	if err != nil {
		return err
	}
	defer d.Close()
	u, err := d.UserByName(name)
	if err != nil {
		return fmt.Errorf("пользователя %s нет", name)
	}
	hash, err := newHash(u.Username, in, out)
	if err != nil {
		return err
	}
	if err := d.SetPassword(u.ID, hash); err != nil {
		return err
	}
	// whoever had the old password, or a session, is out; and no browser is
	// known to the account any more (the mark is made from the hash)
	if err := d.EndOtherSessions(u.ID, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, "Пароль пользователя %s изменён, его входы завершены.\n", u.Username)
	return nil
}

// totpOff takes codes from an app away from an account: its phone is lost,
// and so are its recovery codes. Its sessions end; an admin of a server
// over HTTPS turns codes on again at the next login.
func totpOff(dbPath, name string, out io.Writer) error {
	d, err := openDB(dbPath, out)
	if err != nil {
		return err
	}
	defer d.Close()
	u, err := d.UserByName(name)
	if err != nil {
		return fmt.Errorf("пользователя %s нет", name)
	}
	had, err := d.ClearTOTP(u.ID)
	if err != nil {
		return err
	}
	if !had {
		fmt.Fprintf(out, "У пользователя %s вход с кодом и так выключен.\n", u.Username)
		return nil
	}
	if err := d.EndOtherSessions(u.ID, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, "Вход с кодом для %s выключен, коды восстановления больше не действуют, его входы завершены.\n", u.Username)
	if u.Role == "admin" {
		fmt.Fprintln(out, "Админу на сервере с HTTPS при следующем входе придётся включить его снова — с новым телефоном.")
	}
	return nil
}

// adminCommand is the command that makes an admin for the server that runs
// now: this very program, by its full path, and its database — on Windows
// for PowerShell and for cmd.exe, one a line. A service with a user of its
// own gets it as that user: run as root, the command could leave a file in
// the data the server cannot read.
func adminCommand(dbPath string) string {
	exe, err := os.Executable()
	if err != nil {
		exe = "locale"
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}
	if runtime.GOOS == "windows" {
		// a Windows path has no double quotes: they are what cmd.exe needs
		return fmt.Sprintf("PowerShell: $env:DB = %s; & %s adduser -admin NAME\n\tcmd.exe:    set \"DB=%s\" && \"%s\" adduser -admin NAME",
			psQuote(abs), psQuote(exe), abs, exe)
	}
	if name := serviceUser(); name != "" {
		// env, not sudo's own VAR=value: sudo lets that through only where
		// its rules allow
		return fmt.Sprintf("sudo -u %s env DB=%s %s adduser -admin NAME", shQuote(name), shQuote(abs), shQuote(exe))
	}
	return fmt.Sprintf("DB=%s %s adduser -admin NAME", shQuote(abs), shQuote(exe))
}

// serviceUser is the user locale runs as when systemd started it as a
// system service under a user other than root (User=, deploy/linux), or
// "". A service is told by its stderr being the journal: the variables
// systemd sets for one leak into the terminals of a desktop. A user's own
// service (MANAGERPID) is not one — whoever runs the command is its user
// anyway. A user without a name — systemd's DynamicUser= — is given by
// number, as sudo takes it.
var serviceUser = func() string {
	if !stderrIsJournal() || os.Getenv("MANAGERPID") != "" || os.Geteuid() <= 0 {
		return ""
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "#" + strconv.Itoa(os.Geteuid())
}

// shQuote and psQuote put a path in quotes for a POSIX shell and for
// PowerShell, when it needs them.
func shQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// PowerShell takes the typographic single quotes for quotes too.
var psQuotes = strings.NewReplacer("'", "''", "\u2018", "\u2018\u2018", "\u2019", "\u2019\u2019", "\u201A", "\u201A\u201A", "\u201B", "\u201B\u201B")

func psQuote(s string) string { return "'" + psQuotes.Replace(s) + "'" }
