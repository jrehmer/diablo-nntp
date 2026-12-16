package e2e

import (
	"os"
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

// logFormatCheck checks every line of the log file against the format: for the syslog forms
// the host, the name (want) and a time within ten minutes of now, which for rfc3339 also
// checks the offset from UTC.
func logFormatCheck(t *testing.T, file, format, want string) {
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
	now := time.Now()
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
		var at time.Time
		if format == "syslog" {
			at, err = time.ParseInLocation("Jan _2 15:04:05", m[1], time.Local)
			at = at.AddDate(now.Year(), 0, 0) // the line has no year
		} else {
			at, err = time.Parse(time.RFC3339Nano, m[1])
		}
		if err != nil || at.Sub(now).Abs() > 10*time.Minute {
			t.Errorf("%s: time %q is not now (%v, err %v): %q", filepath.Base(file), m[1], now, err, line)
		}
	}
}

// TestLogFormat: logformat in diablo.config sets how each line of the logs diablo writes
// itself begins: the general log, the incoming log, and djoblog's job log. Without the
// option (and with "diablo") the lines keep the old time stamp; "syslog" writes
// "Dec 16 05:03:07 host diablo[pid]: " (RFC 3164) and "rfc3339"
// "2026-12-16T05:03:07.123456-06:00 host diablo[pid]: ". Before the option existed, diablo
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
			s := NewSite(t, SiteOptions{Config: conf})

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

			logFormatCheck(t, general, want, "diablo")
			logFormatCheck(t, incoming, want, "diablo") // the incoming log takes diablo's name
			logFormatCheck(t, filepath.Join(s.Dir, "log", "fmtjob.log"), want, "fmtjob")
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
