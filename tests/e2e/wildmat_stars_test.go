package e2e

// lib/wildmat.c DoMatch() called itself for each '*' of the pattern, one
// level deeper for each character of the text the stars took, so a long
// pattern of "*?" pairs against a long text used up the stack: XPAT with a
// 441,000-byte Subject and 439,000 "*?" pairs ended the reader process and
// with it every client it served.  DoMatch() now keeps the one active star
// in two pointers instead.
//
//   - TestWildmatDeepStars runs the matcher of lib/wildmat.c in a thread with
//     a 1 MiB stack against a 1,000,000-byte text;
//   - TestWildmatResults checks it against a table of patterns and texts
//     whose results the recursive matcher gave;
//   - TestReaderXPatDeepStars is the XPAT case over the wire.
//
// The first two need the source tree, as TestWildmatUnterminatedClass
// (wildmat_unit_test.go) does, and a C compiler: without one they fail,
// unless E2E_NO_CC=1 says the host has none on purpose, which skips them
// (shimCC).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// wildmatBuild compiles the matcher of lib/wildmat.c with the C driver tail
// and the compiler flags, and returns the program's path.  Without a C
// compiler the test fails, unless E2E_NO_CC=1 (shimCC); a compile error
// fails it too.
func wildmatBuild(t *testing.T, tail string, flags ...string) string {
	t.Helper()
	cc := shimCC(t)
	prog := "#include <stdio.h>\n#include <stdlib.h>\n#include <string.h>\n" +
		"#define Prototype\n" + wildmatMatcher(t) + tail
	dir := t.TempDir()
	csrc := filepath.Join(dir, "wm.c")
	if err := os.WriteFile(csrc, []byte(prog), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "wm")
	args := append(append([]string{"-std=gnu99"}, flags...), "-o", bin, csrc)
	if out, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", cc, strings.Join(args, " "), err, out)
	}
	return bin
}

// TestWildmatDeepStars: patterns of up to 1,000,001 stars against a text of
// 1,000,000 x's, each matched in a thread with a 1 MiB stack, give the right
// result.  The recursive matcher needed a stack frame for each character the
// stars took, several megabytes here, and the driver died.
func TestWildmatDeepStars(t *testing.T) {
	bin := wildmatBuild(t, wildmatDeepTail, "-O2", "-pthread")
	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("wildmat driver failed (a crash is the stack used up): %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "cases=5 fails=0") {
		t.Fatalf("wildmat driver output %q, want cases=5 fails=0", out)
	}
	t.Logf("%s", out)
}

const wildmatDeepTail = `
#include <pthread.h>

#define DEEP_N	1000000		/* characters of the text, all 'x' */

/* The pattern is unit reps times, then end. */
struct deep_case {
    const char *name;
    const char *unit;
    size_t reps;
    const char *end;
    int want;
    char *pat;
    int got;
};

static char *deep_text;

static void *
deep_run(void *arg)
{
    struct deep_case *c = arg;

    c->got = wildmat(deep_text, c->pat);
    return(NULL);
}

int
main(void)
{
    static struct deep_case cases[] = {
	{ "*? pairs, 1000 fewer than the characters", "*?", DEEP_N - 1000, "", 1 },
	{ "the same, then a y", "*?", DEEP_N - 1000, "y", 0 },
	{ "*? pairs, one more than the characters", "*?", DEEP_N + 1, "", 0 },
	{ "*x pairs, as many as the characters", "*x", DEEP_N, "", 1 },
	{ "*[x] for each character, then *", "*[x]", DEEP_N, "*", 1 },
    };
    const size_t nc = sizeof(cases) / sizeof(cases[0]);
    size_t i, j, fails = 0;
    pthread_attr_t attr;
    pthread_t th;

    if ((deep_text = malloc(DEEP_N + 1)) == NULL)
	return(2);
    memset(deep_text, 'x', DEEP_N);
    deep_text[DEEP_N] = 0;
    if (pthread_attr_init(&attr) != 0 ||
	pthread_attr_setstacksize(&attr, 1024 * 1024) != 0) {
	printf("cannot set a 1 MiB thread stack\n");
	return(2);
    }
    for (i = 0; i < nc; i++) {
	struct deep_case *c = &cases[i];
	size_t ul = strlen(c->unit), el = strlen(c->end);
	char *q;

	if ((q = c->pat = malloc(ul * c->reps + el + 1)) == NULL)
	    return(2);
	for (j = 0; j < c->reps; j++, q += ul)
	    memcpy(q, c->unit, ul);
	memcpy(q, c->end, el + 1);
	if (pthread_create(&th, &attr, deep_run, c) != 0 ||
	    pthread_join(th, NULL) != 0) {
	    printf("cannot run the matcher in a thread\n");
	    return(2);
	}
	printf("%s: got=%d want=%d\n", c->name, c->got, c->want);
	if (c->got != c->want)
	    fails++;
	free(c->pat);
    }
    printf("cases=%zu fails=%zu\n", nc, fails);
    return(fails ? 1 : 0);
}
`

