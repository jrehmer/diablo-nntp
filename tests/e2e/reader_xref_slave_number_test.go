package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/client"
)

// TestReaderXrefSlaveNumber: RFC 5536 section 3.2.14 permits implementation-
// specific article locators. This reader maps them to numeric article numbers;
// an entry it cannot map to a positive decimal number must not allocate a
// number or change the group's range. The protocol may accept the article
// without that group or refuse the article;
// the test checks the shared invariant rather than prescribing that policy.
// This exercises dreaderd's readerxrefslavehost path, separate from diablo's
// feederxrefsync NX handling.
func TestReaderXrefSlaveNumber(t *testing.T) {
	for _, c := range []struct {
		name, number string
	}{
		{"zero", "0"},
		{"negative", "-5"},
		{"alphabetic", "abc"},
		{"negative overflow", "-9223372036854775809"},
		{"positive overflow", "9223372036854775808"},
		{"leading plus", "+12"},
		{"trailing text", "12junk"},
		{"empty", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Config: map[string]string{"readerxrefslavehost": PathHost},
			})
			valid := func(number string) string {
				id := msgID(t)
				art := append([]string{"Xref: " + PathHost + " e2e.test:" + number},
					newArticle(id, "e2e.test", "valid "+number, "body")...)
				feedReader(t, s, st, "e2e.test", art)
				return id
			}
			first := valid("1")

			id := msgID(t)
			art := append([]string{"Xref: " + PathHost + " e2e.test:" + c.number},
				newArticle(id, "e2e.test", "invalid "+c.name, "body")...)
			p := s.dialFrom(t, PeerIP)
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(art))
			line, err := p.ReadLine()
			if err != nil {
				t.Fatalf("IHAVE with Xref number %q: %v", c.number, err)
			}
			code, err := client.ParseCode(line)
			if err != nil || code != 235 && code != 437 {
				t.Errorf("IHAVE with Xref number %q: %q, want 235 or 437", c.number, line)
			}
			p.ExpectCmd(205, "QUIT")

			last := valid("2")
			r := s.Reader(t)
			if line := r.ExpectCmd(211, "GROUP e2e.test"); !strings.HasPrefix(line, "211 2 1 2 ") {
				t.Errorf("GROUP after Xref number %q: %q, want range 1-2", c.number, line)
			}
			r.ExpectCmd(224, "OVER 1-12")
			rows := r.ReadDotLines()
			if len(rows) != 2 || !strings.HasPrefix(rows[0], "1\t") ||
				!strings.Contains(rows[0], "\t"+first+"\t") ||
				!strings.HasPrefix(rows[1], "2\t") ||
				!strings.Contains(rows[1], "\t"+last+"\t") {
				t.Errorf("OVER after Xref number %q: %q, want only articles 1 and 2", c.number, rows)
			}
			r.ExpectCmd(205, "QUIT")
		})
	}
}

// A TAB after a valid locator ends its number, even when another group follows.
func TestReaderXrefSlaveNumberTabSeparator(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "e2e.other"},
		Config: map[string]string{"readerxrefslavehost": PathHost},
	})
	id := msgID(t)
	art := append([]string{"Xref: " + PathHost + " e2e.test:7\te2e.other:8"},
		newArticle(id, "e2e.test,e2e.other", "tab-separated Xref", "body")...)
	feedReader(t, s, st, "e2e.test", art)

	r := s.Reader(t)
	if line := r.ExpectCmd(211, "GROUP e2e.test"); !strings.HasPrefix(line, "211 7 1 7 ") {
		t.Errorf("GROUP e2e.test: %q, want article 7", line)
	}
	r.ExpectCmd(224, "OVER 7")
	rows := r.ReadDotLines()
	if len(rows) != 1 || !strings.HasPrefix(rows[0], "7\t") ||
		!strings.Contains(rows[0], "\t"+id+"\t") {
		t.Errorf("OVER 7: %q, want article 7 with %s", rows, id)
	}
	r.ExpectCmd(205, "QUIT")
}

