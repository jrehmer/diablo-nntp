package e2e

// D-427: host names of up to 255 characters are taken whole (a DNS name has at most 253).
// Before, a reader's reverse DNS name of 64 or more characters was replaced by its address in
// NNTP-Posting-Host, Injection-Info and the logs (64-byte dr_Host); readerhostname, readerpath
// and newsadmin from diablo.config (or dreaderd -h, -p, -A) were cut to 63 characters without
// a word for the built-in DEFAULT vserverdef, and dreader.access refused hostname, clustername,
// postpath and newsadmin values of 64 or more; the feeder's spam filter cut NNTP-Posting-Host
// to 63 characters, so hosts with the same first 63 shared one rate slot; the article log
// (path_artlog) cut the first Path element to 254. A longer value is still refused with a log
// line, as dreader.access refuses one.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// dnsName is a host name of n characters (n >= len(prefix) + 10): prefix, labels of up to 63
// characters between dots (the i-th label of the letter 'a'+i), ".example".
func dnsName(prefix string, n int) string {
	var b strings.Builder
	b.WriteString(prefix)
	left := n - len(prefix) - len(".example")
	for i := 0; left > 0; i++ {
		b.WriteByte('.')
		left--
		l := min(left, 63)
		if left-l == 1 {
			l-- // no empty label after the next dot
		}
		b.WriteString(strings.Repeat(string(rune('a'+i%26)), l))
		left -= l
	}
	b.WriteString(".example")
	if b.Len() != n {
		panic(fmt.Sprintf("dnsName(%q, %d): %d characters", prefix, n, b.Len()))
	}
	return b.String()
}

// shimLongName is the name the resolver shim gives 127.4.b.c (testdata/dnsshim, longName()):
// b * 100 + c characters, "l-4-b-c.", labels of a's of up to 63 characters, ".bench.test".
func shimLongName(b, c int) string {
	n := b*100 + c
	var s strings.Builder
	fmt.Fprintf(&s, "l-4-%d-%d.", b, c)
	left := n - s.Len() - len(".bench.test")
	for left > 0 {
		l := min(left, 63)
		if left-l == 1 {
			l--
		}
		left -= l
		s.WriteString(strings.Repeat("a", l))
		if left > 0 {
			s.WriteByte('.')
			left--
		}
	}
	s.WriteString(".bench.test")
	return s.String()
}

// postCapture is a fake outgoing (post) server that keeps the articles it gets.
type postCapture struct {
	mu   sync.Mutex
	arts [][]string
}

func newPostCapture(t *testing.T) (*postCapture, *fakeserver.Server) {
	p := &postCapture{}
	return p, fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		OnArticle: func(id string, wire []string) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.arts = append(p.arts, wire)
		},
	})})
}

// post sends a post with the header lines hdrs over c (a 240) and returns the header of the
// article the outgoing server got.
func (p *postCapture) post(t *testing.T, c *client.Conn, hdrs ...string) []string {
	t.Helper()
	p.mu.Lock()
	n := len(p.arts)
	p.mu.Unlock()
	c.ExpectCmd(340, "POST")
	c.MustSend(client.Stuff(append(append([]string{
		"From: E2E Poster <poster@example.invalid>",
		"Newsgroups: e2e.test",
		"Subject: long names",
	}, hdrs...), "", "body")))
	c.ExpectStatus(240, "POST")
	testkit.WaitFor(t, 15*time.Second, "the outgoing server to receive the post", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.arts) > n
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	head, _ := splitArticle(slices.Clone(p.arts[n]))
	return head
}

