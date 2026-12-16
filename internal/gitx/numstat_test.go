package gitx

import (
	"reflect"
	"testing"
)

func TestParseNumstatZ(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want []FileStat
	}{
		{"nothing changed", "", nil},
		{"a file", "3\t1\tpkg/a.go\x00", []FileStat{{Path: "pkg/a.go", Added: 3, Removed: 1}}},
		{
			"a rename names the old path and then the new one",
			"5\t0\t\x00Model/Price.php\x00Model/Amount.php\x00",
			[]FileStat{{Path: "Model/Amount.php", From: "Model/Price.php", Added: 5}},
		},
		{
			"a rename between other files",
			"1\t0\ta.txt\x000\t0\t\x00old/b.txt\x00new/b.txt\x002\t2\tc.txt\x00",
			[]FileStat{
				{Path: "a.txt", Added: 1},
				{Path: "new/b.txt", From: "old/b.txt"},
				{Path: "c.txt", Added: 2, Removed: 2},
			},
		},
		{"a binary file has no counts", "-\t-\timg/logo.png\x00", []FileStat{{Path: "img/logo.png"}}},
		{
			"names are as they are: spaces, tabs, an arrow, letters outside ASCII",
			"1\t0\tprix à l'unité.txt\x002\t0\ta => b.txt\x003\t0\twith\ttab.txt\x00",
			[]FileStat{
				{Path: "prix à l'unité.txt", Added: 1},
				{Path: "a => b.txt", Added: 2},
				{Path: "with\ttab.txt", Added: 3},
			},
		},
		{"a blank line in front of an entry is skipped", "\n4\t0\ta.txt\x00", []FileStat{{Path: "a.txt", Added: 4}}},
		{"a rename cut short is left out", "1\t0\ta.txt\x005\t0\t\x00old.txt\x00", []FileStat{{Path: "a.txt", Added: 1}}},
	}
	for _, c := range cases {
		if got := parseNumstatZ(c.out); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