// wildmatTexts are the texts of TestWildmatResults: each row of
// wildmatTable has one result for each, in this order.
var wildmatTexts = []string{
	"", "a", "b", "c", "d", "A", "ab", "abc", "abbc", "aXc", "ac", "a*c",
	"*", "?", "[", "]", "\\", "-", "^", "!", "0", "5", "a5", "5a",
	"comp.lang.c", "comp", "e2e.test", "x.y", "xyz", "xaybzc", "xz",
	"\xe9", "caf\xe9",
}

// wildmatTable is a pattern and its results against wildmatTexts ('1' is
// a match), as the recursive matcher of main (lib/wildmat.c before it kept
// the star in two pointers) gave them with gcc on x86-64.  The bytes from
// 0xe0 give the same results with a signed or an unsigned char.  The last
// patterns are malformed: an unterminated class or a backslash at the end
// matches nothing.
var wildmatTable = []struct{ pat, row string }{
	{"", "100000000000000000000000000000000"},
	{"*", "111111111111111111111111111111111"},
	{"**", "111111111111111111111111111111111"},
	{"?", "011111000000111111111100000000010"},
	{"??", "000000100010000000000011000000100"},
	{"a", "010000000000000000000000000000000"},
	{"abc", "000000010000000000000000000000000"},
	{"a*", "010000111111000000000010000000000"},
	{"*a", "010000000000000000000001000000000"},
	{"*a*", "010000111111000000000011100001001"},
	{"a*c", "000000011111000000000000000000000"},
	{"a?c", "000000010101000000000000000000000"},
	{"a*b*c", "000000011000000000000000000000000"},
	{"*?", "011111111111111111111111111111111"},
	{"?*", "011111111111111111111111111111111"},
	{"*?*", "011111111111111111111111111111111"},
	{"*??*", "000000111111000000000011111111101"},
	{"a**c", "000000011111000000000000000000000"},
	{"*c", "000100011111000000000000100001000"},
	{"***c", "000100011111000000000000100001000"},
	{"\\*", "000000000000100000000000000000000"},
	{"\\?", "000000000000010000000000000000000"},
	{"\\[", "000000000000001000000000000000000"},
	{"\\\\", "000000000000000010000000000000000"},
	{"a\\*c", "000000000001000000000000000000000"},
	{"\\a\\b\\c", "000000010000000000000000000000000"},
	{"*\\*", "000000000000100000000000000000000"},
	{"[abc]", "011100000000000000000000000000000"},
	{"[a-c]", "011100000000000000000000000000000"},
	{"[^a-c]", "000011000000111111111100000000010"},
	{"[a-c]*", "011100111111000000000010110000001"},
	{"*[a-c]", "011100111111000000000001100001000"},
	{"[]]", "000000000000000100000000000000000"},
	{"[]a]", "010000000000000100000000000000000"},
	{"[^]]", "011111000000111011111100000000010"},
	{"[^]a]", "001111000000111011111100000000010"},
	{"[-a]", "010000000000000001000000000000000"},
	{"[a-]", "010000000000000001000000000000000"},
	{"[^-]", "011111000000111110111100000000010"},
	{"[a-c-e]", "011110000000000000000000000000000"},
	{"[!a]", "010000000000000000010000000000000"},
	{"[^!]", "011111000000111111101100000000010"},
	{"[*?]", "000000000000110000000000000000000"},
	{"[\\]", "000000000000000010000000000000000"},
	{"[\\]]", "000000000000000000000000000000000"},
	{"[0-9]*", "000000000000000000001101000000000"},
	{"*[0-9]", "000000000000000000001110000000000"},
	{"*[0-9]*", "000000000000000000001111001000000"},
	{"[a-z][a-z]", "000000100010000000000000000000100"},
	{"[z-a]", "000000000000000000000000000000000"},
	{"[a-a]", "010000000000000000000000000000000"},
	{"[^a-z]*", "000001000000111111111101000000010"},
	{"comp.*", "000000000000000000000000100000000"},
	{"comp.lang.*", "000000000000000000000000100000000"},
	{"*.test", "000000000000000000000000001000000"},
	{"e2e.*", "000000000000000000000000001000000"},
	{"*.*", "000000000000000000000000101100000"},
	{"?.?", "000000000000000000000000000100000"},
	{"x*y*z", "000000000000000000000000000010000"},
	{"*x*y*z*", "000000000000000000000000000011000"},
	{"*x?z", "000000000000000000000000000010000"},
	{"[\xe0-\xff]", "000000000000000000000000000000010"},
	{"[^\xe0-\xff]", "011111000000111111111100000000000"},
	{"*\xe9*", "000000000000000000000000000000011"},
	{"a[", "000000000000000000000000000000000"},
	{"a\\", "000000000000000000000000000000000"},
	{"*\\", "000000000000000000000000000000000"},
	{"[^", "000000000000000000000000000000000"},
	{"[]", "000000000000000000000000000000000"},
	{"*[a-", "000000000000000000000000000000000"},
}