// TestD427ReaderLongReverseName: a client whose reverse DNS name (faked by the resolver shim,
// confirmed by the forward lookup) has 64 or 255 characters posts; the name is in Injection-
// Info's posting-host ("name:address", rfc5537 yes) or in NNTP-Posting-Host (rfc5537 no), and
// in the "post ok" log line, whole. A name of 256 characters (longer than any DNS name) is
// replaced by the address, as before. Access goes by the full name in every case (access
// *.bench.test). Fails on e58dade1: the 64- and 255-character names became the address.
func TestD427ReaderLongReverseName(t *testing.T) {
	sh := buildDNSShim(t)
	for _, mode := range []string{"yes", "no"} {
		t.Run("rfc5537_"+mode, func(t *testing.T) {
			access := "vserverdef DEFAULT\n    hostname " + PathHost + "\n    postpath " + PathHost +
				"\n    rfc5537 " + mode + "\nend\n" +
				"readerdef rp\n    read yes\n    post yes\nend\n" +
				"access 127.0.0.1 rp\naccess *.bench.test rp\n"
			_, spool := spoolStore(t)
			pc, post := newPostCapture(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: access,
				Env: []string{"LD_PRELOAD=" + sh.so, "DSHIM_COUNT=" + sh.log}})
			for _, c := range []struct {
				b, c  int
				whole bool
			}{{0, 64, true}, {2, 55, true}, {2, 56, false}} {
				ip := fmt.Sprintf("127.4.%d.%d", c.b, c.c)
				name := shimLongName(c.b, c.c)
				if len(name) != c.b*100+c.c {
					t.Fatalf("shimLongName(%d, %d) has %d characters", c.b, c.c, len(name))
				}
				want := ip // the host dreaderd names
				if c.whole {
					want = name
				}
				conn := s.dialFrom(t, ip)
				if !strings.HasPrefix(conn.Greeting, "200") {
					t.Fatalf("from %s (name of %d characters): greeting %q, want 200 (access *.bench.test)", ip, len(name), conn.Greeting)
				}
				mid := msgID(t)
				head := pc.post(t, conn, "Message-ID: "+mid)
				conn.ExpectCmd(205, "QUIT")
				if mode == "yes" {
					ii := unfolded(head, "Injection-Info")
					wantHost := want + ":" + ip
					if !c.whole {
						wantHost = ip
					}
					if got := injParam(ii, "posting-host"); got != wantHost {
						t.Errorf("name of %d characters: posting-host %q, want %q", len(name), got, wantHost)
					}
				} else if got := headerValue(head, "NNTP-Posting-Host"); got != want {
					t.Errorf("name of %d characters: NNTP-Posting-Host %q, want %q", len(name), got, want)
				}
				line := want + " (" + ip + ":"
				testkit.WaitFor(t, 5*time.Second, "the post ok line", func() bool {
					return strings.Contains(generalLog(s), "post ok "+mid)
				})
				ok := false
				for _, l := range strings.Split(generalLog(s), "\n") {
					if strings.Contains(l, "post ok "+mid) && strings.Contains(l, " "+line) {
						ok = true
					}
				}
				if !ok {
					t.Errorf("name of %d characters: no \"%s... post ok %s\" line in the log", len(name), line, mid)
				}
			}
		})
	}
}

// noNamesAccess lets 127.0.0.1 read and post and PeerIP feed, with no vserverdef: the built-in
// DEFAULT one, from readerhostname, readerpath and newsadmin, applies.
const noNamesAccess = `readerdef rp
    read yes
    post yes
end
readerdef feed
    feed yes
end
access 127.0.0.1 rp
access ` + PeerIP + ` feed
`

// startReaderConfigNames starts dreaderd -d for a reader site (written with NoStart) without -h
// and -p: readerhostname and readerpath come from diablo.config.
func startReaderConfigNames(t *testing.T, s *Site) {
	t.Helper()
	_, port, _ := strings.Cut(s.Addr, ":")
	o := readerProc(s, "[127.0.0.1]:"+port)
	o.Args = []string{"-d", "-P", "[127.0.0.1]:" + port, "-b", listenFDArg}
	s.Proc = startOnListener(t, listenOn(t, s.Addr), o, s.Addr)
}

