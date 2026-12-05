package e2e

// dnocem reads each line of a notice's signed text as gpgv reads it when it checks the
// signature: without its trailing spaces, tabs and CRs (OpenPGP cleartext signatures, RFC 4880
// section 7.1; GnuPG drops CRs too). A notice whose lines get such white space at their ends
// after signing still verifies, and dnocem reads the lines that were signed: "<id> \r" is a
// Message-ID without a group (skipped), "<id> group\r" names group, "Action: hide \r" is Action
// hide. A continuation line after a Message-ID line without a group adds no groups to an
// earlier Message-ID. The notices are made as in nocem_test.go.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// withLineEnd returns signed with end added to its line that is exactly line (a change made
// after signing); the test fails when signed has no such line.
func withLineEnd(t *testing.T, signed, line, end string) string {
	t.Helper()
	old := "\n" + line + "\n"
	if !strings.Contains(signed, old) {
		t.Fatalf("no line %q in the signed text:\n%s", line, signed)
	}
	return strings.Replace(signed, old, "\n"+line+end+"\n", 1)
}

// toCRLF gives an article CR LF line ends, as diablo queues a notice with wireformat on: a line
// that ends in a CR then ends in CR CR LF, and dnocem, which reads CR LF as LF, sees that CR.
func toCRLF(a string) string { return strings.ReplaceAll(a, "\n", "\r\n") }

// gpgvGood fails the test unless gpgv, with the site's keyring, finds a good signature in
// notice: the changes made after signing keep the signature good.
func gpgvGood(t *testing.T, s *Site, k *nocemKeys, notice string) {
	t.Helper()
	path := filepath.Join(s.Dir, fmt.Sprintf("gpgv.%d", nocemSeq.Add(1)))
	if err := os.WriteFile(path, []byte(notice), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(k.gpgv, "--status-fd=1", "--keyring="+filepath.Join(s.Dir, "pgp", "ncmring.gpg"), path)
	cmd.Env = append(os.Environ(), "GNUPGHOME="+k.home)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "[GNUPG:] GOODSIG ") {
		t.Fatalf("gpgv does not verify the changed notice: %v\n%s", err, out)
	}
}

