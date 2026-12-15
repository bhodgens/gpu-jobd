package scheduler

// shellquote.go fixes production incident job 326: the launch command was
// built with strings.Join(j.Command, " "), which silently corrupts argv
// whose elements carry spaces or shell metacharacters. The canonical
// `["bash", "-lc", "echo hello world"]` joined to
//
//	bash -lc echo hello world
//
// and the remote shell re-parsed it as `bash -lc echo` with positional
// args — the multi-word script truncated to its first word, exiting 0 and
// reporting success without ever running the intended script (fake exit
// 0, no error anywhere in the chain).
//
// shellJoin rebuilds a single POSIX command line from the argv vector by
// quoting every element that is not made of shell-safe characters, so the
// remote shell re-parses EXACTLY the submitted argv. Tokens are emitted
// bare when they contain only [A-Za-z0-9_@%+=:,./-] (readable for simple
// commands like `sleep 60`); everything else is wrapped in single quotes
// with embedded ' escaped as '\''.

import "strings"

// shellSafeWord reports whether s is non-empty and needs no quoting.
func shellSafeWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			strings.IndexByte("_@%+=:,./-", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// shellQuote renders one argv element as a POSIX shell word.
func shellQuote(s string) string {
	if shellSafeWord(s) {
		return s
	}
	// Single-quoted form: ' is not special inside single quotes, so the
	// standard close-quote/escaped-quote/reopen-quote dance is: '\''.
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellJoin composes an argv vector into a POSIX command line whose remote
// re-parse reproduces the vector exactly (incident job 326 fix).
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}