// configNamesSite writes a reader site with these diablo.config lines and noNamesAccess and
// starts it without -h and -p.
func configNamesSite(t *testing.T, conf map[string]string) (*Site, *fakeserver.Store, *postCapture) {
	t.Helper()
	st, spool := spoolStore(t)
	pc, post := newPostCapture(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: noNamesAccess, Config: conf, NoStart: true})
	startReaderConfigNames(t, s)
	return s, st, pc
}

// TestD427ReaderConfigNames: readerhostname and readerpath of 100, 245 and 255 characters from
// diablo.config. The greeting names the host whole, with news@host as newsadmin when that fits
// (255 characters: none, and a warning in the log) and the greeting stays within RFC 3977's 512
// octets with it (245 characters: news@host has 250, the greeting would have 537 octets, so it
// leaves the newsadmin out; no warning); a post gets "Path: <readerpath>!.POSTED!
// not-for-mail" and Injection-Info names readerpath; a post without Message-ID gets one of at
// most 249 octets (MsgId() takes fewer than 250) whose domain is readerhostname or, when that
// does not fit, its last labels; an article read gets "Path: <readerhostname>!..." from the
// spool server and, with readercache on, from the cache too, also when its Path is 8000
// characters long (the line is cut to the 8 KB buffer, the session goes on). Fails on
// e58dade1: the names were cut to 63 characters (255: the diablo.config line was too long);
// the 245 case fails on 53d432c9 (a greeting of 537 octets).
func TestD427ReaderConfigNames(t *testing.T) {
	for _, n := range []int{100, 245, 255} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			host := dnsName("rh", n)
			path := dnsName("rp", n)
			s, st, pc := configNamesSite(t, map[string]string{
				"readerhostname": host, "readerpath": path, "readercache": "on"})

			admin := "news@" + host
			want := "200 " + host + " NNRP Service Ready - " + admin + " (posting ok)."
			if len(admin) > 255 {
				want = "200 " + host + " NNRP Service Ready (posting ok)."
				if !strings.Contains(generalLog(s), admin+" is too long for the default newsadmin (at most 255 characters), none set") {
					t.Errorf("no warning for the default newsadmin %s of %d characters", admin, len(admin))
				}
			} else if len(want)+2 > 512 {
				want = "200 " + host + " NNRP Service Ready (posting ok)."
				if strings.Contains(generalLog(s), "is too long for the default newsadmin") {
					t.Errorf("a warning for the default newsadmin %s of %d characters, which fits its field", admin, len(admin))
				}
			}
			c := s.Reader(t)
			g := strings.TrimRight(c.Greeting, "\r\n")
			if g != want {
				t.Errorf("greeting %q, want %q", g, want)
			}
			if len(g)+2 > 512 {
				t.Errorf("greeting of %d octets with CRLF, want at most 512 (RFC 3977 3.1)", len(g)+2)
			}

			// a post without Message-ID
			head := pc.post(t, c)
			if got, w := headerValue(head, "Path"), path+"!.POSTED!not-for-mail"; got != w {
				t.Errorf("Path of the post %q, want %q", got, w)
			}
			if ii := unfolded(head, "Injection-Info"); !strings.HasPrefix(ii, path+";") {
				t.Errorf("Injection-Info %q, want it to start with %q", ii, path+";")
			}
			mid := headerValue(head, "Message-ID")
			at := strings.LastIndex(mid, "@")
			if len(mid) > 249 || at < 0 || !strings.HasSuffix(mid, ">") {
				t.Fatalf("generated Message-ID %q (%d octets), want at most 249", mid, len(mid))
			}
			dom := mid[at+1 : len(mid)-1]
			if dom != host && (dom == "" || !strings.HasSuffix(host, "."+dom)) {
				t.Errorf("generated Message-ID %q: domain %q is not %s or its last labels", mid, dom, host)
			}
			if n == 100 && dom != host {
				t.Errorf("generated Message-ID %q: domain %q, want %s (it fits)", mid, dom, host)
			}

			// reading: the spool server's copy, then the cached one
			longPath := strings.Repeat("p", 7980) + ".example!not-for-mail"
			cacheDir := filepath.Join(s.Dir, "spool", "cache")
			for _, p := range []string{"e2e.peer!not-for-mail", longPath} {
				id := msgID(t)
				art := newArticle(id, "e2e.test", "read me", "body")
				art[0] = "Path: " + p
				feedReader(t, s, st, "e2e.test", art)
				cached := countNonEmptyFiles(cacheDir)
				for _, from := range []string{"spool", "cache"} {
					if from == "cache" {
						testkit.WaitFor(t, 10*time.Second, "the article in the cache", func() bool {
							return countNonEmptyFiles(cacheDir) > cached
						})
					}
					c.ExpectCmd(220, "ARTICLE %s", id)
					got := headerValue(c.ReadDotLines(), "Path")
					w := host + "!" + p
					if len(w) > len(got) && strings.HasPrefix(w, got) && len(got) > 8000 && p == longPath {
						w = got // cut to the rewrite buffer, as before
					}
					if got != w {
						t.Errorf("ARTICLE (%s, Path of %d characters): Path %.80q... (%d characters), want %.80q... (%d)",
							from, len(p), got, len(got), w, len(w))
					}
				}
			}
			c.ExpectCmd(205, "QUIT")
		})
	}
}

