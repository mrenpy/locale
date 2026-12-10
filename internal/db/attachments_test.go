package db

import (
	"database/sql"
	"errors"
	"testing"
)

func TestAttachments(t *testing.T) {
	d := open(t)
	game, _ := d.CreateProject("Game")
	other, _ := d.CreateProject("Other")
	ann, _ := d.CreateUser("ann", "x", "admin")
	put := func(project int64, lang, path, hash string, size int64) string {
		t.Helper()
		replaced, err := d.PutAttachment(project, lang, path, hash, size, ann)
		if err != nil {
			t.Fatal(err)
		}
		return replaced
	}

	// a project's own files and a language's; the same content in two places
	for _, f := range []struct {
		lang, path, hash string
		size             int64
	}{
		{"russian", "zz_hook.rpy", "h-hook", 300},
		{"", "zz_language.rpy", "h-patch", 200},
		{"", "gui/flags/ru.png", "h-ru", 50},
		{"russian", "gui/flags/ru.png", "h-ru", 50},
	} {
		if old := put(game, f.lang, f.path, f.hash, f.size); old != "" {
			t.Errorf("%s: a new place replaced %q", f.path, old)
		}
	}
	put(other, "", "zz_language.rpy", "h-patch", 200)

	list, err := d.Attachments(game)
	if err != nil {
		t.Fatal(err)
	}
	// the project's first, then the language's, by path
	var got []string
	for _, a := range list {
		got = append(got, a.GamePath())
	}
	want := []string{"game/gui/flags/ru.png", "game/zz_language.rpy", "game/tl/russian/gui/flags/ru.png", "game/tl/russian/zz_hook.rpy"}
	if len(got) != len(want) {
		t.Fatalf("files: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("file %d: %s, want %s", i, got[i], want[i])
		}
	}
	if a := list[0]; a.AddedBy != "ann" || a.AddedAt == "" || a.Size != 50 || a.Hash != "h-ru" {
		t.Errorf("a file as listed: %+v", a)
	}
	if size, n, _ := d.AttachmentsSize(game); size != 600 || n != 4 {
		t.Errorf("the project's files: %d bytes in %d", size, n)
	}

	// the same place in another case of letters is the same place: Windows has it so
	if old := put(game, "", "GUI/Flags/RU.png", "h-ru2", 60); old != "h-ru" {
		t.Errorf("replacing: the place held %q", old)
	}
	if byPath, err := d.AttachmentByPath(game, "", "gui/flags/ru.png"); err != nil || byPath.Path != "GUI/Flags/RU.png" || byPath.Hash != "h-ru2" || byPath.Size != 60 {
		t.Errorf("AttachmentByPath case-insensitive: %+v, %v", byPath, err)
	}
	if _, err := d.AttachmentByPath(game, "german", "gui/flags/ru.png"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("AttachmentByPath missing language: %v", err)
	}
	list, _ = d.Attachments(game)
	if len(list) != 4 || list[0].Path != "GUI/Flags/RU.png" || list[0].Hash != "h-ru2" || list[0].Size != 60 {
		t.Errorf("after replacing: %+v", list)
	}
	// the old content is still the language's file; the patch is still the other project's
	for hash, want := range map[string]bool{"h-ru": true, "h-ru2": true, "h-patch": true, "h-none": false} {
		if used, _ := d.HashInUse(hash); used != want {
			t.Errorf("content %s in use: %v", hash, used)
		}
	}

	// a file is its project's: asked for through another, there is none
	id := list[1].ID
	if _, err := d.Attachment(other, id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a file of one project found in another: %v", err)
	}
	if _, err := d.DeleteAttachment(other, id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a file of one project deleted through another: %v", err)
	}
	gone, err := d.DeleteAttachment(game, id)
	if err != nil || gone.Path != "zz_language.rpy" || gone.Hash != "h-patch" {
		t.Fatalf("deleting: %+v, %v", gone, err)
	}
	if _, err := d.Attachment(game, id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a deleted file is still there: %v", err)
	}

	// a project takes its files along; the contents are for the caller to drop
	hashes, _ := d.AttachmentHashes(game)
	if len(hashes) != 3 {
		t.Errorf("contents of the project: %v", hashes)
	}
	if err := d.DeleteProject(game); err != nil {
		t.Fatal(err)
	}
	if list, _ := d.Attachments(game); len(list) != 0 {
		t.Errorf("files of a deleted project: %+v", list)
	}
	for hash, want := range map[string]bool{"h-ru": false, "h-hook": false, "h-patch": true} {
		if used, _ := d.HashInUse(hash); used != want {
			t.Errorf("content %s in use after the project is gone: %v", hash, used)
		}
	}
}