// D-431: a fold may precede any location in Xref (RFC 5536 section 3.2.14).
// A 235 by itself does not mean the reader filed the article in either group.
func TestReaderXrefSlaveFolded(t *testing.T) {
	const host = "Xref: " + PathHost
	t.Run("no-location", func(t *testing.T) {
		st, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool,
			Config: map[string]string{"readerxrefslavehost": PathHost}})
		for _, xref := range [][]string{
			{host},
			{host + ".other", "\te2e.test:7"},
			{host, "\te2e.test:7bad"},
		} {
			art := append(xref, newArticle(msgID(t), "e2e.test", "no valid location", "body")...)
			feedReader(t, s, st, "e2e.test", art)
		}
		r := s.Reader(t)
		defer r.ExpectCmd(205, "QUIT")
		if line := r.ExpectCmd(211, "GROUP e2e.test"); !strings.HasPrefix(line, "211 0 1 0 ") {
			t.Errorf("invalid Xref advanced the group: %q", line)
		}
	})
	for _, tc := range []struct {
		name string
		xref []string
	}{
		{"plain", []string{host + " e2e.test:7 e2e.other:8"}},
		{"trailing-host", []string{host + " e2e.test:7 e2e.other:8", host}},
		{"duplicate", []string{host + " e2e.test:7\te2e.other:3 e2e.other:8"}},
		{"space-fold", []string{host, " e2e.test:7 e2e.other:8"}},
		{"tab-fold", []string{host, "\te2e.test:7 e2e.other:8"}},
		{"between", []string{host + " e2e.test:7", "\te2e.other:8"}},
		{"tab-between", []string{host + " e2e.test:7\te2e.other:8"}},
		{"tabs", []string{host + "\te2e.test:7\te2e.other:8"}},
		{"mixed", []string{"Xref: \t" + PathHost, "  e2e.test:7", " \te2e.other:8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{
				Spool:  spool,
				Groups: []string{"e2e.test", "e2e.other"},
				Config: map[string]string{"readerxrefslavehost": PathHost},
			})
			id := msgID(t)
			art := append(tc.xref, newArticle(id, "e2e.test,e2e.other", tc.name, "body")...)
			feedReader(t, s, st, "e2e.test", art)
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			for _, g := range []struct{ name, number string }{{"e2e.test", "7"}, {"e2e.other", "8"}} {
				line := r.ExpectCmd(211, "GROUP %s", g.name)
				if fields := strings.Fields(line); len(fields) < 4 || fields[3] != g.number {
					t.Errorf("GROUP %s: %q, want high mark %s", g.name, line, g.number)
					continue
				}
				r.ExpectCmd(224, "OVER %s", g.number)
				rows := r.ReadDotLines()
				if len(rows) != 1 || !strings.HasPrefix(rows[0], g.number+"\t") ||
					!strings.Contains(rows[0], "\t"+id+"\t") {
					t.Errorf("OVER %s in %s: %q, want %s", g.number, g.name, rows, id)
				}
				if tc.name == "trailing-host" {
					r.ExpectCmd(221, "HEAD %s", g.number)
					var fields []string
					for _, line := range r.ReadDotLines() {
						if strings.HasPrefix(line, "Xref:") {
							fields = append(fields, line)
						}
					}
					if len(fields) != 1 || !strings.HasSuffix(fields[0], " e2e.test:7 e2e.other:8") {
						t.Errorf("HEAD %s in %s: want only the usable Xref, got %q", g.number, g.name, fields)
					}
				}
			}
		})
	}
}

