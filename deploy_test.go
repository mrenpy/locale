package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The files in deploy/linux are what an admin copies onto a server (README,
// «Сервер на Linux»). What they set must be what locale reads, they must
// agree with each other, and README must show them as they are. That they
// work on a real system is checked by the Linux examples workflow
// (.github/workflows/examples.yml).

func example(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("deploy", "linux", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// settings is what a unit, an environment or a fail2ban file sets, key by
// key; comments and section names are left out, and a key set twice keeps
// both values.
func settings(t *testing.T, name string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, line := range strings.Split(example(t, name), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' || line[0] == '[' {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s: not a setting: %q", name, line)
		}
		key = strings.TrimSpace(key)
		out[key] = append(out[key], strings.TrimSpace(value))
	}
	return out
}

// one is the only value of key in set.
func one(t *testing.T, set map[string][]string, key string) string {
	t.Helper()
	if len(set[key]) != 1 {
		t.Fatalf("%s: %q, want one value", key, set[key])
	}
	return set[key][0]
}

// uncommented is text without its comment lines and blank lines.
func uncommented(text string) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(line); s != "" && s[0] != '#' {
			out = append(out, strings.TrimRight(line, " \t\r"))
		}
	}
	return strings.Join(out, "\n")
}

// Every setting locale.env names — set, or left for the admin to turn on —
// is one locale reads, and README says what it does.
func TestLinuxExamplesNameRealSettings(t *testing.T) {
	var code strings.Builder
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (d.Name() == ".git" || d.Name() == "data"):
			return filepath.SkipDir
		case !d.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go"):
			b, err := os.ReadFile(path)
			code.Write(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`(?m)^#?([A-Z][A-Z0-9_]*)=`).FindAllStringSubmatch(example(t, "locale.env"), -1)
	if len(names) < 10 {
		t.Fatalf("locale.env names %d settings", len(names))
	}
	for _, m := range names {
		if !strings.Contains(code.String(), `"`+m[1]+`"`) {
			t.Errorf("locale.env names %s, which locale does not read", m[1])
		}
		if !strings.Contains(string(readme), "`"+m[1]+"`") {
			t.Errorf("README does not say what %s is", m[1])
		}
	}
}

// The service and the nightly copy run one program, as one user, with the
// same settings; the database lies in the folder the service is given, and
// the copy goes to a folder of its own that it may write. The jail reads
// the service's journal with the filter beside it, and README installs it
// all where the files say.
func TestLinuxExamplesAgree(t *testing.T) {
	service, backup, env := settings(t, "locale.service"), settings(t, "locale-backup.service"), settings(t, "locale.env")
	exe, user := one(t, service, "ExecStart"), one(t, service, "User")
	envFile, db := one(t, service, "EnvironmentFile"), one(t, env, "DB")
	state := "/var/lib/" + one(t, service, "StateDirectory")
	if db != state+"/locale.db" || one(t, service, "WorkingDirectory") != state {
		t.Errorf("the database %s and the working folder %s, outside the service's folder %s", db, one(t, service, "WorkingDirectory"), state)
	}
	if one(t, backup, "User") != user || one(t, backup, "EnvironmentFile") != envFile {
		t.Errorf("the copy runs as %s with %s; the service as %s with %s", one(t, backup, "User"), one(t, backup, "EnvironmentFile"), user, envFile)
	}
	var folders []string
	for _, dir := range strings.Fields(one(t, backup, "StateDirectory")) {
		folders = append(folders, "/var/lib/"+dir)
	}
	run := strings.Fields(one(t, backup, "ExecStart"))
	// the copy opens the server's database, which may write to it, and
	// writes its own folder, which is not the server's
	if !slices.Contains(folders, state) || len(run) != 3 || run[0] != exe || run[1] != "backup" || !slices.Contains(folders, run[2]) || run[2] == state {
		t.Errorf("the copy runs %q with the folders %q", run, folders)
	}
	if _, err := os.Stat(filepath.Join("deploy", "linux", "locale-backup.timer")); err != nil {
		t.Errorf("no timer named after the copy: %v", err)
	}
	// what carries the copy off runs as root ("+"), and with root's HOME: in
	// locale's own folder, its settings could be forged by locale
	if env := strings.Fields(one(t, backup, "Environment")); !slices.Contains(env, "HOME=/root") {
		t.Errorf("the copy's environment: %q", env)
	}

	jail := settings(t, "fail2ban/jail.d/locale.local")
	if one(t, jail, "journalmatch") != "_SYSTEMD_UNIT=locale.service" || one(t, jail, "backend") != "systemd" {
		t.Errorf("the jail reads %s from %s", one(t, jail, "journalmatch"), one(t, jail, "backend"))
	}
	// Caddy answers over HTTP/3 too: a ban of TCP alone leaves UDP 443 open
	if one(t, jail, "protocol") != "tcp,udp" || one(t, jail, "port") != "80,443" {
		t.Errorf("the jail closes %s of %s", one(t, jail, "protocol"), one(t, jail, "port"))
	}
	if filter := one(t, jail, "filter"); !strings.Contains(example(t, "fail2ban/filter.d/"+filter+".conf"), "failregex") {
		t.Errorf("the jail's filter %s has no failregex", filter)
	}

	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, said := range []string{
		"useradd --system --home-dir " + state + " --shell /usr/sbin/nologin " + user,
		"install -D -m 755 locale " + exe,
		"install -D -m 600 deploy/linux/locale.env " + envFile,
		"sudo -u " + user + " env DB=" + db + " " + exe + " adduser -admin",
		run[2],
		"/etc/systemd/system/",
		"/etc/fail2ban/filter.d/",
		"/etc/fail2ban/jail.d/",
		"/etc/caddy/Caddyfile",
	} {
		if !strings.Contains(string(readme), said) {
			t.Errorf("README does not say %q", said)
		}
	}
}

// What README shows of the examples is what the files hold, comments
// aside: the fail2ban filter and the Caddyfile.
func TestReadmeShowsTheExamples(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	for _, m := range regexp.MustCompile("(?s)```[a-z]*\n(.*?)```").FindAllStringSubmatch(string(readme), -1) {
		blocks = append(blocks, uncommented(m[1]))
	}
	for _, name := range []string{"fail2ban/filter.d/locale.conf", "Caddyfile"} {
		if want := uncommented(example(t, name)); !slices.Contains(blocks, want) {
			t.Errorf("README does not show %s as deploy/linux has it:\n%s", name, want)
		}
	}
}
