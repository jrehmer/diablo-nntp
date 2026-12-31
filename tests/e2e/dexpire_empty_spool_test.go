package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDexpireEmptySpool (D-675): a spool object without any D.* directory, for which the
// history has articles, is one whose disk may not be mounted. dexpire says so and leaves the
// records of that spool as they are; the rest of the history is updated.
//
// Input: spool 01 (without and with spooldirs) with two articles and spool 00 with one, whose
// directory is replaced by an empty old one and a newer one, so that dexpire removes a
// directory and updates the history without -h1. Spool 02 is new and has never had an
// article. P.01 is moved away and an empty directory takes its place, as when its disk is not
// mounted (with spooldirs dexpire makes the N.xx directories in it).
//
//  1. dexpire -n -h1: the message, exit status 1, no change;
//  2. dexpire -a -o: the message, once and for spool 1 only, exit status 1. The two articles stay
//     valid and are not in the list for dexpireover, the one of spool 00 is marked expired;
//  3. the same again with -h1;
//  4. P.01 is back: exit status 0, no message, both are valid;
//  5. P.01 is empty again: dexpire -a -h1 -S 1, which the message names for a spool that was
//     emptied on purpose, marks both expired, without a message and with exit status 0.
//
// Fails on main before D-675: step 2 marks the two articles expired, with exit status 0.
func TestDexpireEmptySpool(t *testing.T) {
	for _, tc := range []struct{ name, dirs string }{
		{"plain", ""},
		{"spooldirs", "    spooldirs 3\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{
				SpoolCtl: "spool 00\n    keeptime 1h\nend\nspool 01\n    minfree 1m\n" + tc.dirs + "end\n" +
					"spool 02\n    minfree 1m\nend\n" +
					"metaspool m0\n    spool 00\nend\nmetaspool m1\n    spool 01\nend\nmetaspool m2\n    spool 02\nend\n" +
					"expire e2e.zero m0\nexpire e2e.one m1\nexpire e2e.two m2\n",
				Setup: func(tb testing.TB, s *Site) {
					for _, p := range []string{"P.01", "P.02"} {
						if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", p), 0o755); err != nil {
							tb.Fatal(err)
						}
					}
				},
			})
			news := filepath.Join(s.Dir, "spool", "news")
			kept := s.Inject(t, "e2e.one", 2)
			gone := s.Inject(t, "e2e.zero", 1)[0]
			s.Dicmd(t, "exit") // each connection would make a directory in P.01

			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range []string{"D.*", "P.02/D.*"} {
				dirs, _ := filepath.Glob(filepath.Join(news, p))
				if len(dirs) == 0 {
					t.Fatalf("test setup: no %s", p)
				}
				for _, d := range dirs {
					must(os.RemoveAll(d))
				}
			}
			must(os.Mkdir(filepath.Join(news, "D.00000001"), 0o755))
			must(os.Mkdir(filepath.Join(news, "D.00000002"), 0o755))
			unmount := func() {
				t.Helper()
				must(os.Rename(filepath.Join(news, "P.01"), filepath.Join(s.Dir, "disk")))
				must(os.Mkdir(filepath.Join(news, "P.01"), 0o755))
			}

			// run runs dexpire and checks its exit status, the number of messages and the records.
			run := func(status, messages int, ex, exGone string, args ...string) {
				t.Helper()
				out, err := s.TryRun("dexpire", args...)
				got := 0
				if e, ok := err.(*exec.ExitError); ok {
					got = e.ExitCode()
				} else if err != nil {
					t.Fatal(err)
				}
				if n := strings.Count(out, "is empty.  The history has articles"); got != status || n != messages {
					t.Errorf("dexpire %v: exit status %d, %d messages; want %d, %d\n%s", args, got, n, status, messages, out)
				}
				if messages > 0 && (!strings.Contains(out, "spool 1 (") || !strings.Contains(out, "dexpire -a -h1 -S 1\n")) {
					t.Errorf("dexpire %v: the message does not name spool 1 and what to run:\n%s", args, out)
				}
				for _, id := range kept {
					if e := unreadableDirHistoryEx(t, s, id); e != ex {
						t.Errorf("after dexpire %v: %s of spool 01 is %s, want %s\n%s", args, id, e, ex, out)
					}
				}
				if e := unreadableDirHistoryEx(t, s, gone); e != exGone {
					t.Errorf("after dexpire %v: %s of spool 00 is %s, want %s\n%s", args, gone, e, exGone, out)
				}
			}
			unmount()
			run(1, 1, "valid", "valid", "-n", "-h1")
			run(1, 1, "valid", "expired", "-a", "-o", "-O")
			lists, _ := filepath.Glob(filepath.Join(s.Dir, "*", "dexpover.dat"))
			more, _ := filepath.Glob(filepath.Join(s.Dir, "dexpover.dat"))
			if lists = append(lists, more...); len(lists) != 1 {
				t.Errorf("lists for dexpireover: %v, want one", lists)
			} else if fi, err := os.Stat(lists[0]); err != nil || fi.Size() != 8 {
				t.Errorf("the list for dexpireover is not one entry of 8 octets: %v, %v", fi, err)
			}
			run(1, 1, "valid", "expired", "-a", "-h1")

			must(os.RemoveAll(filepath.Join(news, "P.01")))
			must(os.Rename(filepath.Join(s.Dir, "disk"), filepath.Join(news, "P.01")))
			run(0, 0, "valid", "expired", "-a", "-h1")

			unmount()
			run(0, 0, "expired", "expired", "-a", "-h1", "-S", "1")
		})
	}
}

