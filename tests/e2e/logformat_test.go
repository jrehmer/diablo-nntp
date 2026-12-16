package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// logFormatHead matches the head of a log line for each value of logformat in diablo.config:
// the time stamp, then for the syslog forms the host and "name[pid]:". The submatches of the
// syslog forms are the time, the host, the name and the pid; those of the diablo form the
// time and the field after it ("diablo:", "job[pid]:", or empty for a log with no name).
var logFormatHead = map[string]*regexp.Regexp{
	"diablo":  regexp.MustCompile(`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}) (\S*) `),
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
// +00:00 on a host that runs in UTC. logFormatWest is a zone west of UTC, and logFormatUTC
// UTC itself, for more djoblog runs in the rfc3339 form.
type logFormatTZ struct {
	tz  string
	loc *time.Location
}

var (
	logFormatZone = logFormatTZ{"TZ=XXX-5:30", time.FixedZone("XXX", 5*3600+30*60)}
	logFormatWest = logFormatTZ{"TZ=YYY+3:30", time.FixedZone("YYY", -(3*3600 + 30*60))}
	logFormatUTC  = logFormatTZ{"TZ=UTC0", time.UTC}
)

// logFormatSysOffset is the offset from UTC the system gives for the zone: "date +%z" run with
// it (+hhmm), written +hh:mm as in RFC 3339.
func logFormatSysOffset(t *testing.T, z logFormatTZ) string {
	t.Helper()
	cmd := exec.Command("date", "+%z")
	cmd.Env = append(os.Environ(), z.tz)
	out, err := cmd.Output()
	o := strings.TrimSpace(string(out))
	if err != nil || len(o) != 5 {
		t.Fatalf("%s date +%%z: %q, %v", z.tz, o, err)
	}
	return o[:3] + ":" + o[3:]
}

// logFormatCheck checks every line of the log file against the format: a time within ten
// minutes of now in the zone loc; for the diablo form the field after the time, which must
// match the regexp field whole; for the syslog forms the host and the name (want); for
// rfc3339 also the offset from UTC (off).
func logFormatCheck(t *testing.T, file, format, want, field string, loc *time.Location, off string) {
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
			at, err := time.ParseInLocation("2006-01-02 15:04:05.000", m[1], loc)
			if !regexp.MustCompile(`^(?:` + field + `)$`).MatchString(m[2]) ||
				err != nil || at.Sub(now).Abs() > 10*time.Minute {
				t.Errorf("%s: time %q, field %q; want now (%s) and %q: %q", filepath.Base(file),
					m[1], m[2], now.Format(time.RFC3339), field, line)
			}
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
// the test sets (and, for djoblog, of one west of UTC and of UTC), with the offset the
// system's "date +%z" gives. A djoblog job name too long for the line head is cut, and the
// line keeps its pid and text. Before the option existed, diablo refused to start with
// "logformat" in diablo.config.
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

			off := logFormatSysOffset(t, z)
			// In the diablo form the general log has "diablo:", the incoming log no name
			// (an empty field) and djoblog "job[pid]:"; the syslog forms give the incoming
			// log diablo's name.
			logFormatCheck(t, general, want, "diablo", `diablo:`, z.loc, off)
			logFormatCheck(t, incoming, want, "diablo", ``, z.loc, off)
			logFormatCheck(t, filepath.Join(s.Dir, "log", "fmtjob.log"), want, "fmtjob", `fmtjob\[[1-9]\d*\]:`, z.loc, off)

			if format == "rfc3339" {
				// a zone west of UTC, with its half hour, and UTC itself: the offset is
				// the one the system gives
				for _, c := range []struct {
					job string
					z   logFormatTZ
				}{{"westjob", logFormatWest}, {"utcjob", logFormatUTC}} {
					s.Env = append(s.Env, c.z.tz) // the last TZ wins
					if out, rc := djobRun(t, s, c.job, "echo", "job line"); rc != 0 {
						t.Fatalf("djoblog: exit status %d\n%s", rc, out)
					}
					logFormatCheck(t, filepath.Join(s.Dir, "log", c.job+".log"), want, c.job, ``, c.z.loc,
						logFormatSysOffset(t, c.z))
				}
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
