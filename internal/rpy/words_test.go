package rpy

import "testing"

// What has no words needs no translator: it is its own translation.
func TestHasWords(t *testing.T) {
	for s, want := range map[string]bool{
		"...":                     false,
		"!":                       false,
		"!!!":                     false,
		"?!":                      false,
		"[vn]":                    false,
		"[vn]!":                   false,
		"[mc]... [vn]?":           false,
		"[player.name!t]":         false,
		"{i}[name]{/i}?!":         false,
		"{w}":                     false,
		"{color=#f95252}{/color}": false,
		"100%":                    false,
		"09:00":                   false,
		"":                        false,
		"[items[0]]":              false,
		"%(money).2f":             false,
		"%(n)03d":                 false,
		"%(x)r":                   false,
		"[vn] smiles":             true,
		"{i}Hm{/i}":               true,
		"Да":                      true,
		"09:00 AM":                true,
		"[[not a variable]":       true,
		"{{b}}":                   true,
		"%%s":                     true,
	} {
		if got := HasWords(s); got != want {
			t.Errorf("HasWords(%q) = %v, want %v", s, got, want)
		}
	}
}