// TestDexpireSpoolNumberDecimal (D-675): the number of -S is a whole decimal number, as in
// dspool.ctl. Before, strtol() read it with base 0: "08" was spool 0, "010" and "0x08" spool 8,
// and of "8x" only the 8 was read. With the spools 00 and 08 empty, dexpire -a -h1 -S 08, which is
// meant for spool 8, marked the articles of spool 00 expired.
//
// 8, 08 and 0008, apart and attached, select spool 8. Anything else (and no argument at all) is
// refused with a message and exit status 1, before a spool is scanned: both records stay, and so
// does an A.* directory, which a run removes when it scans.
//
// Fails before the fix: refused input is taken, and "08" selects spool 0.
func TestDexpireSpoolNumberDecimal(t *testing.T) {
	// site has the spools 00 and 08, both empty, each with a record of one article
	site := func(t *testing.T) (s *Site, zero, eight string) {
		s = NewSite(t, SiteOptions{
			SpoolCtl: "spool 00\n    minfree 1m\nend\nspool 08\n    minfree 1m\nend\n" +
				"metaspool m0\n    spool 00\nend\nmetaspool m8\n    spool 08\nend\n" +
				"expire e2e.zero m0\nexpire e2e.eight m8\n",
			Setup: func(tb testing.TB, s *Site) {
				if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", "P.08"), 0o755); err != nil {
					tb.Fatal(err)
				}
			},
		})
		zero = s.Inject(t, "e2e.zero", 1)[0]
		eight = s.Inject(t, "e2e.eight", 1)[0]
		s.Dicmd(t, "exit")
		news := filepath.Join(s.Dir, "spool", "news")
		for _, p := range []string{"D.*", "P.08/D.*"} {
			dirs, _ := filepath.Glob(filepath.Join(news, p))
			if len(dirs) == 0 {
				t.Fatalf("test setup: no %s", p)
			}
			for _, d := range dirs {
				if err := os.RemoveAll(d); err != nil {
					t.Fatal(err)
				}
			}
		}
		return s, zero, eight
	}
	t.Run("refused", func(t *testing.T) {
		s, zero, eight := site(t)
		left := filepath.Join(s.Dir, "spool", "news", "P.08", "A.00000001")
		if err := os.Mkdir(left, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"-S", "0x08"}, {"-S0x08"}, {"-S", "8x"}, {"-S8x"}, {"-S", ""}, {"-S"},
			{"-S", "-1"}, {"-S-1"}, {"-S", " 8"}, {"-S", "+8"}, {"-S", "100"},
			{"-S", "99999999999999999999"},
		} {
			out, err := s.TryRun("dexpire", append([]string{"-a", "-h1"}, args...)...)
			if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 || !strings.Contains(out, "-S needs the number of a spool object") {
				t.Errorf("dexpire -a -h1 %q: %v, want exit status 1 and the message\n%s", args, err, out)
			}
			for _, id := range []string{zero, eight} {
				if ex := unreadableDirHistoryEx(t, s, id); ex != "valid" {
					t.Fatalf("after -a -h1 %q: %s is %s, want valid\n%s", args, id, ex, out)
				}
			}
			if _, err := os.Stat(left); err != nil {
				t.Fatalf("after -a -h1 %q: the spool was scanned: %v\n%s", args, err, out)
			}
		}
	})
	for _, args := range [][]string{{"-S", "8"}, {"-S8"}, {"-S", "08"}, {"-S08"}, {"-S", "0008"}, {"-S0008"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			s, zero, eight := site(t)
			out := s.Run(t, "dexpire", append([]string{"-a", "-h1"}, args...)...)
			if ex := unreadableDirHistoryEx(t, s, zero); ex != "valid" {
				t.Errorf("after -a -h1 %v: the article of spool 00 is %s, want valid\n%s", args, ex, out)
			}
			if ex := unreadableDirHistoryEx(t, s, eight); ex != "expired" {
				t.Errorf("after -a -h1 %v: the article of spool 08 is %s, want expired\n%s", args, ex, out)
			}
		})
	}
}

