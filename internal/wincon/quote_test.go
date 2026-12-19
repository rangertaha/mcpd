package wincon

import (
	"testing"
	"unicode/utf8"
)

// psLiteral reads a PowerShell single-quoted string the way PowerShell
// does: it opens and closes on any of the five single-quote characters,
// and two of them in a row stand for the second. It returns the value
// and how many bytes the literal took.
func psLiteral(s string) (string, int, bool) {
	r, n := utf8.DecodeRuneInString(s)
	if !IsPSQuote(r) {
		return "", 0, false
	}
	var out []rune
	i := n
	for i < len(s) {
		r, n := utf8.DecodeRuneInString(s[i:])
		if IsPSQuote(r) {
			r2, n2 := utf8.DecodeRuneInString(s[i+n:])
			if i+n < len(s) && IsPSQuote(r2) {
				out = append(out, r2)
				i += n + n2
				continue
			}
			return string(out), i + n, true
		}
		out = append(out, r)
		i += n
	}
	return "", 0, false
}

// The quoted form is one literal that ends where the string ends and
// reads back as the input: nothing can close it early.
func FuzzPSQuote(f *testing.F) {
	for _, s := range []string{"", "plain", "O'Brien", "x\u2019;Stop-Service W3SVC;#", "\u2018\u2019\u201a\u201b'", "''", "a\u201b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if !utf8.ValidString(s) {
			return
		}
		q := PSQuote(s)
		v, n, ok := psLiteral(q)
		if !ok || n != len(q) || v != s {
			t.Fatalf("%q quoted as %q reads back %q (ends at %d of %d, ok %v)", s, q, v, n, len(q), ok)
		}
	})
}