// TestDnocemTrailingWhiteSpaceFeeder: a notice lists one article with its group, and two more
// articles and a Message-ID diablo never had without a group. After signing those three lines
// get " \r", "\t\r" and " \r " at their ends, and the notice is written with CR LF line ends, as
// diablo queues it with wireformat on; gpgv still verifies it. dnocem -h -p takes one Message-ID:
// the article listed with its group gives ARTICLE 430, the other two stay readable (220) and the
// unseen Message-ID gets no expired entry (CHECK 238).
func TestDnocemTrailingWhiteSpaceFeeder(t *testing.T) {
	k := newNocemKeys(t)
	s := NewSite(t, SiteOptions{})
	k.install(t, s, nocemCtl)
	ids := s.Inject(t, "e2e.test", 3)
	unseen := msgID(t)
	signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, ids[0]+" e2e.test", ids[1], ids[2], unseen))
	signed = withLineEnd(t, signed, ids[1], " \r")
	signed = withLineEnd(t, signed, ids[2], "\t\r")
	signed = withLineEnd(t, signed, unseen, " \r ")
	notice := toCRLF(nocemArticle(signed))
	gpgvGood(t, s, k, notice)

	out := mustDnocem(t, s, k, notice, "-h", "-p", "-v")
	if want := ": 1 ids, 0 skipped; history: 1 expired, 0 not in history, 0 refused ahead"; !strings.Contains(out, want) {
		t.Errorf("dnocem -h -p: want %q", want)
	}
	p := s.Peer(t)
	if code, line := p.Cmd("ARTICLE %s", ids[0]); code != 430 {
		t.Errorf("ARTICLE %s (listed with its group): %s, want 430", ids[0], line)
	}
	for _, id := range ids[1:] {
		if code, line := p.Cmd("ARTICLE %s", id); code != 220 {
			t.Errorf("ARTICLE %s (listed without a group): %s, want 220", id, line)
		} else {
			p.ReadDotLines()
		}
	}
	p.ExpectCmd(203, "MODE STREAM")
	if code, line := p.Cmd("CHECK %s", unseen); code != 238 {
		t.Errorf("CHECK %s (listed without a group, never had): %s, want 238", unseen, line)
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDnocemTrailingWhiteSpaceReader: notices whose lines get white space at their ends after
// signing, written with CR LF line ends and verified by gpgv first, are read by dnocem -r as
// they were signed:
//   - ids: "<a> e2e.test\r" hides a, as "<b> e2e.test" (unchanged) hides b; "<c> \r" names no
//     group and c stays;
//   - header spaces: "Version: 0.93  ", "Action: hide  " and "Notice-ID: e2e-spaces\t" (read so
//     before this change too): d is hidden;
//   - header CRs: "Version: 0.93\t\r", "Issuer: nocem@e2e.test \r", "Type: spam\r", "Action:
//     hide \r" and "Notice-ID: e2e-crs\r": e is hidden;
//   - every line: " \r" after each line from BEGIN PGP SIGNED MESSAGE to BEGIN PGP SIGNATURE
//     but the Hash: armor header (the armor lines, the blank line after the armor header, the
//     NCM markers, the pseudo headers and the id line): f is hidden;
//   - continuation after a line without a group: "<g> e2e.nothere", "<h>", then "\te2e.test": the
//     continuation line adds no group to g (the line before it names no group), so g, which is
//     in e2e.test only, stays, and so does h.
func TestDnocemTrailingWhiteSpaceReader(t *testing.T) {
	k := newNocemKeys(t)
	const names = "abcdefgh"
	ids := make([]string, len(names))
	arts := make([][]string, len(names))
	for i := range ids {
		ids[i] = msgID(t)
		arts[i] = newArticle(ids[i], "e2e.test", "article "+names[i:i+1], "body")
	}
	s, _, c := nocemReader(t, k, nil, arts...)
	waitCount(t, c, "e2e.test", len(ids))
	sign := func(t *testing.T, noticeID string, entries ...string) string {
		return k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: noticeID}, entries...))
	}
	cases := []struct {
		name       string
		notice     func(t *testing.T) string
		want       string
		hide, keep []int
	}{
		{"ids", func(t *testing.T) string {
			signed := sign(t, "e2e-ids", ids[0]+" e2e.test", ids[1]+" e2e.test", ids[2])
			signed = withLineEnd(t, signed, ids[0]+" e2e.test", "\r")
			return withLineEnd(t, signed, ids[2], " \r")
		}, ": 2 ids, 0 skipped; reader: 2 cancelled", []int{0, 1}, []int{2}},
		{"header spaces", func(t *testing.T) string {
			signed := sign(t, "e2e-spaces", ids[3]+" e2e.test")
			signed = withLineEnd(t, signed, "Version: 0.93", "  ")
			signed = withLineEnd(t, signed, "Action: hide", "  ")
			return withLineEnd(t, signed, "Notice-ID: e2e-spaces", "\t")
		}, ": 1 ids, 0 skipped; reader: 1 cancelled", []int{3}, nil},
		{"header CRs", func(t *testing.T) string {
			signed := sign(t, "e2e-crs", ids[4]+" e2e.test")
			signed = withLineEnd(t, signed, "Version: 0.93", "\t\r")
			signed = withLineEnd(t, signed, "Issuer: "+nocemIssuer, " \r")
			signed = withLineEnd(t, signed, "Type: spam", "\r")
			signed = withLineEnd(t, signed, "Action: hide", " \r")
			return withLineEnd(t, signed, "Notice-ID: e2e-crs", "\r")
		}, ": 1 ids, 0 skipped; reader: 1 cancelled", []int{4}, nil},
		{"every line", func(t *testing.T) string {
			lines := strings.Split(sign(t, "e2e-every", ids[5]+" e2e.test"), "\n")
			in, changed, end := false, 0, false
			for i, l := range lines {
				if l == "-----BEGIN PGP SIGNED MESSAGE-----" {
					in = true
				}
				if in && !strings.HasPrefix(l, "Hash:") {
					lines[i] = l + " \r"
					changed++
				}
				if l == "-----BEGIN PGP SIGNATURE-----" {
					end = true
					break
				}
			}
			// BEGIN PGP SIGNED MESSAGE, the blank line, 10 NCM lines (3 markers, 6 pseudo
			// headers, the id), BEGIN PGP SIGNATURE
			if !end || changed < 13 {
				t.Fatalf("changed %d lines (end found %v), want 13 or more:\n%s", changed, end, strings.Join(lines, "\n"))
			}
			return strings.Join(lines, "\n")
		}, ": 1 ids, 0 skipped; reader: 1 cancelled", []int{5}, nil},
		{"continuation after a line without a group", func(t *testing.T) string {
			return sign(t, "e2e-cont", ids[6]+" e2e.nothere", ids[7], "\te2e.test")
		}, ": 1 ids, 0 skipped; reader: 0 cancelled", nil, []int{6, 7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notice := toCRLF(nocemArticle(tc.notice(t)))
			gpgvGood(t, s, k, notice)
			out := mustDnocem(t, s, k, notice, "-r", "-v")
			if !strings.Contains(out, tc.want) {
				t.Errorf("dnocem -r: want %q", tc.want)
			}
			got, _ := readerIds(t, c, "e2e.test")
			for _, i := range tc.hide {
				if hasString(got, ids[i]) {
					t.Errorf("article %c (%s) still listed, want it hidden", names[i], ids[i])
				}
			}
			for _, i := range tc.keep {
				if !hasString(got, ids[i]) {
					t.Errorf("article %c (%s) hidden, want it listed", names[i], ids[i])
				}
			}
		})
	}
}

