package scheduler

// shellquote_test.go pins the incident job 326 fix: argv elements are
// POSIX-quoted when joined so the remote shell re-parses exactly the
// submitted vector (a bare strings.Join truncated
// ["bash","-lc","echo hello world"] to `bash -lc echo ...`).

import "testing"

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"bare word stays bare", "sleep", "sleep"},
		{"digits and flags stay bare", "-lc", "-lc"},
		{"paths stay bare", "./train.sh", "./train.sh"},
		{"empty becomes quoted empty", "", "''"},
		{"spaces quoted", "echo hello world", "'echo hello world'"},
		{"metacharacters quoted", "a && b || c; d", "'a && b || c; d'"},
		{"single quote escaped", `echo it's`, `'echo it'\''s'`},
		{"lone single quote", "'", `''\'''`},
		{"dollar not expanded", "$HOME/x", "'$HOME/x'"},
		{"backtick", "a`b", "'a`b'"},
		{"safe punctuation set bare", "a_b@c=d:e,f/g.h", "a_b@c=d:e,f/g.h"},
		{"parentheses quoted", "f(x)", "'f(x)'"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellQuote(tc.in); got != tc.want {
				t.Fatalf("shellQuote(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestShellJoin(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want string
	}{
		{"simple command unchanged",
			[]string{"sleep", "60"}, "sleep 60"},
		{"bash -lc multi-word script quoted (job 326)",
			[]string{"bash", "-lc", "echo hello world"},
			"bash -lc 'echo hello world'"},
		{"script with inner single quotes escaped",
			[]string{"bash", "-lc", "echo 'hi there'"},
			`bash -lc 'echo '\''hi there'\'''`},
		{"pipeline inside script survives intact",
			[]string{"bash", "-lc", "make -j8 2>&1 | tee log"},
			"bash -lc 'make -j8 2>&1 | tee log'"},
		{"empty argv joins to empty", []string{}, ""},
		{"empty element quoted empty",
			[]string{"touch", ""}, "touch ''"},
		{"glob not expanded",
			[]string{"ls", "*.txt"}, "ls '*.txt'"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellJoin(tc.argv); got != tc.want {
				t.Fatalf("shellJoin(%v) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}
