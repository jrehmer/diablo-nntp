package e2e

// F-04: dnocem acts on NoCeM notices (clear-signed lists of Message-IDs to hide, from third
// parties, as INN's perl-nocem does). The tests make a throwaway GnuPG key in a temporary
// GNUPGHOME, export it into the site's keyring (pgp/ncmring.gpg, the default) and clear-sign the
// notices with it; nocem.ctl is the site's (the default path). They are skipped when gpg or gpgv
// is not installed, or gpg cannot make a key (GnuPG 1.x has no --quick-gen-key).

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

const (
	nocemIssuer   = "nocem@e2e.test"
	nocemStranger = "stranger@e2e.test" // a key that is not in the site's keyring
)

// nocemKeys is a temporary GnuPG home with the issuer's key and a stranger's.
type nocemKeys struct {
	home string
	gpg  string
	gpgv string
}

func nocemGpgPath() (string, error) {
	gpg, err := exec.LookPath("gpg2")
	if err != nil {
		gpg, err = exec.LookPath("gpg")
	}
	return gpg, err
}

// D-391: gpg can be version 1 even when gpg2 is installed. Only test
// which name is selected. The notice tests use the real programs.
func TestNocemGpgChoice(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	for _, name := range []string{"gpg", "gpg2"} {
		want := filepath.Join(bin, name)
		if err := os.Symlink("/bin/sh", want); err != nil {
			t.Fatal(err)
		}
		if got, err := nocemGpgPath(); err != nil || got != want {
			t.Errorf("selected %q with error %v, want %q", got, err, want)
		}
	}
}

func newNocemKeys(t *testing.T) *nocemKeys {
	t.Helper()
	gpg, err := nocemGpgPath()
	if err != nil {
		t.Skip("gpg is not installed")
	}
	gpgv := ""
	for _, name := range []string{"gpgv2", "gpgv"} {
		if p, err := exec.LookPath(name); err == nil {
			gpgv = p
			break
		}
	}
	if gpgv == "" {
		t.Skip("gpgv is not installed")
	}
	// a short path: gpg-agent's socket goes in it
	home, err := os.MkdirTemp("", "ncm")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	k := &nocemKeys{home: home, gpg: gpg, gpgv: gpgv}
	t.Cleanup(func() {
		// stop the gpg-agent this test started
		cmd := exec.Command("gpgconf", "--kill", "all")
		cmd.Env = append(os.Environ(), "GNUPGHOME="+home)
		_ = cmd.Run()
		os.RemoveAll(home)
	})
	for _, uid := range []string{"E2E NoCeM <" + nocemIssuer + ">", "E2E Stranger <" + nocemStranger + ">"} {
		if out, err := k.run("", "--quick-gen-key", uid, "default", "default", "never"); err != nil {
			t.Skipf("gpg cannot make a key: %v\n%s", err, out)
		}
	}
	return k
}

func (k *nocemKeys) run(stdin string, args ...string) ([]byte, error) {
	cmd := exec.Command(k.gpg, append([]string{"--batch", "--no-tty", "--pinentry-mode", "loopback",
		"--passphrase", ""}, args...)...)
	cmd.Env = append(os.Environ(), "GNUPGHOME="+k.home)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return []byte(stderr.String()), err
	}
	return out, nil
}

// clearsign returns text clear-signed with the key of uid.
func (k *nocemKeys) clearsign(t *testing.T, uid, text string) string {
	t.Helper()
	out, err := k.run(text, "--local-user", uid, "--clearsign")
	if err != nil {
		t.Fatalf("gpg --clearsign: %v\n%s", err, out)
	}
	return string(out)
}