// TestDexpireEmptySpoolUnreadable (D-675): with spooldirs, one N.xx of a spool cannot be read
// (opendir() fails) and the others have no directory. The spool is not known to be empty, so
// dexpire does not say that it is. The records stay as they are.
//
// When the article lies below a readable N.xx, the message says that a directory could not be
// read and the exit status is 1. When it lies below the unreadable one, only the error for that
// directory is given and the exit status is 0, as for an unreadable spool directory
// (TestDexpireUnreadableSpoolDir).
//
// "readable" fails before the fix: the message says that the spool is empty. "unreadable" passes
// before and after.
func TestDexpireEmptySpoolUnreadable(t *testing.T) {
	so := preloadShim(t, "dirfail", dirFailSource)
	for _, tc := range []struct {
		name     string
		under    bool // the unreadable N.xx is the one of the article
		status   int
		messages int
	}{
		{"readable", false, 1, 1},
		{"unreadable", true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{
				SpoolCtl: "spool 01\n    minfree 1m\n    spooldirs 3\nend\nmetaspool m\n    spool 01\nend\nexpire * m\n",
				Setup: func(tb testing.TB, s *Site) {
					if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", "P.01"), 0o755); err != nil {
						tb.Fatal(err)
					}
				},
			})
			id := s.Inject(t, "e2e.test", 1)[0]
			s.Dicmd(t, "exit")
			p01 := filepath.Join(s.Dir, "spool", "news", "P.01")
			files, _ := filepath.Glob(filepath.Join(p01, "N.*", "D.*", "*"))
			if len(files) != 1 {
				t.Fatalf("test setup: files of the article: %v", files)
			}
			fail := filepath.Base(filepath.Dir(filepath.Dir(files[0]))) // the article's N.xx
			dirs, _ := filepath.Glob(filepath.Join(p01, "N.*", "D.*"))
			if !tc.under {
				// an N.xx without the article (two have a directory when a new ten
				// minutes began meanwhile)
				for _, n := range []string{"N.00", "N.01", "N.02"} {
					if n != fail {
						fail = n
						break
					}
				}
			}
			for _, d := range dirs {
				if err := os.RemoveAll(d); err != nil {
					t.Fatal(err)
				}
			}

			mark := filepath.Join(t.TempDir(), "dirfail")
			base := s.Env
			s.Env = dirFailEnv(base, so, mark, "open", fail)
			out, err := s.TryRun("dexpire", "-a", "-h1")
			s.Env = base
			if b, err := os.ReadFile(mark); err != nil || len(b) == 0 {
				t.Fatalf("the fault was never hit (%v):\n%s", err, out)
			}
			status := 0
			if e, ok := err.(*exec.ExitError); ok {
				status = e.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if status != tc.status {
				t.Errorf("dexpire -a -h1: exit status %d, want %d\n%s", status, tc.status, out)
			}
			if !strings.Contains(out, "Unable to scan directory") {
				t.Errorf("no error for the directory:\n%s", out)
			}
			if strings.Contains(out, "is empty.") {
				t.Errorf("dexpire says that a spool it could not read is empty:\n%s", out)
			}
			if n := strings.Count(out, "a directory of this spool could not be read"); n != tc.messages {
				t.Errorf("%d messages that a directory could not be read, want %d:\n%s", n, tc.messages, out)
			}
			if ex := unreadableDirHistoryEx(t, s, id); ex != "valid" {
				t.Errorf("the article is %s, want valid\n%s", ex, out)
			}
		})
	}
}

