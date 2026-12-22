package compress

import "strings"

// fenceRun reads a line as a Markdown code fence: its character, how many of it
// open the line, and what follows them. n is 0 when the line is no fence. A line
// like ```x``` holds a whole code span and is no fence either.
func fenceRun(line string) (char byte, n int, info string) {
	s := strings.TrimSpace(line)
	if s == "" || (s[0] != '`' && s[0] != '~') {
		return 0, 0, ""
	}
	for n < len(s) && s[n] == s[0] {
		n++
	}
	if n < 3 || (s[0] == '`' && strings.Contains(s[n:], "`")) {
		return 0, 0, ""
	}
	return s[0], n, s[n:]
}

// fenceState follows a text's code fences line by line. A fence ends at a bare
// line of the same character, at least as long as the one that opened it: a
// ```sh inside a ````md block opens nothing and closes nothing, so the code it
// introduces is still code.
type fenceState struct {
	char byte
	n    int // 0 = outside
}

// next takes the next line and reports whether it is inside a fence (the
// opening and closing lines are) and whether it closed one.
func (f *fenceState) next(line string) (inside, closed bool) {
	char, n, info := fenceRun(line)
	if f.n == 0 {
		if n == 0 {
			return false, false
		}
		f.char, f.n = char, n
		return true, false
	}
	if char == f.char && n >= f.n && info == "" {
		f.n = 0
		return true, true
	}
	return true, false
}

func (f *fenceState) open() bool { return f.n > 0 }