// install writes the issuer's public key into s's default keyring (pgp/ncmring.gpg) and ctl
// into its nocem.ctl.
func (k *nocemKeys) install(t *testing.T, s *Site, ctl string) {
	t.Helper()
	pub, err := k.run("", "--export", nocemIssuer)
	if err != nil || len(pub) == 0 {
		t.Fatalf("gpg --export: %v\n%s", err, pub)
	}
	if err := os.MkdirAll(filepath.Join(s.Dir, "pgp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "pgp", "ncmring.gpg"), pub, 0o644); err != nil {
		t.Fatal(err)
	}
	s.WriteFile(t, "nocem.ctl", ctl)
}

const nocemCtl = "# test issuers\n" + nocemIssuer + ":spam,site\nother@e2e.test:spam\n"

// nocemFields are the pseudo headers of a notice; empty ones get the defaults.
type nocemFields struct {
	version, issuer, typ, action, id string
	noEnd                            bool // no @@END NCM BODY line (the signed text ends the body)
}

// nocemText is the text a notice signs: the NCM headers and body (entries: "<id> group..."
// lines).
func nocemText(f nocemFields, entries ...string) string {
	var b strings.Builder
	b.WriteString("@@BEGIN NCM HEADERS\n")
	fmt.Fprintf(&b, "Version: %s\nIssuer: %s\nType: %s\nAction: %s\nNotice-ID: %s\nCount: %d\n",
		or(f.version, "0.93"), or(f.issuer, nocemIssuer), or(f.typ, "spam"), or(f.action, "hide"),
		or(f.id, "e2e-notice"), len(entries))
	b.WriteString("@@BEGIN NCM BODY\n")
	for _, e := range entries {
		b.WriteString(e + "\n")
	}
	if !f.noEnd {
		b.WriteString("@@END NCM BODY\n")
	}
	return b.String()
}

var nocemSeq atomic.Int64

// nocemArticle wraps a body into a notice article: Subject with the @@ tag, no References
// (extra headers are added after the others).
func nocemArticle(body string, extra ...string) string {
	head := []string{
		"Path: e2e.peer!not-for-mail",
		"From: E2E NoCeM <" + nocemIssuer + ">",
		"Newsgroups: news.lists.filters",
		"Subject: @@NCM NoCeM notice spam hide",
		fmt.Sprintf("Message-ID: <notice.%d.%d@e2e.test>", time.Now().UnixNano(), nocemSeq.Add(1)),
		"Date: " + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700"),
	}
	head = append(head, extra...)
	return strings.Join(head, "\n") + "\n\n" + body
}

// runDnocem writes the notice into the site's directory and runs dnocem args... on it.
func runDnocem(t *testing.T, s *Site, k *nocemKeys, notice string, args ...string) (string, error) {
	t.Helper()
	waitSpoolClosedFor(t, s, args)
	path := filepath.Join(s.Dir, fmt.Sprintf("notice.%d", nocemSeq.Add(1)))
	if err := os.WriteFile(path, []byte(notice), 0o644); err != nil {
		t.Fatal(err)
	}
	args = append(append([]string{"-G", k.gpgv}, args...), path)
	out, err := s.TryRun("dnocem", args...)
	t.Logf("dnocem %s:\n%s", strings.Join(args, " "), out)
	return out, err
}

func mustDnocem(t *testing.T, s *Site, k *nocemKeys, notice string, args ...string) string {
	t.Helper()
	out, err := runDnocem(t, s, k, notice, args...)
	if err != nil {
		t.Fatalf("dnocem: %v", err)
	}
	return out
}

// readerIds returns the Message-IDs XOVER lists for group and the article numbers LISTGROUP
// lists.
func readerIds(t *testing.T, c *client.Conn, group string) (ids []string, numbers []string) {
	t.Helper()
	c.ExpectCmd(211, "GROUP %s", group)
	if code, _ := c.Cmd("XOVER 1-"); code == 224 {
		for _, l := range c.ReadDotLines() {
			if f := strings.Split(l, "\t"); len(f) > 4 {
				ids = append(ids, f[4])
			}
		}
	}
	c.ExpectCmd(211, "LISTGROUP %s", group)
	numbers = c.ReadDotLines()
	return ids, numbers
}

func hasString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// nocemReader starts a reader with e2e.test and e2e.other and the issuer's key, and feeds arts.
func nocemReader(t *testing.T, k *nocemKeys, config map[string]string, arts ...[]string) (*Site, *fakeserver.Store, *client.Conn) {
	t.Helper()
	return nocemReaderGroups(t, k, config, nil, arts...)
}

// nocemReaderGroups is nocemReader with the given groups (nil: e2e.test and e2e.other).
func nocemReaderGroups(t *testing.T, k *nocemKeys, config map[string]string, groups []string, arts ...[]string) (*Site, *fakeserver.Store, *client.Conn) {
	t.Helper()
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: config, Groups: groups})
	k.install(t, s, nocemCtl)
	if len(arts) > 0 {
		feedReader(t, s, st, "e2e.test", arts...)
	}
	c := s.Reader(t)
	t.Cleanup(func() { c.Cmd("QUIT") })
	return s, st, c
}

// checkGroup checks that XOVER and LISTGROUP of group list the articles of want (Message-ID
// to article number) that are present and not the others, and that ARTICLE by number gives
// 220 for the present ones and 423 for the others.
func checkGroup(t *testing.T, c *client.Conn, group string, want map[string]int, present map[string]bool) {
	t.Helper()
	got, numbers := readerIds(t, c, group)
	for id, num := range want {
		if hasString(got, id) != present[id] {
			t.Errorf("XOVER %s: %s listed %v, want %v", group, id, !present[id], present[id])
		}
		if hasString(numbers, fmt.Sprint(num)) != present[id] {
			t.Errorf("LISTGROUP %s: %d listed %v, want %v", group, num, !present[id], present[id])
		}
		c.ExpectCmd(211, "GROUP %s", group)
		code, line := c.Cmd("ARTICLE %d", num)
		if !present[id] && code != 423 {
			t.Errorf("ARTICLE %d in %s (hidden): %s, want 423", num, group, line)
		}
		if present[id] && code != 220 {
			t.Errorf("ARTICLE %d in %s: %s, want 220", num, group, line)
		}
		if code == 220 {
			c.ReadDotLines()
		}
	}
}