// TestDexpireEmptySpoolNotStored (D-675): the record of an article that was never stored has no
// spool number, size and offset. It is no sign of a missing disk: after dexpire -a -u it expires
// again, without a message. The site stores in spool 01 only, so spool 00 is empty.
//
// Records of spool 00 that may have a file stay protected: one with the spool number (100) and
// size and offset 0, and one without the number but with a size, as from before there were spool
// objects.
//
// Fails before the fix: the record stays valid, with the message for spool 0 and exit status 1.
func TestDexpireEmptySpoolNotStored(t *testing.T) {
	s := NewSite(t, SiteOptions{
		SpoolCtl: "spool 01\n    minfree 1m\nend\nmetaspool m\n    spool 01\nend\n" +
			"metaspool no\n    dontstore yes\nend\nexpire e2e.drop no\nexpire * m\n",
		Setup: func(tb testing.TB, s *Site) {
			if err := os.MkdirAll(filepath.Join(s.Dir, "spool", "news", "P.01"), 0o755); err != nil {
				tb.Fatal(err)
			}
		},
	})
	dropped := s.Inject(t, "e2e.drop", 1)[0]
	s.Dicmd(t, "exit")
	if ex := unreadableDirHistoryEx(t, s, dropped); ex != "expired" {
		t.Fatalf("test setup: the article that is not stored is %s", ex)
	}

	s.Run(t, "dexpire", "-a", "-u")
	if ex := unreadableDirHistoryEx(t, s, dropped); ex != "valid" {
		t.Fatalf("test setup: after -u it is %s", ex)
	}
	out, err := s.TryRun("dexpire", "-a", "-h1")
	if err != nil || strings.Contains(out, "is empty.") {
		t.Errorf("dexpire -a -h1: %v, want no message and exit status 0\n%s", err, out)
	}
	if ex := unreadableDirHistoryEx(t, s, dropped); ex != "expired" {
		t.Errorf("the article that was never stored is %s, want expired\n%s", ex, out)
	}

	// two records that may have a file in spool 00
	now := time.Now().Unix() / 60
	cmd := exec.Command(filepath.Join(s.Bin, "diload"), filepath.Join(s.Dir, "dhistory"))
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(fmt.Sprintf(
		"DUMP 11111111.22222222.0 gm=%d ex=100 boff=0 bsize=0\nDUMP 33333333.44444444.1 gm=%d ex=0 boff=0 bsize=500\n", now, now))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("diload: %v\n%s", err, b)
	}
	s.Run(t, "dexpire", "-a", "-u")
	out, err = s.TryRun("dexpire", "-a", "-h1", "-v2")
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 || !strings.Contains(out, "spool 0 (") {
		t.Errorf("dexpire -a -h1 with records of spool 00: %v, want the message and exit status 1\n%s", err, out)
	}
	if ex := unreadableDirHistoryEx(t, s, dropped); ex != "expired" {
		t.Errorf("the article that was never stored is %s, want expired\n%s", ex, out)
	}
	if n := strings.Count(out, "expiring history record"); n != 1 {
		t.Errorf("%d records expired, want 1 (the two that may have a file stay)\n%s", n, out)
	}
}
