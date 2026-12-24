package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// spoolValueSite makes a site that is not started, with spool 01 and the options spoolOpt in
// it and metaOpt in its metaspool. Spool 01 has three directories of 64 KB each, ages (in
// minutes) old. It returns the site and the paths of the directories.
func spoolValueSite(t *testing.T, spoolOpt, metaOpt string, ages ...int64) (*Site, []string) {
	t.Helper()
	now := time.Now().Unix() / 60
	var dirs []string
	s := NewSite(t, SiteOptions{
		NoStart:  true,
		SpoolCtl: "spool 01\n    " + spoolOpt + "\nend\nmetaspool m\n    " + metaOpt + "\n    spool 01\nend\nexpire * m\n",
		Setup: func(tb testing.TB, s *Site) {
			for _, age := range ages {
				d := filepath.Join(s.Dir, "spool", "news", "P.01", fmt.Sprintf("D.%08x", now-age))
				if err := os.MkdirAll(d, 0o755); err != nil {
					tb.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "B.0000"), make([]byte, 64<<10), 0o644); err != nil {
					tb.Fatal(err)
				}
				dirs = append(dirs, d)
			}
		},
	})
	return s, dirs
}

// caseName is value as the name of a subtest. NewSite names the site's directory after the test,
// and a # in a path begins a comment in diablo.config.
func caseName(value string) string { return strings.ReplaceAll(value, "#", "hash") }

func missingDirs(dirs []string) (gone []string) {
	for _, d := range dirs {
		if _, err := os.Stat(d); err != nil {
			gone = append(gone, filepath.Base(d))
		}
	}
	return gone
}

// refusedSpoolValue runs "dexpire -a -h0" with a value in dspool.ctl that it must refuse: it
// names the option, the value and the line on stderr and in the log, its exit status is not 0,
// and no directory is gone.
func refusedSpoolValue(t *testing.T, s *Site, dirs []string, option, value string, line int) {
	t.Helper()
	out, err := s.TryRun("dexpire", "-a", "-h0")
	if gone := missingDirs(dirs); len(gone) > 0 {
		t.Errorf("%s %s: dexpire removed %d of %d directories: %v", option, value, len(gone), len(dirs), gone)
	}
	want := fmt.Sprintf("dspool.ctl: Bad %s '%s' in line %d: ", option, value, line)
	if log := generalLog(s); err == nil || !strings.Contains(out, want) || !strings.Contains(log, want) {
		t.Errorf("%s %s: dexpire must fail and say %q: %v\n%s\ngeneral.log:\n%s", option, value, want, err, out, log)
	}
}

// TestSpoolCtlSizeRefused (D-581): a size in dspool.ctl (minfree and maxsize of a spool,
// maxsize of a metaspool) that is not a whole number with a suffix that Diablo knows is an
// error. Before, the digits in front counted and the rest was dropped without a message:
// "maxsize 2.5t" was 2 KB, and dexpire removed every directory but the newest.
func TestSpoolCtlSizeRefused(t *testing.T) {
	for _, tc := range []struct{ value, shown string }{
		{"2.5t", "2.5t"},
		{"2,5t", "2,5t"},
		{".5t", ".5t"},
		{"100x", "100x"},
		{"100b", "100b"},
		{"50%", "50%"},
		{"1e3g", "1e3g"},
		{"2g500m", "2g500m"},
		{"08g", "08g"}, // a 0 in front means octal, as for strtol(): this was 0
		{"-5g", "-5g"},
		{"99999999999999999999", "99999999999999999999"},
		{"abc", "abc"},
		{"# 100g", "#"},
		{"2.5t # comment", "2.5t"},
		// this was 100 KB
		{"100 g", "100 g"},
		{"100 GiB # comment", "100 GiB"},
	} {
		t.Run(caseName(tc.value), func(t *testing.T) {
			s, dirs := spoolValueSite(t, "maxsize "+tc.value, "maxcross 10", 60, 40, 20)
			refusedSpoolValue(t, s, dirs, "maxsize", tc.shown, 2)
			s, dirs = spoolValueSite(t, "minfree "+tc.value, "maxcross 10", 60, 40, 20)
			refusedSpoolValue(t, s, dirs, "minfree", tc.shown, 2)
			s, dirs = spoolValueSite(t, "minfree 1k", "maxsize "+tc.value, 60, 40, 20)
			refusedSpoolValue(t, s, dirs, "maxsize", tc.shown, 5)
		})
	}
}