// TestNocemTriggerFeederTrailingWhiteSpace: feedernocem on, with wireformat off and on. A notice
// fed with IHAVE lists one article and a Message-ID diablo never had, each with its group, and
// two more unseen Message-IDs without a group whose lines got " \r" and "\t\r " at their ends
// after signing (on the wire "<id> \r" CR LF). dnocem -Q -h -p, started by diablo, expires the
// listed article (ARTICLE 430) and refuses the listed unseen Message-ID ahead (CHECK 438); the
// two without a group are not refused (CHECK 238), and the summary counts 2 ids.
func TestNocemTriggerFeederTrailingWhiteSpace(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	for _, wire := range []string{"off", "on"} {
		t.Run("wireformat "+wire, func(t *testing.T) {
			s := nocemFeeder(t, k, map[string]string{"feedernocem": "on", "wireformat": wire})
			ids := s.Inject(t, "e2e.test", 1)
			listed, bare1, bare2 := msgID(t), msgID(t), msgID(t)
			signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{},
				ids[0]+" e2e.test", listed+" e2e.test", bare1, bare2))
			signed = withLineEnd(t, signed, bare1, " \r")
			signed = withLineEnd(t, signed, bare2, "\t\r ")
			notice := nocemArticle(signed)
			gpgvGood(t, s, k, toCRLF(notice))
			lines, _ := noticeLines(notice)
			p := s.Peer(t)
			ihave(t, p, lines)
			p.ExpectCmd(203, "MODE STREAM")
			testkit.WaitFor(t, testkit.Deadline(), "the notice acted on", func() bool {
				code, _ := p.Cmd("ARTICLE %s", ids[0])
				if code == 220 {
					p.ReadDotLines()
					return false
				}
				c2, _ := p.Cmd("CHECK %s", listed)
				return code == 430 && c2 == 438
			})
			testkit.WaitFor(t, testkit.Deadline(), "the run done in the log", func() bool {
				return strings.Contains(generalLog(s), ": run done, 1 notices, 0 left")
			})
			for _, id := range []string{bare1, bare2} {
				if code, line := p.Cmd("CHECK %s", id); code != 238 {
					t.Errorf("CHECK %s (listed without a group): %s, want 238", id, line)
				}
			}
			if want := ": 2 ids, 0 skipped; history: 1 expired, 1 not in history, 1 refused ahead"; !strings.Contains(generalLog(s), want) {
				t.Errorf("general log has no summary %q", want)
			}
			p.ExpectCmd(205, "QUIT")
		})
	}
}
