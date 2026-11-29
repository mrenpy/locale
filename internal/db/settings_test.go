package db

import "testing"

func TestSettings(t *testing.T) {
	d := open(t)
	get := func() string {
		t.Helper()
		v, err := d.Setting(SettingModelRules)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := get(); v != "" {
		t.Errorf("a setting nobody set: %q", v)
	}
	for _, want := range []string{"Без длинного тире.", "Без длинного тире.\nКавычки прямые.", ""} {
		if err := d.SetSetting(SettingModelRules, want); err != nil {
			t.Fatal(err)
		}
		if v := get(); v != want {
			t.Errorf("setting: %q, want %q", v, want)
		}
	}
	// an emptied setting leaves no row behind, and the others are not its business
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM meta WHERE key = ?`, SettingModelRules).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows of an emptied setting: %d (%v)", n, err)
	}
	if err := d.SetSetting("other", "1"); err != nil {
		t.Fatal(err)
	}
	if v, _ := d.Setting("other"); v != "1" || get() != "" {
		t.Errorf("another setting: %q", v)
	}
}