func waitCount(t *testing.T, c *client.Conn, group string, n int) {
	t.Helper()
	testkit.WaitFor(t, testkit.Deadline(), fmt.Sprintf("%d articles in %s", n, group), func() bool {
		_, line := c.Cmd("GROUP %s", group)
		f := strings.Fields(line)
		return len(f) > 1 && f[0] == "211" && f[1] == fmt.Sprint(n)
	})
}

// TestDnocemReaderHides: a valid notice hides its articles on the reader in every group they
// are in (XOVER and LISTGROUP no longer list them, ARTICLE by number gives 423): found in the
// groups the notice names, the other groups taken from the Xref header of the record found.
//   - a, crossposted to e2e.test, e2e.other and e2e.third, listed for e2e.test only: gone from
//     all three;
//   - b, listed for e2e.nothere with e2e.test on a continuation line: gone;
//   - c, its line dash-escaped ("- <c> e2e.test") in the signed block, which gpgv accepts as
//     the same text: gone;
//   - d, listed with "e2e.nothere,e2e.test" (comma list): gone;
//   - e, listed for e2e.other only (it is in e2e.test only): stays, this reader cannot find it;
//   - f, not listed: stays;
//   - g, in e2e.other and e2e.third, listed for e2e.test (it is not there) and e2e.other: gone
//     from both.
//
// dnocem -n before reports the same counts and changes nothing; a second run finds nothing more.
func TestDnocemReaderHides(t *testing.T) {
	k := newNocemKeys(t)
	ids := make([]string, 7)
	arts := make([][]string, 7)
	for i := range ids {
		ids[i] = msgID(t)
		groups := "e2e.test"
		switch i {
		case 0:
			groups = "e2e.test,e2e.other,e2e.third"
		case 6:
			groups = "e2e.other,e2e.third"
		}
		arts[i] = newArticle(ids[i], groups, fmt.Sprintf("article %c", 'a'+i), "body")
	}
	s, _, c := nocemReaderGroups(t, k, nil, []string{"e2e.test", "e2e.other", "e2e.third"}, arts...)
	waitCount(t, c, "e2e.test", 6)
	waitCount(t, c, "e2e.other", 2)
	waitCount(t, c, "e2e.third", 2)

	signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{},
		ids[0]+" e2e.test",
		ids[1]+" e2e.nothere",
		"\te2e.test",
		ids[2]+"\te2e.test",
		ids[3]+" e2e.nothere,e2e.test",
		ids[4]+" e2e.other",
		ids[6]+" e2e.test e2e.other",
	))
	// dash-escape c's line: the signed text stays the same
	signed = strings.Replace(signed, "\n"+ids[2]+"\t", "\n- "+ids[2]+"\t", 1)
	notice := nocemArticle(signed)
	// a..f are 1..6 in e2e.test; a and g are 1 and 2 in e2e.other and e2e.third
	inTest := map[string]int{ids[0]: 1, ids[1]: 2, ids[2]: 3, ids[3]: 4, ids[4]: 5, ids[5]: 6}
	inOther := map[string]int{ids[0]: 1, ids[6]: 2}
	all := map[string]bool{}
	for _, id := range ids {
		all[id] = true
	}
	const counts = "reader: 8 cancelled (5 in the groups named, 3 by Xref number, 0 by scan of other groups), " +
		"2 not found, 0 other Message-ID, 0 unverified, 1 groups not here, 0 other groups not here"

	out := mustDnocem(t, s, k, notice, "-r", "-n", "-v")
	if !strings.Contains(out, "dry run") || !strings.Contains(out, counts) {
		t.Errorf("dnocem -n: want a dry run line with %q", counts)
	}
	for _, l := range []string{"would cancel e2e.other:1 " + ids[0] + " (Xref)", "would cancel e2e.third:1 " + ids[0] + " (Xref)",
		"would cancel e2e.third:2 " + ids[6] + " (Xref)"} {
		if !strings.Contains(out, l) {
			t.Errorf("dnocem -n -v does not report %q", l)
		}
	}
	checkGroup(t, c, "e2e.test", inTest, all)
	checkGroup(t, c, "e2e.other", inOther, all)
	checkGroup(t, c, "e2e.third", inOther, all)

	out = mustDnocem(t, s, k, notice, "-r", "-v")
	if !strings.Contains(out, counts) || strings.Contains(out, "dry run") {
		t.Errorf("dnocem -r: want %q", counts)
	}
	present := map[string]bool{ids[4]: true, ids[5]: true}
	checkGroup(t, c, "e2e.test", inTest, present)
	checkGroup(t, c, "e2e.other", inOther, present)
	checkGroup(t, c, "e2e.third", inOther, present)

	out = mustDnocem(t, s, k, notice, "-r")
	if !strings.Contains(out, "reader: 0 cancelled") {
		t.Errorf("second run: want 0 cancelled")
	}
}