// TestD427ReaderConfigNewsadmin: a newsadmin of 255 characters from diablo.config is in the
// greeting whole. Fails on e58dade1: the diablo.config line was too long (more than 255
// characters), and a newsadmin that fitted the line was cut to 63 characters.
func TestD427ReaderConfigNewsadmin(t *testing.T) {
	admin := "news@" + dnsName("na", 250)
	s, _, _ := configNamesSite(t, map[string]string{"readerhostname": PathHost, "readerpath": PathHost, "newsadmin": admin})
	want := "200 " + PathHost + " NNRP Service Ready - " + admin + " (posting ok)."
	if g := strings.TrimSpace(readerGreeting(s.Addr)); g != want {
		t.Errorf("greeting %q, want %q", g, want)
	}
}

// TestD427ReaderConfigNamesRefused: readerhostname, readerpath or newsadmin of 256 characters
// is refused as a dreader.access value is: logged ("diablo.config: value of readerhostname (or
// hostname, dreaderd -h) is too long (at most 255 characters)"), the access cache is not built
// ("not updating"), and on this first start clients are refused. Fails on e58dade1: the
// diablo.config line was too long, so no program read the configuration (a value that fitted
// the line was cut to 63 characters and dreaderd served under it).
func TestD427ReaderConfigNamesRefused(t *testing.T) {
	long := dnsName("xx", 256)
	for _, c := range []struct{ opt, what string }{
		{"readerhostname", "readerhostname (or hostname, dreaderd -h)"},
		{"readerpath", "readerpath (or path, dreaderd -p)"},
		{"newsadmin", "newsadmin (or dreaderd -A)"},
	} {
		t.Run(c.opt, func(t *testing.T) {
			conf := map[string]string{"readerhostname": PathHost, "readerpath": PathHost}
			conf[c.opt] = long
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: noNamesAccess, Config: conf, NoStart: true})
			startReaderConfigNames(t, s)
			line := "diablo.config: value of " + c.what + " is too long (at most 255 characters)"
			var log string
			testkit.WaitFor(t, 10*time.Second, "the refusal in the log", func() bool {
				readerGreeting(s.Addr)
				log = generalLog(s)
				at := strings.Index(log, line)
				return at >= 0 && strings.Contains(log[at:], "not updating")
			})
			if g := readerGreeting(s.Addr); isService(g) {
				t.Errorf("dreaderd gave service with a %s of 256 characters: %.100q", c.opt, strings.TrimSpace(g))
			}
		})
	}
}