// TestSpoolCtlSizeForms (D-581): what a size in dspool.ctl may look like, besides the
// suffixes of TestSpoolCtlSizeSuffix. These were right before, and still are.
func TestSpoolCtlSizeForms(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"0", "0"}, // no limit
		{"+4g", "4.000G"},
		{"0x10g", "16.000G"},
		{"010g", "8.000G"},
		{"4GB", "4.000G"},
		{"4GiB", "4.000G"},
		{"4gig", "4.000G"},
		{"4kb", "4.000K"},
		{"4g   ", "4.000G"},
		{"4g\t# not 2.5t", "4.000G"},
		{"4g#comment", "4.000G"},
		{"4 # g", "4.000K"},
		{"4 KB", "4.000K"},
		{"4 the limit", "4.000K"},
		{"4g m", "4.000G"},
	} {
		t.Run(caseName(tc.value), func(t *testing.T) {
			s, _ := spoolValueSite(t, "minfree "+tc.value+"\n    maxsize "+tc.value, "maxsize "+tc.value, 20)
			out, err := s.TryRun("dexpire", "-n", "-h0", "-d4")
			if err != nil {
				t.Errorf("size %s: dexpire -n -h0 -d4: %v\n%s", tc.value, err, out)
			}
			for _, key := range []string{"SPOOL minfree  : ", "SPOOL maxsize  : ", "meta maxsize: "} {
				if !strings.Contains(out, key+tc.want+"\n") {
					t.Errorf("size %s: want line %q in the dump\n%s", tc.value, key+tc.want, out)
				}
			}
		})
	}
}

// TestSpoolCtlSizeRefusedByAll (D-581): diablo does not start with such a size. When it comes
// into the file while diablo runs, diablo keeps the configuration it has, logs why, and goes on
// storing articles; every tool that reads the file stops.
func TestSpoolCtlSizeRefusedByAll(t *testing.T) {
	bad := "spool 00\n    maxsize 2.5t\nend\nmetaspool trad\n    spool 00\nend\nexpire * trad\n"
	want := "dspool.ctl: Bad maxsize '2.5t' in line 2: "

	t.Run("start", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true, SpoolCtl: bad})
		out, err := s.TryRun("diablo", "-d", "-p", PathHost, "-h", PathHost, "-P", s.Addr, "server")
		if log := generalLog(s); err == nil || !strings.Contains(out, want) || !strings.Contains(log, want) {
			t.Errorf("diablo must not start, and say %q: %v\n%s\ngeneral.log:\n%s", want, err, out, log)
		}
	})
	t.Run("running", func(t *testing.T) {
		if testing.Short() {
			t.Skip("waits for diablo's once-a-minute dspool.ctl check")
		}
		s := NewSite(t, SiteOptions{})
		store := func(subject string) string {
			id := msgID(t)
			p := s.Peer(t)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(newArticle(id, "e2e.test", subject, "body")))
			p.ExpectStatus(235, "IHAVE "+subject)
			p.ExpectCmd(223, "STAT %s", id)
			p.ExpectCmd(205, "QUIT")
			return id
		}
		id := store("before the change")
		s.WriteFile(t, "dspool.ctl", bad)
		ctl := filepath.Join(s.Dir, "dspool.ctl")
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(ctl, future, future); err != nil { // a new time even within the same second
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"dexpire", "-a", "-h0"},
			{"dcancel", "-h"},
			{"dreadart", id},
			{"dfeedtest", "-X", "-n", "e2e.test"},
			{"diloadfromspool", "-Q", "-a"},
			{"dspoolrefeed", "-o", "out"},
			{"didump", "-v", "dhistory"},
			{"dilookup", id},
		} {
			if out, err := s.TryRun(args[0], args[1:]...); err == nil || !strings.Contains(out, want) {
				t.Errorf("%v must fail and say %q: %v\n%s", args, want, err, out)
			}
		}
		// the tools write to the same log: this line is only diablo's
		testkit.WaitFor(t, 75*time.Second, "diablo to refuse the changed dspool.ctl", func() bool {
			return strings.Contains(generalLog(s), "keeping the old spool configuration")
		})
		// diablo looks at the log file before this line, too: see TestSpoolCtlErrorNamesFile
		if log := generalLog(s); !strings.Contains(log, ctl+": not reloaded because of the error above") {
			t.Errorf("the refusal must name %s\n%s", ctl, log)
		}
		store("after the change")
		select {
		case <-s.Proc.Done():
			t.Errorf("diablo ended\n%s", generalLog(s))
		default:
		}
	})
}