// TestDnocemReaderForeignXref: an Xref the reader did not write itself. dreaderd keeps an
// incoming Xref only as an Xref slave (readerxrefslavehost, dreaderd/feed.c ValidXRef()), and
// numbers the article by it (AssignArticleNo()). With msgidhash hash, X = "<1510900044@gn>" and
// Y = "<1510900045@gn>" have one hash (D-210). Y comes first, as e2e.other:1. X comes with
// "Xref: foreign.example e2e.test:1 e2e.other:1 e2e.third:1 e2e.absent:7" to e2e.test,
// e2e.other and e2e.third: it is e2e.test:1; e2e.other:1 holds Y, which dreaderd takes for X
// (same hash, same number: a duplicate in slave mode), so X is not in e2e.other; X is also
// e2e.third:1. A notice for X naming e2e.test:
//   - e2e.test: X goes (the group named);
//   - e2e.other: the slot at the Xref number is Y, with X's hash but another Message-ID: not
//     cancelled; the scan of e2e.other finds no X;
//   - e2e.third: the slot at the Xref number holds X, which is cancelled;
//   - e2e.absent, not in the active file, is skipped.
//
// dnocem -n reports the same counts and changes nothing.
func TestDnocemReaderForeignXref(t *testing.T) {
	k := newNocemKeys(t)
	x, y := "<1510900044@gn>", "<1510900045@gn>"
	s, st, c := nocemReaderGroups(t, k, map[string]string{"msgidhash": "hash", "readerxrefslavehost": "foreign.example"},
		[]string{"e2e.test", "e2e.other", "e2e.third"})
	feedReader(t, s, st, "e2e.other", withHeader(newArticle(y, "e2e.other", "Y", "body"),
		"Xref: foreign.example e2e.other:1"))
	waitCount(t, c, "e2e.other", 1)
	feedReader(t, s, st, "e2e.test", withHeader(newArticle(x, "e2e.test,e2e.other,e2e.third", "X", "body"),
		"Xref: foreign.example e2e.test:1 e2e.other:1 e2e.third:1 e2e.absent:7"))
	waitCount(t, c, "e2e.test", 1)
	waitCount(t, c, "e2e.third", 1)
	notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, x+" e2e.test")))
	present := map[string]bool{x: true, y: true}
	check := func() {
		checkGroup(t, c, "e2e.test", map[string]int{x: 1}, present)
		checkGroup(t, c, "e2e.other", map[string]int{y: 1}, present)
		checkGroup(t, c, "e2e.third", map[string]int{x: 1}, present)
	}
	check()

	const counts = "reader: 2 cancelled (1 in the groups named, 1 by Xref number, 0 by scan of other groups), " +
		"0 not found, 2 other Message-ID, 0 unverified, 0 groups not here, 1 other groups not here"
	out := mustDnocem(t, s, k, notice, "-r", "-n", "-v")
	if !strings.Contains(out, "dry run") || !strings.Contains(out, counts) {
		t.Errorf("dnocem -n: want a dry run line with %q", counts)
	}
	check()

	out = mustDnocem(t, s, k, notice, "-r", "-v")
	if !strings.Contains(out, counts) || strings.Contains(out, "dry run") {
		t.Errorf("dnocem -r: want %q", counts)
	}
	present = map[string]bool{y: true}
	check()
}

