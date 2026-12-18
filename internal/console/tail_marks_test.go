package console

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestTailSkipsMarksOrphanedByTheCut(t *testing.T) {
	for _, c := range []struct {
		name, in string
		max      int
		want     string
	}{
		{"mark chain after the cut", "xyz\u0301\u0302abc", 7, "abc\n"},
		{"spacing mark", "xyz\u0903abc", 6, "abc\n"},
		{"enclosing mark", "xyz\u20ddabc", 6, "abc\n"},
		{"cut keeps the base", "xy\u0301abc", 6, "y\u0301abc\n"},
		{"line start is not a cut", "ab\n\u0301c", 3, "\u0301c\n"},
		{"escape is not a mark", "xyz\\\\abc", 5, "\\\\abc\n"},
	} {
		if got := Tail(c.in, 10, c.max); got != c.want {
			t.Errorf("%s: Tail(%q, %d) = %q, want %q", c.name, c.in, c.max, got, c.want)
		}
	}
}

// Every cut of a line with marks: unless the cut is at a line start, the
// result never starts with a mark.
func TestTailNeverStartsOnAnOrphanedMark(t *testing.T) {
	line := "ab\u0301\u0302c\u0903d\u20dde\tf\u0301\xffg\u0301"
	line = Sanitize(line)
	for m := 0; m < len(line); m++ {
		got := Tail(line, 1, m)
		if got == "" || !utf8.ValidString(got) {
			t.Fatalf("max %d: bad result %q", m, got)
		}
		r, _ := utf8.DecodeRuneInString(got)
		if strings.HasPrefix(line, strings.TrimSuffix(got, "\n")) {
			continue // not a cut
		}
		if unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
			t.Errorf("max %d: %q starts with the mark %U", m, got, r)
		}
	}
}