// TestSpoolCtlKeeptimeRefused (D-581): the keeptime of a spool is a whole number too, in seconds
// or with d, h or m. Before, "12.5d" was 5 days and 12 seconds, and "2w" and "30 d" were 2 and
// 30 seconds, without a message; dexpire removed what was older.
func TestSpoolCtlKeeptimeRefused(t *testing.T) {
	const day = 24 * 60
	for _, tc := range []struct{ value, shown string }{
		{"12.5d", "12.5d"},
		{"2w", "2w"},
		{"1y", "1y"},
		{"08d", "08d"}, // this was 0, no limit
		{"abc", "abc"},
		{"30 d", "30 d"},
		{"2 weeks # comment", "2 weeks"},
	} {
		t.Run(caseName(tc.value), func(t *testing.T) {
			s, dirs := spoolValueSite(t, "keeptime "+tc.value, "maxcross 10", 7*day, 6*day, 20)
			refusedSpoolValue(t, s, dirs, "keeptime", tc.shown, 2)
		})
	}
	// what was right before, and still is
	for _, tc := range []struct{ value, want string }{
		{"0", "0"},
		{"86400", "86400"},
		{"86400 # 1 d", "86400"},
		{"86400 s", "86400"},
		{"86400#comment", "86400"},
		{"30d", "2592000"},
		{"36H", "129600"},
		{"90m", "5400"},
		{"90s", "90"},
		{"1d12h", "129600"},
		{"30days", "2592000"},
	} {
		t.Run(caseName(tc.value), func(t *testing.T) {
			s, _ := spoolValueSite(t, "keeptime "+tc.value, "maxcross 10", 20)
			out, err := s.TryRun("dexpire", "-n", "-h0", "-d4")
			if err != nil || !strings.Contains(out, "SPOOL keeptime : "+tc.want+"\n") {
				t.Errorf("keeptime %s: want %s seconds: %v\n%s", tc.value, tc.want, err, out)
			}
		})
	}
}

// TestSpoolCtlErrorNamesFile (D-581): the errors in dspool.ctl name dspool.ctl. A program looks
// at the log file before its first line, and that wrote the name of the log file over the path in
// the message: "<path_log>/general.log: Unknown spool option 'minfre' in line 2".
func TestSpoolCtlErrorNamesFile(t *testing.T) {
	for _, tc := range []struct{ name, ctl, want string }{
		{"option", "spool 00\n    minfre 1m\nend\n", "Unknown spool option 'minfre' in line 2"},
		{"definition", "spooool 00\n", "Unknown definition 'spooool' in line 1"},
		{"spool", "spool 00\nend\nmetaspool m\n    spool 07\nend\n", "Unknown spool '7' in line 4"},
		{"metaspool", "metaspool m\nend\n", "No spools defined for metaspool 'm'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, SpoolCtl: tc.ctl})
			out, err := s.TryRun("dexpire", "-n", "-h0")
			want := filepath.Join(s.Dir, "dspool.ctl") + ": " + tc.want
			if log := generalLog(s); err == nil || !strings.Contains(log, want) {
				t.Errorf("dexpire must fail and log %q: %v\n%s\ngeneral.log:\n%s", want, err, out, log)
			}
		})
	}
}