// TestDnocemReaderRefused: notices that are not acted on leave the article alone, and dnocem
// says why (exit 0).
func TestDnocemReaderRefused(t *testing.T) {
	k := newNocemKeys(t)
	type tc struct {
		name   string
		notice func(id string) string
		why    string
	}
	sign := func(f nocemFields, uid string, entries ...string) string {
		return k.clearsign(t, uid, nocemText(f, entries...))
	}
	cases := []tc{
		{"not signed", func(id string) string {
			return nocemArticle(nocemText(nocemFields{}, id+" e2e.test"))
		}, "not PGP-signed"},
		{"bad signature", func(id string) string {
			// a group added to the signed text after signing
			s := sign(nocemFields{}, nocemIssuer, id+" e2e.other")
			return nocemArticle(strings.Replace(s, id+" e2e.other", id+" e2e.test", 1))
		}, "signature not good: BADSIG"},
		{"key not in keyring", func(id string) string {
			return nocemArticle(sign(nocemFields{}, nocemStranger, id+" e2e.test"))
		}, "signature not good: ERRSIG"},
		{"signed by another issuer", func(id string) string {
			// other@e2e.test is in nocem.ctl, but the key is nocem@e2e.test's
			return nocemArticle(sign(nocemFields{issuer: "other@e2e.test"}, nocemIssuer, id+" e2e.test"))
		}, "instead of other@e2e.test"},
		{"issuer a substring", func(id string) string {
			// INN would take it (substring); dnocem wants the whole issuer
			return nocemArticle(sign(nocemFields{issuer: "x" + nocemIssuer}, nocemIssuer, id+" e2e.test"))
		}, "unwanted notice"},
		{"issuer not in nocem.ctl", func(id string) string {
			return nocemArticle(sign(nocemFields{issuer: "unknown@e2e.test"}, nocemIssuer, id+" e2e.test"))
		}, "unwanted notice"},
		{"type not configured", func(id string) string {
			return nocemArticle(sign(nocemFields{typ: "binary"}, nocemIssuer, id+" e2e.test"))
		}, "unwanted notice"},
		{"action not hide", func(id string) string {
			return nocemArticle(sign(nocemFields{action: "unhide"}, nocemIssuer, id+" e2e.test"))
		}, "action unhide not supported"},
		{"version not 0.9x", func(id string) string {
			return nocemArticle(sign(nocemFields{version: "1.0"}, nocemIssuer, id+" e2e.test"))
		}, "version 1.0 not supported"},
		{"References", func(id string) string {
			return nocemArticle(sign(nocemFields{}, nocemIssuer, id+" e2e.test"), "References: <x@e2e.test>")
		}, "has a References header field"},
		{"Subject tag", func(id string) string {
			a := nocemArticle(sign(nocemFields{}, nocemIssuer, id+" e2e.test"))
			return strings.Replace(a, "Subject: @@NCM", "Subject: NCM", 1)
		}, "missing tag in the Subject"},
		{"two signed blocks", func(id string) string {
			s := sign(nocemFields{}, nocemIssuer, id+" e2e.test")
			return nocemArticle(s + "\n" + s)
		}, "2 clear-signed blocks"},
		{"NotDashEscaped armor header", func(id string) string {
			s := sign(nocemFields{}, nocemIssuer, id+" e2e.test")
			return nocemArticle(strings.Replace(s, "\nHash:", "\nNotDashEscaped: \nHash:", 1))
		}, "unsupported armor header"},
		{"missing Notice-ID", func(id string) string {
			s := sign(nocemFields{id: "x"}, nocemIssuer, id+" e2e.test")
			return nocemArticle(strings.Replace(s, "Notice-ID: x\n", "", 1))
		}, "missing notice-id pseudo header"},
	}
	ids := make([]string, len(cases))
	arts := make([][]string, len(cases))
	for i := range cases {
		ids[i] = msgID(t)
		arts[i] = newArticle(ids[i], "e2e.test", cases[i].name, "body")
	}
	s, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", len(cases))
	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runDnocem(t, s, k, tt.notice(ids[i]), "-r", "-v")
			if err != nil {
				t.Fatalf("dnocem: %v (want exit 0 for a refused notice)", err)
			}
			if !strings.Contains(out, tt.why) {
				t.Errorf("dnocem output does not say %q", tt.why)
			}
			if strings.Contains(out, "cancelled") && !strings.Contains(out, "0 cancelled") {
				t.Errorf("something was cancelled")
			}
			if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, ids[i]) {
				t.Errorf("%s was hidden", ids[i])
			}
		})
	}
	if got, _ := readerIds(t, c, "e2e.test"); len(got) != len(cases) {
		t.Errorf("XOVER e2e.test lists %d articles, want %d", len(got), len(cases))
	}
}

