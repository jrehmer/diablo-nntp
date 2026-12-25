package e2e

import (
	"fmt"
	"math"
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
// and a # in a path begins a comment in diablo.config. Go puts a # behind a name that is used
// twice, so white space gets names of its own.
func caseName(value string) string {
	return strings.NewReplacer("#", "hash", "\f", "FF", "\v", "VT", "\r", "CR").Replace(value)
}

func missingDirs(dirs []string) (gone []string) {
	for _, d := range dirs {
		if _, err := os.Stat(d); err != nil {
			gone = append(gone, filepath.Base(d))
		}
	}
	return gone
}

// refusedSpoolValue runs "dexpire -a -h0" with a value in dspool.ctl that it must refuse: it
// names the option, the value, the line and what is wrong (why) on stderr and in the log, its
// exit status is not 0, and no directory is gone.
func refusedSpoolValue(t *testing.T, s *Site, dirs []string, option, value string, line int, why string) {
	t.Helper()
	out, err := s.TryRun("dexpire", "-a", "-h0")
	if gone := missingDirs(dirs); len(gone) > 0 {
		t.Errorf("%s %s: dexpire removed %d of %d directories: %v", option, value, len(gone), len(dirs), gone)
	}
	want := fmt.Sprintf("dspool.ctl: Bad %s '%s' in line %d: %s", option, value, line, why)
	if log := generalLog(s); err == nil || !strings.Contains(out, want) || !strings.Contains(log, want) {
		t.Errorf("%s %s: dexpire must fail and say %q: %v\n%s\ngeneral.log:\n%s", option, value, want, err, out, log)
	}
}

// What the message says is wrong.
const (
	badSize    = "a size is a whole number, "
	badTime    = "a time is a whole number, "
	badOctal   = "a number with a 0 in front is octal"
	badLarge   = "the number is too large"
	badMinus   = "it is less than 0; for no limit, write 0"
	badNone    = "there is no number in it; for no limit, write 0"
	badBlank   = "a value has no blanks in it"
	hugeNumber = "99999999999999999999"
)

// TestSpoolCtlSizeRefused (D-581): a size in dspool.ctl (minfree and maxsize of a spool,
// maxsize of a metaspool) that is not a whole number, alone or with a unit that Diablo knows, is
// an error. Before, the digits in front and one letter counted and the rest was dropped without
// a message: "maxsize 2.5t" was 2 KB, and dexpire removed every directory but the newest.
func TestSpoolCtlSizeRefused(t *testing.T) {
	for _, tc := range []struct{ value, shown, why string }{
		{"2.5t", "2.5t", badSize},
		{"2,5t", "2,5t", badSize},
		{".5t", ".5t", badSize},
		{"2.0g", "2.0g", badSize},
		{"100x", "100x", badSize},
		{"100b", "100b", badSize},
		{"100mg", "100mg", badSize},
		{"100g;", "100g;", badSize},
		{"100,", "100,", badSize},
		{"50%", "50%", badSize},
		{"1e3g", "1e3g", badSize},
		{"2g500m", "2g500m", badSize},
		{"abc", "abc", badNone},
		{"-", "-", badNone},
		{"none", "none", badNone}, // this and the next were 0, no limit
		{"unlimited # comment", "unlimited", badNone},
		{"=100g", "=100g", badSize},
		{"#100g", "#100g", badSize},
		{"2.5t # comment", "2.5t", badSize},
		{"08g", "08g", badOctal}, // this was 0
		{"-1", "-1", badMinus},
		{"-5g", "-5g", badMinus},
		{"+4g", "+4g", badSize},
		// white space that does not end a word: this was -5 GB
		{"\f-5g", "\f-5g", badSize},
		{"\v-5g", "\v-5g", badSize},
		{"\f5g", "\f5g", badSize},
		{hugeNumber, hugeNumber, badLarge},
		// these were 100 KB, 500 KB and so on
		{"100 g", "100 g", badBlank},
		{"100 GiB # comment", "100 GiB", badBlank},
		{"100 gig", "100 gig", badBlank},
		{"100 gigs", "100 gigs", badBlank},
		{"500 GBytes", "500 GBytes", badBlank},
		{"100 g#limit", "100 g#limit", badBlank},
		{"100 g.", "100 g.", badBlank},
		{"100 .5t", "100 .5t", badBlank},
		{"100 000 000", "100 000", badBlank},
		{"100 the limit", "100 the", badBlank},
		{"1g 500m", "1g 500m", badBlank},
	} {
		t.Run(caseName(tc.value), func(t *testing.T) {
			s, dirs := spoolValueSite(t, "maxsize "+tc.value, "maxcross 10", 60, 40, 20)
			refusedSpoolValue(t, s, dirs, "maxsize", tc.shown, 2, tc.why)
			s, dirs = spoolValueSite(t, "minfree "+tc.value, "maxcross 10", 60, 40, 20)
			refusedSpoolValue(t, s, dirs, "minfree", tc.shown, 2, tc.why)
			s, dirs = spoolValueSite(t, "minfree 1k", "maxsize "+tc.value, 60, 40, 20)
			refusedSpoolValue(t, s, dirs, "maxsize", tc.shown, 5, tc.why)
		})
	}
}

// TestSpoolCtlSizeForms (D-581): what a size in dspool.ctl may look like, besides the
// suffixes of TestSpoolCtlSizeSuffix. These were right before, and still are.
func TestSpoolCtlSizeForms(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"0", "0"}, // no limit
		{"0 g", "0"},
		{"0 no limit", "0"},
		{"# no limit", "0"},
		{"#no limit", "0"},
		{"0x10g", "16.000G"},
		{"010g", "8.000G"},
		{"4GB", "4.000G"},
		{"4GiB", "4.000G"},
		{"4gig", "4.000G"},
		{"4GBytes", "4.000G"},
		{"4megabytes", "4.000M"},
		{"4kb", "4.000K"},
		{"4g   ", "4.000G"},
		{"4g\r", "4.000G"}, // a file with CR LF
		{"4g\t# not 2.5t", "4.000G"},
		{"4g#comment", "4.000G"},
		{"4g# 100", "4.000G"},
		{"4 # g", "4.000K"},
		{"4 /* g */", "4.000K"},
		{"4 KB", "4.000K"},
		{"4 k", "4.000K"},
		{"4g for text", "4.000G"},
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
// or with d, h or m. Before, "12.5d" was 5 days and 12 seconds, "2w" and "30 d" were 2 and 30
// seconds and "6months" 6 minutes, without a message; dexpire removed what was older.
func TestSpoolCtlKeeptimeRefused(t *testing.T) {
	const day = 24 * 60
	for _, tc := range []struct{ value, shown, why string }{
		{"12.5d", "12.5d", badTime},
		{"1d12.5h", "1d12.5h", badTime},
		{"1d12", "1d12", badTime},
		{"2w", "2w", badTime},
		{"1y", "1y", badTime},
		{"6months", "6months", badTime},
		{"6month", "6month", badTime},
		{"6mo", "6mo", badTime},
		{"1mon", "1mon", badTime},
		{"30d;", "30d;", badTime},
		{"abc", "abc", badNone},
		{"forever", "forever", badNone}, // this was 0, no limit
		{"#30d", "#30d", badTime},
		{"08d", "08d", badOctal}, // this was 0, no limit
		{"-1", "-1", badMinus},
		{"-5d", "-5d", badMinus},
		{"+30d", "+30d", badTime},
		{"\f-5d", "\f-5d", badTime},
		{"1d\f-5h", "1d\f-5h", badTime},
		{"1d+5h", "1d+5h", badTime},
		{hugeNumber, hugeNumber, badLarge},
		{"200000000000000d", "200000000000000d", badLarge},
		{"30 d", "30 d", badBlank},
		{"30 days.", "30 days.", badBlank},
		{"36 hrs", "36 hrs", badBlank},
		{"90 mins", "90 mins", badBlank},
		{"2 wks", "2 wks", badBlank},
		{"2 weeks # comment", "2 weeks", badBlank},
		{"14 days#c", "14 days#c", badBlank},
		{"14 days, news", "14 days,", badBlank},
		{"1d 12h", "1d 12h", badBlank},
	} {
		t.Run(caseName(tc.value), func(t *testing.T) {
			s, dirs := spoolValueSite(t, "keeptime "+tc.value, "maxcross 10", 7*day, 6*day, 20)
			refusedSpoolValue(t, s, dirs, "keeptime", tc.shown, 2, tc.why)
		})
	}
	// what was right before, and still is
	for _, tc := range []struct{ value, want string }{
		{"0", "0"},
		{"0 days", "0"},
		{"# forever", "0"},
		{"86400", "86400"},
		{"86400 # 1 d", "86400"},
		{"86400 s", "86400"},
		{"86400 seconds", "86400"},
		{"86400#comment", "86400"},
		{"30d", "2592000"},
		{"30d\r", "2592000"},
		{"30d# 5", "2592000"},
		{"30d for text", "2592000"},
		{"36H", "129600"},
		{"36hrs", "129600"},
		{"90m", "5400"},
		{"90mins", "5400"},
		{"90s", "90"},
		{"1d12h", "129600"},
		{"2h30m", "9000"},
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

// TestSpoolCtlKeeptimeLimit (D-581): the largest keeptime is the largest C long (on the systems
// Diablo runs on it is as large as an int of Go), also as the sum of several parts. One second
// more is refused. Before, the sum became negative, and dexpire removed what it could.
func TestSpoolCtlKeeptimeLimit(t *testing.T) {
	const limit, day, old = int64(math.MaxInt), 86400, 24 * 60
	for _, value := range []string{
		fmt.Sprintf("%d", limit),
		fmt.Sprintf("%ds", limit),
		fmt.Sprintf("%dd%ds", limit/day, limit%day),
		fmt.Sprintf("%ds8m8m63s", limit-1023),
	} {
		t.Run("is "+value, func(t *testing.T) {
			s, dirs := spoolValueSite(t, "keeptime "+value, "maxcross 10", 7*old, 6*old, 20)
			out, err := s.TryRun("dexpire", "-a", "-h0", "-d4")
			if gone := missingDirs(dirs); err != nil || len(gone) > 0 ||
				!strings.Contains(out, fmt.Sprintf("SPOOL keeptime : %d\n", limit)) {
				t.Errorf("keeptime %s: want %d seconds and no directory gone: %v, gone: %v\n%s", value, limit, err, gone, out)
			}
		})
	}
	for _, value := range []string{
		fmt.Sprintf("%d", uint64(limit)+1),
		fmt.Sprintf("%ds1s", limit),
		fmt.Sprintf("%dd", limit/day+1),
		fmt.Sprintf("%dd%ds", limit/day, limit%day+1),
		// each of the last three parts is lost when they are added to a double
		fmt.Sprintf("%ds8m8m64s", limit-1023),
	} {
		t.Run("above "+value, func(t *testing.T) {
			s, dirs := spoolValueSite(t, "keeptime "+value, "maxcross 10", 7*old, 6*old, 20)
			refusedSpoolValue(t, s, dirs, "keeptime", value, 2, badLarge)
		})
	}
}

// TestSpoolCtlMinusAfterAnyByte (D-581): whatever byte is in front of the minus of a size or
// keeptime, the value is refused. Before, strtol() skipped white space there and took the minus.
func TestSpoolCtlMinusAfterAnyByte(t *testing.T) {
	s, _ := spoolValueSite(t, "minfree 1k", "maxcross 10", 20)
	for _, line := range []string{"maxsize %s-5g", "keeptime %s-5d"} {
		for c := 1; c < 256; c++ {
			if c == '\n' {
				continue // the end of the line
			}
			opt := fmt.Sprintf(line, string([]byte{byte(c)}))
			s.WriteFile(t, "dspool.ctl", "spool 01\n    "+opt+"\nend\nmetaspool m\n    spool 01\nend\nexpire * m\n")
			if out, err := s.TryRun("dexpire", "-n", "-h0"); err == nil || !strings.Contains(out, "dspool.ctl: Bad ") {
				t.Errorf("%q is not refused: %v\n%s", opt, err, out)
			}
		}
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