// Only the first accepted Xref may use the newly supported host separators.
// Later space-form fields still take precedence for numbering.
func TestReaderXrefSlaveDuplicate(t *testing.T) {
	const (
		group = "e2e.test"
		host  = "Xref: " + PathHost
		seven = host + " " + group + ":7"
		eight = host + " " + group + ":8"
	)
	config := map[string]string{"readerxrefslavehost": PathHost}
	wireSize := func(article []string) int {
		return len(strings.Join(article, "\r\n")) + 2
	}
	check := func(t *testing.T, r *client.Conn, number, id string, wantXrefs []string, wantBytes int) {
		t.Helper()
		if line := r.ExpectCmd(223, "STAT %s", number); !strings.HasPrefix(line, "223 "+number+" "+id) {
			t.Errorf("STAT %s: %q, want %s", number, line, id)
		}
		r.ExpectCmd(221, "HEAD %s", number)
		if head := r.ReadDotLines(); len(head) <= len(wantXrefs) ||
			!slices.Equal(head[:len(wantXrefs)], wantXrefs) ||
			!strings.HasPrefix(head[len(wantXrefs)], "Path:") {
			t.Errorf("HEAD %s: %q, want %q followed by Path", number, head, wantXrefs)
		}
		r.ExpectCmd(224, "OVER %s", number)
		rows := r.ReadDotLines()
		if len(rows) != 1 {
			t.Fatalf("OVER %s: %q, want one row", number, rows)
		}
		fields := strings.Split(rows[0], "\t")
		// OVER adds one to the stored byte count and unfolds its first Xref.
		if len(fields) != 9 || fields[0] != number || fields[4] != id ||
			fields[6] != strconv.Itoa(wantBytes+1) {
			t.Fatalf("OVER %s: %q, want %s with :bytes %d", number, rows, id, wantBytes+1)
		}
		if len(wantXrefs) == 1 || !strings.HasPrefix(wantXrefs[1], "Xref:") {
			xref := strings.Join(strings.Fields(strings.Join(wantXrefs, " ")), " ")
			if fields[8] != xref {
				t.Errorf("OVER %s Xref: %q, want %q", number, fields[8], xref)
			}
		}
	}
	for _, tc := range []struct {
		name      string
		xrefs     []string
		keptLines int
		number    string
	}{
		{"host-only", []string{seven, host}, 1, "7"},
		{"folded-comma", []string{seven, host, "\t" + group + ",e2e.other:8"}, 1, "7"},
		{"folded-tab-eight-space-zero", []string{seven, host, "\t" + group + ":8 " + group + ":0"}, 1, "7"},
		{"folded-valid", []string{seven, host, " " + group + ":8", "\te2e.other:9"}, 1, "7"},
		{"tab-before-host", []string{seven, "Xref:\t" + PathHost + " " + group + ":8"}, 1, "7"},
		{"tab-after-host", []string{seven, host + "\t" + group + ":8"}, 1, "7"},
		{"later-space-valid", []string{seven, eight}, 2, "8"},
		{"later-space-invalid", []string{seven, host + " " + group + ":0"}, 2, "0"},
		{"first-accepted-invalid", []string{host + " " + group + ":0", host, "\t" + group + ":8"}, 1, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: config})
			id := msgID(t)
			article := newArticle(id, group, tc.name, "body")
			feedReader(t, s, st, group, slices.Concat(tc.xrefs, article))
			r := s.Reader(t)
			defer r.ExpectCmd(205, "QUIT")
			if line := r.ExpectCmd(211, "GROUP %s", group); !strings.HasPrefix(line, "211 "+tc.number+" 1 "+tc.number+" ") {
				t.Fatalf("GROUP %s: %q, want high mark %s", group, line, tc.number)
			}
			if tc.number == "0" {
				return
			}
			kept := tc.xrefs[:tc.keptLines]
			check(t, r, tc.number, id, kept, wireSize(slices.Concat(kept, article)))
		})
	}
	t.Run("same-feed-connection", func(t *testing.T) {
		st, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: config})
		first, second := msgID(t), msgID(t)
		article := newArticle(second, group, "second article", "body")
		fold := []string{host, "\t" + group + ":8"}
		// The rejected host cannot prevent the first accepted Xref of this article.
		feedReader(t, s, st, group,
			slices.Concat([]string{seven}, newArticle(first, group, "first article", "body")),
			slices.Concat([]string{host + ".other", "\t" + group + ":9"}, fold,
				[]string{host + "\t" + group + ":9"}, article))
		r := s.Reader(t)
		defer r.ExpectCmd(205, "QUIT")
		if line := r.ExpectCmd(211, "GROUP %s", group); !strings.HasPrefix(line, "211 8 1 8 ") {
			t.Fatalf("GROUP %s: %q, want high mark 8", group, line)
		}
		if line := r.ExpectCmd(223, "STAT 7"); !strings.HasPrefix(line, "223 7 "+first) {
			t.Errorf("STAT 7: %q, want %s", line, first)
		}
		check(t, r, "8", second, fold, wireSize(slices.Concat(fold, article)))
	})
	t.Run("headfeed", func(t *testing.T) {
		_, spool := spoolStore(t)
		s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: config})
		p := s.dialFrom(t, PeerIP)
		p.ExpectCmd(250, "MODE HEADFEED")
		id := msgID(t)
		head, _ := splitArticle(newArticle(id, group, "header-only feed"))
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(slices.Concat([]string{seven, host, "\t" + group + ":8"},
			head, []string{"Bytes: 500 1", ""})))
		p.ExpectStatus(235, "IHAVE "+id)
		missingID := msgID(t)
		missingHead, _ := splitArticle(newArticle(missingID, group, "missing Bytes"))
		p.ExpectCmd(335, "IHAVE %s", missingID)
		p.MustSend(client.Stuff(slices.Concat([]string{eight, host}, missingHead, []string{""})))
		if line := p.ExpectStatus(437, "IHAVE "+missingID); !strings.Contains(line, "Bytes header missing") {
			t.Errorf("HEADFEED IHAVE: %q, want the missing Bytes reason", line)
		}
		p.ExpectCmd(205, "QUIT")
		r := s.Reader(t)
		defer r.ExpectCmd(205, "QUIT")
		if line := r.ExpectCmd(211, "GROUP %s", group); !strings.HasPrefix(line, "211 7 1 7 ") {
			t.Fatalf("GROUP %s: %q, want high mark 7", group, line)
		}
		check(t, r, "7", id, []string{seven}, 500)
		if record := s.Run(t, "dreadover", "-v", group+":7"); !strings.Contains(record, "\tbytes=500\thash=") {
			t.Errorf("dreadover %s:7: %q, want stored bytes=500", group, record)
		}
	})
}