// TestD427AccessLongNames: in dreader.access, hostname, clustername, postpath and newsadmin of
// 255 characters are taken whole (greeting, Path of a post, Path of an article read), and one
// of 256 characters is refused (TestAccessLongClusterNameRefused). A host name and newsadmin of
// 255 characters do not fit in one response line of RFC 3977's 512 octets (3.1): the greeting
// and a refusal (a client from 127.0.0.3, which no access line names) name the host whole and
// leave the newsadmin out. Fails on e58dade1: values of 64 or more were refused; fails on
// 53d432c9: the greeting had 552 octets and the refusal 547.
func TestD427AccessLongNames(t *testing.T) {
	host, cluster, path := dnsName("hn", 255), dnsName("cn", 255), dnsName("pp", 255)
	admin := "news@" + dnsName("na", 250)
	access := "vserverdef DEFAULT\n    hostname " + host + "\n    clustername " + cluster +
		"\n    postpath " + path + "\n    newsadmin " + admin + "\nend\n" +
		"readerdef rp\n    read yes\n    post yes\nend\n" +
		"readerdef feed\n    feed yes\nend\n" +
		"access 127.0.0.1 rp\naccess " + PeerIP + " feed\n"
	st, spool := spoolStore(t)
	pc, post := newPostCapture(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Access: access})
	c := s.Reader(t)
	g := strings.TrimRight(c.Greeting, "\r\n")
	if want := "200 " + host + " NNRP Service Ready (posting ok)."; g != want {
		t.Errorf("greeting %q, want %q", g, want)
	}
	if len(g)+2 > 512 {
		t.Errorf("greeting of %d octets with CRLF, want at most 512 (RFC 3977 3.1)", len(g)+2)
	}
	r := rawLineFrom(t, "127.0.0.3", s.Addr, "")
	if want := "502 " + host + ": Access denied to your node"; r != want {
		t.Errorf("a client no access line names: %q, want %q", r, want)
	}
	if len(r)+2 > 512 {
		t.Errorf("refusal of %d octets with CRLF, want at most 512 (RFC 3977 3.1)", len(r)+2)
	}
	head := pc.post(t, c, "Message-ID: "+msgID(t))
	if got, w := headerValue(head, "Path"), path+"!.POSTED!not-for-mail"; got != w {
		t.Errorf("Path of the post %q, want %q", got, w)
	}
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "read me", "body"))
	c.ExpectCmd(220, "ARTICLE %s", id)
	if got, w := headerValue(c.ReadDotLines(), "Path"), cluster+"!e2e.peer!not-for-mail"; got != w {
		t.Errorf("Path of the article read %q, want %q", got, w)
	}
	c.ExpectCmd(205, "QUIT")
}

// TestD427WelcomeLongNames: a welcome text "%h %a" with a host name and newsadmin of 255
// characters each expands to 511 characters; the greeting is cut to RFC 3977's 512 octets
// with its CRLF (3.1), with " (posting ok)" kept at its end. Fails on 53d432c9: the greeting
// had 530 octets.
func TestD427WelcomeLongNames(t *testing.T) {
	host := dnsName("wh", 255)
	admin := "news@" + dnsName("wa", 250)
	access := "vserverdef DEFAULT\n    hostname " + host + "\n    newsadmin " + admin +
		"\n    welcome %h %a\nend\n" +
		"readerdef rp\n    read yes\n    post yes\nend\n" +
		"readerdef feed\n    feed yes\nend\n" +
		"access 127.0.0.1 rp\naccess " + PeerIP + " feed\n"
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
	g := firstLine(t, s.Addr)
	want := ("200 " + host + " " + admin)[:512-2-len(" (posting ok)")] + " (posting ok)"
	if g != want {
		t.Errorf("greeting %q (%d octets with CRLF), want %q (512)", g, len(g)+2, want)
	}
}

