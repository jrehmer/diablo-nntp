package e2e

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// logFormatHead matches the head of a log line for each value of logformat in diablo.config:
// the time stamp, then for the syslog forms the host and "name[pid]:". The submatches of the
// syslog forms are the time, the host, the name and the pid.
var logFormatHead = map[string]*regexp.Regexp{
	"diablo":  regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3} `),
	"syslog":  regexp.MustCompile(`^((?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [ 123]\d \d\d:\d\d:\d\d) (\S+) ([A-Za-z0-9._-]*)\[(\d+)\]: `),
	"rfc3339": regexp.MustCompile(`^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}[+-]\d\d:\d\d) (\S+) ([A-Za-z0-9._-]*)\[(\d+)\]: `),
}

// logFormatHost is the host name a syslog-style line carries: the name of this host up to
// its first dot.
func logFormatHost(t *testing.T) string {
	t.Helper()
	h, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	h, _, _ = strings.Cut(h, ".")
	return h
}

// logFormatZone is the time zone the test runs diablo and djoblog in: a fixed POSIX zone
// five and a half hours east of UTC, with no daylight saving time, so the offset is not
// +00:00 on a host that runs in UTC. logFormatWest is a zone west of UTC for one more djoblog
// run in the rfc3339 form.
var (
	logFormatZone = struct {
		tz, off string
		loc     *time.Location
	}{"TZ=XXX-5:30", "+05:30", time.FixedZone("XXX", 5*3600+30*60)}
	logFormatWest = struct {
		tz, off string
		loc     *time.Location
	}{"TZ=YYY+3:30", "-03:30", time.FixedZone("YYY", -(3*3600 + 30*60))}
)

// logFormatCheck checks every line of the log file against the format: for the syslog forms
// the host, the name (want) and a time within ten minutes of now in the zone loc; for rfc3339
// also the offset from UTC (off).
func logFormatCheck(t *testing.T, file, format, want string, loc *time.Location, off string) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSuffix(string(b), "\n")
	if text == "" {
		t.Fatalf("%s is empty", file)
	}
	host := logFormatHost(t)
	now := time.Now().In(loc)
	for _, line := range strings.Split(text, "\n") {
		m := logFormatHead[format].FindStringSubmatch(line)
		if m == nil {
			t.Errorf("%s: line not in the %s format: %q", filepath.Base(file), format, line)
			continue
		}
		if format == "diablo" {
			continue
		}
		if m[2] != host || m[3] != want || m[4] == "0" {
			t.Errorf("%s: host %q, name %q, pid %s; want %q, %q and a pid: %q",
				filepath.Base(file), m[2], m[3], m[4], host, want, line)
		}
		ok := false
		if format == "syslog" {
			// The line has no year: it is one of the last ten minutes (or the next one)
			// written in the syslog form, across the end of a year too.
			for d := -10 * time.Minute; d <= time.Minute && !ok; d += time.Second {
				ok = now.Add(d).Format("Jan _2 15:04:05") == m[1]
			}
		} else {
			at, err := time.Parse(time.RFC3339Nano, m[1])
			ok = err == nil && at.Sub(now).Abs() <= 10*time.Minute && strings.HasSuffix(m[1], off)
		}
		if !ok {
			t.Errorf("%s: time %q is not now (%s, offset %s): %q", filepath.Base(file), m[1],
				now.Format(time.RFC3339), off, line)
		}
	}
}

// TestLogFormat: logformat in diablo.config sets how each line of the logs diablo writes
// itself begins: the general log, the incoming log, and djoblog's job log. Without the
// option (and with "diablo") the lines keep the old time stamp; "syslog" writes
// "Dec 16 05:03:07 host diablo[pid]: " (RFC 3164) and "rfc3339"
// "2026-12-16T05:03:07.123456+05:30 host diablo[pid]: ", in the local time of the fixed zone
// the test sets (and, for djoblog, of one west of UTC). Before the option existed, diablo
// refused to start with "logformat" in diablo.config.
func TestLogFormat(t *testing.T) {
	for _, format := range []string{"", "diablo", "syslog", "rfc3339"} {
		name := format
		if name == "" {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			conf := map[string]string{}
			want := format
			if format == "" {
				want = "diablo"
			} else {
				conf["logformat"] = format
			}
			z := logFormatZone
			s := NewSite(t, SiteOptions{Config: conf, Env: []string{z.tz}})
			s.Env = append(s.Env, z.tz) // for djoblog

			p := s.Peer(t)
			id := msgID(t)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(newArticle(id, "e2e.test", "log format", "body")))
			p.ExpectStatus(235, "IHAVE article")
			p.ExpectCmd(205, "QUIT")

			incoming := filepath.Join(s.Dir, "log", "incoming.log")
			testkit.WaitFor(t, testkit.Deadline(), "the article in incoming.log", func() bool {
				b, _ := os.ReadFile(incoming)
				return strings.Contains(string(b), id)
			})
			general := filepath.Join(s.Dir, "log", "general.log")
			testkit.WaitFor(t, testkit.Deadline(), "the connection's end in general.log", func() bool {
				return strings.Contains(generalLog(s), " secs=")
			})

			if out, rc := djobRun(t, s, "fmtjob", "echo", "job line"); rc != 0 {
				t.Fatalf("djoblog: exit status %d\n%s", rc, out)
			}

			logFormatCheck(t, general, want, "diablo", z.loc, z.off)
			logFormatCheck(t, incoming, want, "diablo", z.loc, z.off) // the incoming log takes diablo's name
			logFormatCheck(t, filepath.Join(s.Dir, "log", "fmtjob.log"), want, "fmtjob", z.loc, z.off)

			if format == "rfc3339" {
				// a negative offset, with its half hour
				w := logFormatWest
				s.Env = append(s.Env, w.tz) // the last TZ wins
				if out, rc := djobRun(t, s, "westjob", "echo", "job line"); rc != 0 {
					t.Fatalf("djoblog: exit status %d\n%s", rc, out)
				}
				logFormatCheck(t, filepath.Join(s.Dir, "log", "westjob.log"), want, "westjob", w.loc, w.off)

				// an offset with seconds, which RFC 3339 cannot write: the time is in UTC
				s.Env = append(s.Env, "TZ=ZZZ-5:30:30")
				if out, rc := djobRun(t, s, "secjob", "echo", "job line"); rc != 0 {
					t.Fatalf("djoblog: exit status %d\n%s", rc, out)
				}
				logFormatCheck(t, filepath.Join(s.Dir, "log", "secjob.log"), want, "secjob", time.UTC, "+00:00")
			}
			if format == "syslog" {
				// A job name too long for the line head: the name is cut to 255 letters,
				// and the line keeps its time, host, pid and text.
				job := strings.Repeat("j", 600)
				file := filepath.Join(t.TempDir(), "long.log")
				if out, rc := djobRun(t, s, "-f", file, job, "echo", "job line"); rc != 0 {
					t.Fatalf("djoblog: exit status %d\n%s", rc, out)
				}
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				head := regexp.MustCompile(`^(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [ 123]\d \d\d:\d\d:\d\d ` +
					regexp.QuoteMeta(logFormatHost(t)) + ` j{255}\[[1-9]\d*\]: (.*)$`)
				var texts []string
				for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
					m := head.FindStringSubmatch(line)
					if m == nil {
						t.Errorf("long job name: line not time, host, 255 letters, [pid]: text: %.120q", line)
						continue
					}
					texts = append(texts, m[1])
				}
				if got := strings.Join(texts, "|"); got != "BEGIN echo job line|job line|END (exit status 0)" {
					t.Errorf("long job name: texts %q", texts)
				}
			}
		})
	}
}

// logFormatClockSource is an LD_PRELOAD library whose gettimeofday() returns the time in
// LOGFMT_NOW (seconds since 1970, UTC), with 123456 microseconds. The struct is the 64-bit
// struct timeval; the header is left out so that the definition does not clash with its
// declaration, which differs between systems.
const logFormatClockSource = `#include <stdlib.h>

struct shim_timeval { long tv_sec; long tv_usec; };

int
gettimeofday(struct shim_timeval *tv, void *tz)
{
    const char *s = getenv("LOGFMT_NOW");

    (void)tz;
    if (tv != NULL) {
	tv->tv_sec = s ? atol(s) : 0;
	tv->tv_usec = 123456;
    }
    return 0;
}
`

// TestLogFormatYearEnd: the time and the UTC offset across the end of a year, with the clock
// set (LD_PRELOAD) to a few minutes before or after midnight UTC on New Year: the local date is
// in the other year. A zone more than a day east of UTC (TZ=XXX-24:30) has a local date two days
// after the UTC date; its offset cannot be written in RFC 3339, so the time is in UTC. Before,
// the offset was computed for one day across a year change, and that zone gave +00:30 on a time
// a day late.
func TestLogFormatYearEnd(t *testing.T) {
	so := preloadShim(t, "logfmtclock", logFormatClockSource)
	host := logFormatHost(t)
	before := time.Date(2026, 12, 31, 23, 45, 0, 0, time.UTC).Unix()
	after := time.Date(2027, 1, 1, 0, 15, 0, 0, time.UTC).Unix()
	for _, c := range []struct {
		format, tz string
		now        int64
		want       string
	}{
		{"rfc3339", "TZ=XXX-5:30", before, "2027-01-01T05:15:00.123456+05:30"},
		{"rfc3339", "TZ=XXX+5:30", after, "2026-12-31T18:45:00.123456-05:30"},
		{"rfc3339", "TZ=XXX-24:30", before, "2026-12-31T23:45:00.123456+00:00"},
		{"rfc3339", "TZ=XXX+24:30", after, "2027-01-01T00:15:00.123456+00:00"},
		{"syslog", "TZ=XXX-5:30", before, "Jan  1 05:15:00 " + host},
		{"syslog", "TZ=XXX+5:30", after, "Dec 31 18:45:00 " + host},
	} {
		t.Run(c.format+"_"+strings.TrimPrefix(c.tz, "TZ="), func(t *testing.T) {
			s := NewSite(t, SiteOptions{Config: map[string]string{"logformat": c.format}, NoStart: true})
			s.Env = append(s.Env, c.tz, lockFaultEnv(so), "LOGFMT_NOW="+strconv.FormatInt(c.now, 10))
			if out, rc := djobRun(t, s, "yearjob", "true"); rc != 0 {
				t.Fatalf("djoblog: exit status %d\n%s", rc, out)
			}
			b, err := os.ReadFile(filepath.Join(s.Dir, "log", "yearjob.log"))
			if err != nil {
				t.Fatal(err)
			}
			text := strings.TrimSuffix(string(b), "\n")
			want := c.want
			if c.format == "rfc3339" {
				want += " " + host
			}
			head := regexp.MustCompile(`^` + regexp.QuoteMeta(want) + ` yearjob\[[1-9]\d*\]: `)
			for _, line := range strings.Split(text, "\n") {
				if !head.MatchString(line) {
					t.Errorf("line %q does not start with %q", line, want)
				}
			}
		})
	}
}

// TestLogFormatBad: a logformat value other than diablo, syslog or rfc3339 is a fatal
// diablo.config error, as any bad value; the message names the values.
func TestLogFormatBad(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"logformat": "rfc5424"}, NoStart: true})
	out, err := s.TryRun("dpath", "log")
	if err == nil {
		t.Fatalf("dpath accepted logformat rfc5424:\n%s", out)
	}
	if !strings.Contains(out, "logformat must be diablo, syslog or rfc3339: rfc5424") {
		t.Errorf("output does not name the values:\n%s", out)
	}
}