// TestDnocemSignedBlockOnly: only the Message-IDs of the signed block count. Lines added before
// BEGIN PGP SIGNED MESSAGE and after END PGP SIGNATURE (the signature still verifies) name two
// more articles; they stay, the listed one goes. The signed text has no @@END NCM BODY, so a
// parser that read on after the signature would take the lines there. A CRLF article is read
// the same.
func TestDnocemSignedBlockOnly(t *testing.T) {
	k := newNocemKeys(t)
	ids := []string{msgID(t), msgID(t), msgID(t), msgID(t)}
	var arts [][]string
	for i, id := range ids {
		arts = append(arts, newArticle(id, "e2e.test", fmt.Sprintf("article %d", i+1), "body"))
	}
	s, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", 4)

	signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{noEnd: true}, ids[0]+" e2e.test"))
	// before the block a whole unsigned notice for article 2; after it a line for article 3,
	// a continuation line and another unsigned notice for article 3
	body := nocemText(nocemFields{}, ids[1]+" e2e.test") + signed +
		ids[2] + " e2e.test\n\te2e.test\n" + nocemText(nocemFields{}, ids[2]+" e2e.test")
	notice := strings.ReplaceAll(nocemArticle(body), "\n", "\r\n")
	out := mustDnocem(t, s, k, notice, "-r", "-v")
	if !strings.Contains(out, "1 ids") || !strings.Contains(out, "reader: 1 cancelled") {
		t.Errorf("want 1 id, 1 cancelled")
	}
	got, _ := readerIds(t, c, "e2e.test")
	for i, id := range ids {
		if hasString(got, id) == (i == 0) {
			t.Errorf("article %d (%s): listed %v, want %v", i+1, id, hasString(got, id), i != 0)
		}
	}
}

// TestDnocemReaderHashCollision: with msgidhash hash "<1510900044@gn>" and "<1510900045@gn>"
// have one hash (D-210). A notice for the first, with only the second in the group, cancels
// nothing (its Message-ID: header is compared); with both there, it cancels the first only.
func TestDnocemReaderHashCollision(t *testing.T) {
	k := newNocemKeys(t)
	first, second := "<1510900044@gn>", "<1510900045@gn>"
	s, st, c := nocemReader(t, k, map[string]string{"msgidhash": "hash"},
		newArticle(second, "e2e.test", "second of the pair", "body"))
	waitCount(t, c, "e2e.test", 1)
	notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, first+" e2e.test")))

	out := mustDnocem(t, s, k, notice, "-r", "-v")
	if !strings.Contains(out, "reader: 0 cancelled (0 in the groups named, 0 by Xref number, 0 by scan of other groups), 1 not found, 1 other Message-ID") {
		t.Errorf("want 0 cancelled, 1 other Message-ID")
	}
	if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, second) {
		t.Fatalf("%s (same hash as %s) was hidden", second, first)
	}

	feedReader(t, s, st, "e2e.test", newArticle(first, "e2e.test", "first of the pair", "body"))
	waitCount(t, c, "e2e.test", 2)
	out = mustDnocem(t, s, k, notice, "-r", "-v")
	if !strings.Contains(out, "reader: 1 cancelled (1 in the groups named, 0 by Xref number, 0 by scan of other groups), 0 not found, 1 other Message-ID") {
		t.Errorf("want 1 cancelled, 1 other Message-ID")
	}
	got, _ := readerIds(t, c, "e2e.test")
	if hasString(got, first) || !hasString(got, second) {
		t.Errorf("XOVER e2e.test: %v, want %s only", got, second)
	}
}