// TestD427WelcomeUTF8Cut: a welcome text of UTF-8 characters of 2, 3 and 4 octets (RFC 3977
// 10.2) that is longer than the 493 octets left in a posting greeting is cut before the first
// character that does not fit whole, never inside one: the greeting is valid UTF-8 and ends in
// " (posting ok)", within RFC 3977's 512 octets with its CRLF (3.1). Each text puts the cut on
// a different octet of a character: the 2nd of 2, the 3rd of 3, the 4th of 4. Fails on
// b0fc9f3c: the greeting ended in the first octets of the character cut.
func TestD427WelcomeUTF8Cut(t *testing.T) {
	for _, tc := range []struct {
		name, org, welcome, want string
	}{
		{"two octets", strings.Repeat("é", 63), "%o%o%o" + strings.Repeat("é", 58), strings.Repeat("é", 246)},
		{"three octets", strings.Repeat("€", 42), "xx%o%o%o" + strings.Repeat("€", 38), "xx" + strings.Repeat("€", 163)},
		{"four octets", strings.Repeat("😀", 31), "xx%o%o%o" + strings.Repeat("😀", 30), "xx" + strings.Repeat("😀", 122)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spool := spoolStore(t)
			access := strings.Replace(DefaultReaderAccess, "    hostname "+PathHost+"\n",
				"    hostname "+PathHost+"\n    organization "+tc.org+"\n    welcome "+tc.welcome+"\n", 1)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access})
			g := firstLine(t, s.Addr)
			if want := "200 " + tc.want + " (posting ok)"; g != want {
				t.Errorf("greeting %q (%d octets with CRLF), want %q (%d)", g, len(g)+2, want, len(want)+2)
			}
			if !utf8.ValidString(g) {
				t.Errorf("greeting is not valid UTF-8: ends in % x", g[max(0, len(g)-20):])
			}
			if len(g)+2 > 512 {
				t.Errorf("greeting of %d octets with CRLF, want at most 512", len(g)+2)
			}
		})
	}
}

// postToFeederAccess is postToFeederSite with this dreader.access.
func postToFeederAccess(t *testing.T, access string) (*Site, *Site) {
	t.Helper()
	feeds := DefaultNewsfeeds + "label reader\n    inhost 127.0.0.1\n    addgroup *\nend\n"
	feeder := NewSite(t, SiteOptions{Newsfeeds: feeds})
	_, spool := spoolStore(t)
	port := strings.TrimPrefix(feeder.Addr, "127.0.0.1:")
	hosts := "127.0.0.1\ts1p" + strings.TrimPrefix(spool.Addr(), "127.0.0.1:") + "\n" +
		"127.0.0.1\to1p" + port + "\n"
	return NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Files: map[string]string{"dserver.hosts": hosts}}), feeder
}