// An exhausted group keeps its active record and gets no overview index
// when an ordinary article arrives with local numbering enabled.
func TestReaderLocalArticleNumberExhausted(t *testing.T) {
	const group = "e2e.test"
	const largest = "9223372036854775807"
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
	s.Run(t, "dgrpctl", "adjust", group, "NE", "="+largest)
	db := filepath.Join(s.Dir, "dactive.kp")
	before := s.Run(t, "dkp", "-r", db, group)
	if !strings.Contains(before, "NE="+largest) {
		t.Fatalf("active record for %s: %q, want NE=%s", group, before, largest)
	}
	files := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", group))
	if len(files) != 2 || !strings.HasPrefix(filepath.Base(files[0]), "over.0.") {
		t.Fatalf("dgrpctl listgrouphashfile %s: %q", group, files)
	}
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	index := filepath.Join(home, files[0])
	_, port, _ := strings.Cut(s.Addr, ":")
	startReader(t, s, "[127.0.0.1]:"+port)

	id := msgID(t)
	feedReader(t, s, st, group, newArticle(id, group, "local numbering exhausted", "body"))
	if after := s.Run(t, "dkp", "-r", db, group); after != before {
		t.Errorf("active record for %s changed from %q to %q", group, before, after)
	}
	if _, err := os.Stat(index); !os.IsNotExist(err) {
		t.Errorf("overview index %s should remain absent, stat error: %v", index, err)
	}
}