// spoolHas reports whether a file of the feeder's spool holds text.
func spoolHas(t *testing.T, s *Site, text string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(filepath.Join(s.Dir, "spool", "news"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil && strings.Contains(string(b), text) {
			found = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// TestDnocemFeeder: on a feeder dnocem -h expires the history entry of a listed article
// (ARTICLE <id> gives 430, a new offer is refused with 435) and -p adds an expired entry for a
// listed Message-ID diablo has not seen, so its offer is refused too; without -s the spool keeps
// the article's bytes. With -s (dcancel -s) those of the last article of the spool file go and the
// other articles stay readable. dnocem -n changes nothing.
func TestDnocemFeeder(t *testing.T) {
	k := newNocemKeys(t)
	s := NewSite(t, SiteOptions{})
	if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil { // dcancel for -s
		t.Fatal(err)
	}
	k.install(t, s, nocemCtl)
	ids := s.Inject(t, "e2e.test", 3)
	unseen := msgID(t)
	notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{},
		ids[0]+" e2e.test", unseen+" e2e.test")))

	out := mustDnocem(t, s, k, notice, "-h", "-p", "-n", "-v")
	if !strings.Contains(out, "history: 1 expired, 1 not in history, 1 refused ahead") {
		t.Errorf("dnocem -n: want 1 expired, 1 refused ahead")
	}
	p := s.Peer(t)
	p.ExpectCmd(223, "STAT %s", ids[0])

	out = mustDnocem(t, s, k, notice, "-hpv") // flags combined
	if !strings.Contains(out, "history: 1 expired, 1 not in history, 1 refused ahead") {
		t.Errorf("dnocem -h -p: want 1 expired, 1 refused ahead")
	}
	if code, line := p.Cmd("ARTICLE %s", ids[0]); code != 430 {
		t.Errorf("ARTICLE %s after dnocem -h: %s, want 430", ids[0], line)
	}
	for _, id := range []string{ids[0], unseen} {
		if code, line := p.Cmd("IHAVE %s", id); code != 435 {
			t.Errorf("IHAVE %s after dnocem -h -p: %s, want 435", id, line)
		}
	}
	if code, line := p.Cmd("ARTICLE %s", ids[1]); code != 220 {
		t.Errorf("ARTICLE %s (not listed): %s, want 220", ids[1], line)
	} else {
		p.ReadDotLines()
	}
	if !spoolHas(t, s, "body of "+ids[0]) {
		t.Errorf("without -s the spool lost %s", ids[0])
	}
	if g := generalLog(s); !strings.Contains(g, "dnocem") || !strings.Contains(g, "1 refused ahead") {
		t.Errorf("general log has no dnocem summary line:\n%s", g)
	}

	p.ExpectCmd(205, "QUIT")

	// -s: dcancel -s removes the third article, the last of the file, from the spool (a new
	// connection: a feeder child may keep the spool file it read open, and dcancel renames a new
	// file over it)
	notice2 := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: "e2e-2"}, ids[2]+" e2e.test")))
	out = mustDnocem(t, s, k, notice2, "-h", "-s", "-v")
	if !strings.Contains(out, "spool: 1 to dcancel -s") {
		t.Errorf("dnocem -h -s: want 1 to dcancel -s")
	}
	if spoolHas(t, s, "body of "+ids[2]) {
		t.Errorf("with -s the spool still has %s", ids[2])
	}
	p = s.Peer(t)
	if code, line := p.Cmd("ARTICLE %s", ids[2]); code != 430 {
		t.Errorf("ARTICLE %s after dnocem -h -s: %s, want 430", ids[2], line)
	}
	if code, line := p.Cmd("ARTICLE %s", ids[1]); code != 220 {
		t.Errorf("ARTICLE %s (not listed): %s, want 220", ids[1], line)
	} else if body := p.ReadDotLines(); !containsLine(body, "body of "+ids[1]) {
		t.Errorf("ARTICLE %s: %q", ids[1], body)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDnocemFeederWaits (D-269): dnocem -h -p has a notice with an article that is in the history and two
// that are not, one before and one after it in the order of the Message-IDs. The test holds the lock that
// dhisexpire has during its run. dnocem waits for it, but the unknown articles are refused already.
// The known one is marked when the lock is free. Fails when it goes through the list only once.
func TestDnocemFeederWaits(t *testing.T) {
	k := newNocemKeys(t)
	s := NewSite(t, SiteOptions{})
	k.install(t, s, nocemCtl)
	known := s.Inject(t, "e2e.test", 1)[0]
	unseen := []string{"<!a." + known[1:], "<zz." + known[1:]}
	notice := filepath.Join(s.Dir, "notice.waits")
	if err := os.WriteFile(notice, []byte(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{},
		unseen[0]+" e2e.test", known+" e2e.test", unseen[1]+" e2e.test")))), 0o644); err != nil {
		t.Fatal(err)
	}
	release := holdHistLock(t, filepath.Join(s.Dir, "dhistory"), 12, 4)
	defer release()
	cmd, in, out, done := histCmd(t, s, nil, "dnocem", "-G", k.gpgv, "-h", "-p", "-v", notice)
	in.Close()
	if err := waitLockWaiter(cmd.Process.Pid, done); err != nil {
		t.Errorf("dnocem does not wait: %v", err)
	}
	p := s.Peer(t)
	for _, id := range unseen {
		if code, line := p.Cmd("CHECK %s", id); code != 438 {
			t.Errorf("CHECK %s while dnocem waits: %s, want 438", id, line)
		}
	}
	p.ExpectCmd(223, "STAT %s", known)
	release()
	if err := <-done; err != nil || !strings.Contains(out.String(), "history: 1 expired, 2 not in history, 2 refused ahead") {
		t.Errorf("dnocem: %v\n%s", err, out.String())
	}
	if code, line := p.Cmd("STAT %s", known); code != 430 {
		t.Errorf("STAT %s after dnocem -h: %s, want 430", known, line)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDnocemUsage: no action, a missing nocem.ctl or keyring are errors (exit 1).
func TestDnocemUsage(t *testing.T) {
	k := newNocemKeys(t)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	notice := nocemArticle("x\n")
	if _, err := runDnocem(t, s, k, notice); err == nil {
		t.Errorf("no action: exit 0, want 1")
	}
	if out, err := runDnocem(t, s, k, notice, "-r"); err == nil || !strings.Contains(out, "nocem.ctl") {
		t.Errorf("no nocem.ctl: %v, want exit 1 naming nocem.ctl", err)
	}
	s.WriteFile(t, "nocem.ctl", nocemCtl)
	if out, err := runDnocem(t, s, k, notice, "-r"); err == nil || !strings.Contains(out, "ncmring.gpg") {
		t.Errorf("no keyring: %v, want exit 1 naming ncmring.gpg", err)
	}
}

// TestDnocemIssuerName (F-04 part 2): an Issuer written as "Name <address>" is compared by the
// address inside <...>: "E2E NoCeM <NoCeM@e2e.test>" is the listed issuer nocem@e2e.test (case
// does not matter) and hides its article; "E2E <unknown@e2e.test>" is not listed; "Other
// <other@e2e.test>" is listed but the key's user id is nocem@e2e.test's; a value with text
// after the '>' is malformed.
func TestDnocemIssuerName(t *testing.T) {
	k := newNocemKeys(t)
	ids := []string{msgID(t), msgID(t), msgID(t), msgID(t)}
	var arts [][]string
	for i, id := range ids {
		arts = append(arts, newArticle(id, "e2e.test", fmt.Sprintf("article %d", i+1), "body"))
	}
	s, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", len(ids))
	for i, tc := range []struct {
		issuer, want string
		hidden       bool
	}{
		{"E2E NoCeM <NoCeM@e2e.test>", "reader: 1 cancelled", true},
		{"E2E <unknown@e2e.test>", "unwanted notice", false},
		{"Other <other@e2e.test>", "instead of other@e2e.test", false},
		{"E2E NoCeM <nocem@e2e.test> x", "malformed Issuer", false},
	} {
		notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{issuer: tc.issuer}, ids[i]+" e2e.test")))
		out := mustDnocem(t, s, k, notice, "-r")
		if !strings.Contains(out, tc.want) {
			t.Errorf("Issuer %q: output does not say %q", tc.issuer, tc.want)
		}
		if got, _ := readerIds(t, c, "e2e.test"); hasString(got, ids[i]) == tc.hidden {
			t.Errorf("Issuer %q: %s hidden %v, want %v", tc.issuer, ids[i], !tc.hidden, tc.hidden)
		}
	}
}