// cString returns s as a C string literal, each byte that is not a letter or
// a digit as a three-digit octal escape.
func cString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "\\%03o", c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// TestWildmatResults: every pattern of wildmatTable against every text of
// wildmatTexts gives the result of the table: classes, negation, ranges,
// escapes, stars at either end or both, empty pattern and text.
func TestWildmatResults(t *testing.T) {
	var b strings.Builder
	b.WriteString("\nstatic const char *pats[] = {\n")
	for _, c := range wildmatTable {
		fmt.Fprintf(&b, "    %s,\n", cString(c.pat))
	}
	b.WriteString("};\nstatic const char *texts[] = {\n")
	for _, s := range wildmatTexts {
		fmt.Fprintf(&b, "    %s,\n", cString(s))
	}
	b.WriteString("};\n" + wildmatResultsMain)
	bin := wildmatBuild(t, b.String(), "-O1", "-g")
	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("wildmat driver failed: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(wildmatTable) {
		t.Fatalf("wildmat driver gave %d rows, want %d:\n%s", len(lines), len(wildmatTable), out)
	}
	rows := make([]string, len(lines))
	bad := false
	for i, c := range wildmatTable {
		row, ok := strings.CutPrefix(lines[i], fmt.Sprintf("row %d ", i))
		if !ok || len(row) != len(wildmatTexts) {
			t.Fatalf("wildmat driver row %d: %q", i, lines[i])
		}
		rows[i] = row
		if row == c.row {
			continue
		}
		bad = true
		for j := range wildmatTexts {
			if j >= len(c.row) || row[j] != c.row[j] {
				want := "?"
				if j < len(c.row) {
					want = c.row[j : j+1]
				}
				t.Errorf("wildmat(%q, %q) = %c, want %s", wildmatTexts[j], c.pat, row[j], want)
			}
		}
	}
	if bad {
		var g strings.Builder
		for i, c := range wildmatTable {
			fmt.Fprintf(&g, "\t{%q, %q},\n", c.pat, rows[i])
		}
		t.Logf("the results as a table:\n%s", g.String())
	}
}