// TestD427GeneratedMessageIDFeeder: the Message-ID dreaderd makes for a post without one
// (named in the 340 reply) has at most 249 octets, as MsgId() (lib/msgid.c) takes only ids
// shorter than MAXMSGIDLEN (250): the feeder checks the IHAVE of the post with it. The posts
// reach a real diablo, which then serves them by those ids. One reader site serves two
// vserverdefs with the same hostname, so the part of the id before the cluster name has the
// same length for both (one reader process, readerforks 1: one process ID): 127.0.0.1 posts
// through the one with a cluster name of 255 characters, 127.0.0.3 through the one with 254,
// both of one-character labels, the second with a last label of two. One has a suffix of each
// odd length, the other of each even one, so one of the two ids fills the room exactly: it
// has 249 octets. Fails on 53d432c9: that id had 250 octets, which the feeder refused.
func TestD427GeneratedMessageIDFeeder(t *testing.T) {
	odd := "a" + strings.Repeat(".a", 127)   // 255 characters: suffixes of 1, 3, ..., 253
	even := strings.Repeat("a.", 126) + "aa" // 254 characters: suffixes of 2, 4, ..., 252
	access := "vserverdef odd\n    hostname " + PathHost + "\n    clustername " + odd + "\nend\n" +
		"vserverdef even\n    hostname " + PathHost + "\n    clustername " + even + "\nend\n" +
		"readerdef rpodd\n    read yes\n    post yes\n    vserver odd\nend\n" +
		"readerdef rpeven\n    read yes\n    post yes\n    vserver even\nend\n" +
		"readerdef feed\n    feed yes\nend\n" +
		"access 127.0.0.1 rpodd\naccess 127.0.0.3 rpeven\naccess " + PeerIP + " feed\n"
	s, feeder := postToFeederAccess(t, access)
	post := func(c *client.Conn) string {
		t.Helper()
		defer c.Close()
		line := c.ExpectCmd(340, "POST")
		lt, gt := strings.Index(line, "<"), strings.LastIndex(line, ">")
		if lt < 0 || gt < lt {
			t.Fatalf("340 reply %q has no Message-ID", line)
		}
		id := line[lt : gt+1]
		c.MustSend(client.Stuff([]string{
			"From: E2E Poster <poster@example.invalid>",
			"Newsgroups: e2e.test",
			"Subject: generated id",
			"", "body"}))
		c.Deadline = 20 * time.Second
		if code, l, err := c.ReadStatus(); code != 240 {
			t.Fatalf("POST of %s (%d octets): reply %d %q (%v), want 240", id, len(id), code, l, err)
		}
		return id
	}
	ids := []string{post(s.Reader(t)), post(s.dialFrom(t, "127.0.0.3"))}
	full := false
	for _, id := range ids {
		if len(id) > 249 {
			t.Errorf("generated Message-ID of %d octets, want at most 249: %s", len(id), id)
		}
		full = full || len(id) == 249
		if body := feederBody(t, feeder, id); strings.Join(body, "|") != "body" {
			t.Errorf("body of %s at the feeder %q, want %q", id, body, "body")
		}
	}
	p0, p1 := strings.Index(ids[0], "@"), strings.Index(ids[1], "@")
	if p0 != p1 {
		t.Fatalf("the ids differ before the cluster name (%d and %d octets up to the @), so the test does not cover 249: %s %s", p0, p1, ids[0], ids[1])
	}
	if !full {
		t.Errorf("neither id has 249 octets (%d, %d): the boundary was not covered", len(ids[0]), len(ids[1]))
	}
}

// feedPostingHost offers n articles with this NNTP-Posting-Host (and different Message-IDs)
// and returns how many diablo stored.
func feedPostingHost(t *testing.T, s *Site, host string, n int) int {
	t.Helper()
	p := s.Peer(t)
	var ids []string
	for i := 0; i < n; i++ {
		id := msgID(t)
		ids = append(ids, id)
		art := newArticle(id, "e2e.test", "posting host", "a body", id)
		art = slices.Insert(art, 1, "NNTP-Posting-Host: "+host)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
		if _, _, err := p.ReadStatus(); err != nil {
			t.Fatalf("IHAVE %s: %v", id, err)
		}
	}
	stored := 0
	for _, id := range ids {
		if code, _ := p.Cmd("STAT %s", id); code == 223 {
			stored++
		}
	}
	p.ExpectCmd(205, "QUIT")
	return stored
}

// TestD427FeederSpamLongPostingHost: internalfilter N4 (the 4th and later articles of one
// posting host within the slot's time are refused). Two hosts of 100 and two of 255 characters
// that differ only in their last character each get their own slot: 3 articles of the first
// and then 3 of the second are all stored, and a 4th of the first is refused. Fails on
// e58dade1: NNTP-Posting-Host was cut to 63 characters, the two hosts shared one slot, and the
// second host's articles were refused.
func TestD427FeederSpamLongPostingHost(t *testing.T) {
	for _, n := range []int{100, 255} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s := NewSite(t, SiteOptions{
				Config:    map[string]string{"internalfilter": "N4"},
				Newsfeeds: DefaultNewsfeeds + "label ISPAM\n    addgroup *\nend\n",
			})
			base := dnsName("ph", n-1)
			a, b := base+"a", base+"b"
			if got := feedPostingHost(t, s, a, 3); got != 3 {
				t.Fatalf("3 articles of host a: %d stored, want 3", got)
			}
			if got := feedPostingHost(t, s, b, 3); got != 3 {
				t.Errorf("3 articles of host b (%d characters, as host a but for the last one): %d stored, want 3 (a slot of its own)", n, got)
			}
			if got := feedPostingHost(t, s, a, 1); got != 0 {
				t.Errorf("a 4th article of host a: %d stored, want 0 (the filter is not working in the test setup)", got)
			}
		})
	}
}

