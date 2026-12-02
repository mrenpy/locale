package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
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
  %-30s показать версию

Пароль спрашивается в консоли. Если ввод не из консоли, пароль — первая строка ввода.
База — та же, что у сервера: DB (по умолчанию data/locale.db от папки, где запускают).
Имя, которое начинается с «-», пишут после «--»: %s adduser -- -имя
`, p, p+" adduser [-admin] ИМЯ", p+" passwd ИМЯ", p+" --version", p)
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
	case "help", "-h", "-help", "--help":
		fmt.Fprint(out, usage())
		return true, nil
	}
	return true, fmt.Errorf("неизвестная команда %q\n\n%s", args[0], usage())
}

func openDB(dbPath string, out io.Writer) (*db.DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	abs, _ := filepath.Abs(dbPath)
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		// most likely run from another folder than the server, or without its DB
		fmt.Fprintf(out, "База: %s — её не было, создана новая.\nЕсли сервер работает с другой базой, укажите её в DB, как у сервера.\n", abs)
	} else {
		fmt.Fprintf(out, "База: %s\n", abs)
	}
	return db.Open(dbPath)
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

// adminCommand is the command that makes an admin for the server that runs
// now: this very program, by its full path, and its database — on Windows
// for PowerShell and for cmd.exe, one a line.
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
	return fmt.Sprintf("DB=%s %s adduser -admin NAME", shQuote(abs), shQuote(exe))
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