const wildmatResultsMain = `
int
main(void)
{
    size_t i, j;

    for (i = 0; i < sizeof(pats) / sizeof(pats[0]); i++) {
	printf("row %zu ", i);
	for (j = 0; j < sizeof(texts) / sizeof(texts[0]); j++) {
	    char *pat = strdup(pats[i]);
	    char *txt = strdup(texts[j]);

	    putchar(wildmat(txt, pat) ? '1' : '0');
	    free(pat);
	    free(txt);
	}
	putchar('\n');
    }
    return(0);
}
`

// TestReaderXPatDeepStars: XPAT Subject with 439,000 "*?" pairs against a
// Subject of 441,079 bytes (an "s" and 489 folded lines of 899 x's, as the
// matcher sees it) gets 221 and the article, and with a "y" after the pairs
// 221 and nothing; the connection goes on (DATE 111).  The recursive matcher
// used up the reader process's stack: no reply, the process ended.  The
// pattern is longer than readerxpatmaxlen's default (497), so the site sets
// readerxpatmaxlen 0 (no limit); on main dreaderd does not start with that
// option, which it does not know.
func TestReaderXPatDeepStars(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool,
		Config: map[string]string{"readerxpatmaxlen": "0"}})
	id := msgID(t)
	const folds, pairs = 489, 439000
	fold := strings.Repeat("x", 899)
	var art []string
	for _, l := range newArticle(id, "e2e.test", "s", "deep stars body") {
		art = append(art, l)
		if l == "Subject: s" {
			for i := 0; i < folds; i++ {
				art = append(art, "\t"+fold)
			}
		}
	}
	feedReader(t, s, st, "e2e.test", art)

	r := s.Reader(t)
	r.MaxLine = -1
	testkit.WaitFor(t, 10*time.Second, "the article in GROUP e2e.test", func() bool {
		_, line := r.Cmd("GROUP e2e.test")
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] != "0"
	})

	// XPAT shows each line end of the folded Subject as one space.
	subject := "s" + strings.Repeat(" "+fold, folds)
	pat := strings.Repeat("*?", pairs)
	for _, c := range []struct {
		name, pat string
		want      []string
	}{
		{"pairs", pat, []string{"1 " + subject}},
		{"pairs and y", pat + "y", nil},
	} {
		start := time.Now()
		code, line, err := r.TryCmd("XPAT Subject 1-1 %s", c.pat)
		if err != nil {
			t.Fatalf("XPAT %s (%d bytes): no reply, the reader process ended? %v (line %.200q)", c.name, len(c.pat), err, line)
		}
		if code != 221 {
			t.Fatalf("XPAT %s: got %d %.200q, want 221", c.name, code, line)
		}
		got, err := r.TryReadDotLines()
		if err != nil {
			t.Fatalf("XPAT %s: reading the list: %v", c.name, err)
		}
		t.Logf("XPAT %s: %d line(s) in %v", c.name, len(got), time.Since(start).Round(time.Millisecond))
		if len(got) != len(c.want) {
			t.Fatalf("XPAT %s: got %d line(s), want %d", c.name, len(got), len(c.want))
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("XPAT %s: line %d is %d bytes %.80q..., want %d bytes %.80q...",
					c.name, i, len(got[i]), got[i], len(c.want[i]), c.want[i])
			}
		}
	}
	r.ExpectCmd(111, "DATE")
	r.ExpectCmd(205, "QUIT")
}