// TestD427ArtLogLongPathHost: with path_artlog, the article log names the first Path element of
// an article, here a host of 255 characters, whole. Fails on e58dade1: cut to 254 characters
// (the log line then started with the Path cut there).
func TestD427ArtLogLongPathHost(t *testing.T) {
	s := NewSite(t, SiteOptions{Config: map[string]string{"path_artlog": "%s/art.log"}})
	host := dnsName("ah", 255)
	id := msgID(t)
	art := newArticle(id, "e2e.test", "art log", "body")
	art[0] = "Path: " + host + "!not-for-mail"
	p := s.Peer(t)
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(art))
	p.ExpectStatus(235, "IHAVE "+id)
	p.ExpectCmd(205, "QUIT")
	logPath := filepath.Join(s.Dir, "log", "art.log")
	var log string
	testkit.WaitFor(t, 10*time.Second, "the article in the article log", func() bool {
		b, _ := os.ReadFile(logPath)
		log = string(b)
		return strings.Contains(log, "e2e.test")
	})
	ok := false
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, host+" ") {
			ok = true
		}
	}
	if !ok {
		t.Errorf("no article log line starting with the host of %d characters:\n%s", len(host), log)
	}
}

// TestD427CryptTraceLongNames: with a cryptpw, a hostname of 255 characters and a login of 254
// characters, the encrypted trace data hold both whole: with rfc5537 yes and showposter yes,
// Injection-Info's posting-account decrypts to the login; with rfc5537 no, X-Trace decrypts to
// "time hostname pid login/address:port" (639 bytes at most; its buffer held 255 before).
// Fails on e58dade1 (the login got 501, and the hostname was refused).
func TestD427CryptTraceLongNames(t *testing.T) {
	host := dnsName("ct", 255)
	user, pass := longAuthName("u254", 254), longAuthName("p254", 254)
	access := func(vs string) string {
		return "vserverdef DEFAULT\n    hostname " + host + "\n    cryptpw secret\n" + vs + "end\n" +
			"authdef long\n    user " + user + "\n    pass " + pass + "\nend\n" +
			"readerdef userlong\n    read yes\n    post yes\n    auth long\nend\n" +
			"access 127.0.0.1 userlong\n"
	}
	t.Run("rfc5537_yes", func(t *testing.T) {
		head := postHeadLogin(t, access("    rfc5537 yes\n    postpath "+PathHost+"\n    showposter yes\n"),
			user, pass, "Message-ID: "+msgID(t))
		acct := injParam(headerValue(head, "Injection-Info"), "posting-account")
		if !strings.HasPrefix(acct, "C=") {
			t.Fatalf("posting-account %q, want C=<base64>", acct)
		}
		if d := cryptpwDecrypt(t, "secret", strings.TrimPrefix(acct, "C=")); d != user {
			t.Errorf("posting-account decrypts to %q (%d characters), want the login of %d", d, len(d), len(user))
		}
	})
	t.Run("rfc5537_no", func(t *testing.T) {
		head := postHeadLogin(t, access("    rfc5537 no\n"), user, pass, "Message-ID: "+msgID(t))
		xt := headerValue(head, "X-Trace")
		if !strings.HasPrefix(xt, "C=") {
			t.Fatalf("X-Trace %q, want C=<base64>", xt)
		}
		d := cryptpwDecrypt(t, "secret", strings.TrimPrefix(xt, "C="))
		f := strings.Fields(d)
		if len(f) != 4 || f[1] != host || !strings.HasPrefix(f[3], user+"/127.0.0.1:") {
			t.Errorf("X-Trace decrypts to %q (%d characters), want \"time %s pid %s/127.0.0.1:port\"", d, len(d), host, user)
		}
	})
}