// TestDnocemMaxArt: dnocem reads a notice up to feedermaxartsize (4096 here, from the site's
// diablo.config): a larger one is refused with the limit named (exit 0, as other refused
// notices), its article stays; a smaller one is acted on.
func TestDnocemMaxArt(t *testing.T) {
	k := newNocemKeys(t)
	big, small := msgID(t), msgID(t)
	s, _, c := nocemReader(t, k, map[string]string{"feedermaxartsize": "4096"},
		newArticle(big, "e2e.test", "spam 1", "body"), newArticle(small, "e2e.test", "spam 2", "body"))
	waitCount(t, c, "e2e.test", 2)
	var pad []string
	for i := 0; i < 100; i++ {
		pad = append(pad, fmt.Sprintf("# padding line %03d to make this notice larger than the limit", i))
	}
	notice := nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, append(pad, big+" e2e.test")...)))
	out, err := runDnocem(t, s, k, notice, "-r")
	if err != nil {
		t.Errorf("dnocem: %v, want exit 0 for a refused notice", err)
	}
	if !strings.Contains(out, "larger than 4096 bytes (feedermaxartsize), not read") {
		t.Errorf("dnocem does not refuse the notice with the limit")
	}
	notice = nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, small+" e2e.test")))
	mustDnocem(t, s, k, notice, "-r")
	got, _ := readerIds(t, c, "e2e.test")
	if !hasString(got, big) || hasString(got, small) {
		t.Errorf("XOVER e2e.test: %v, want %s only", got, big)
	}
}

// TestDnocemQueueTmpCleanup: a dnocem -Q run removes a temporary file (.tmp.*) a writer left more
// than an hour ago, keeps a fresh one, and does not follow or remove a symbolic link named
// .tmp.* (nor its old target outside the queue).
func TestDnocemQueueTmpCleanup(t *testing.T) {
	k := newNocemKeys(t)
	s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", NoStart: true})
	k.install(t, s, nocemCtl)
	dir := filepath.Join(s.Dir, "nocem", "reader")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	target := filepath.Join(s.Dir, "outside")
	for _, f := range []string{filepath.Join(dir, ".tmp.old"), filepath.Join(dir, ".tmp.new"), target} {
		if err := os.WriteFile(f, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(dir, ".tmp.link")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(dir, ".tmp.old"), target} {
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := s.TryRun("dnocem", "-G", k.gpgv, "-Q", dir, "-r"); err != nil {
		t.Fatalf("dnocem -Q: %v\n%s", err, out)
	}
	for name, want := range map[string]bool{".tmp.old": false, ".tmp.new": true, ".tmp.link": true} {
		_, err := os.Lstat(filepath.Join(dir, name))
		if (err == nil) != want {
			t.Errorf("%s there: %v, want %v", name, err == nil, want)
		}
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("the link's target was removed: %v", err)
	}
}
