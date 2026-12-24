package e2e

// D-573: a dreaderd with a cache that fetches from another dreaderd. When the spool server of the
// other one goes away in the middle of an article, the reply it has begun ends with a line that
// says so and a "." line (dreaderd/spool.c NNFinishInterruptedSpool()). The first dreaderd must
// not keep that part of the article in its cache (dreaderd/cache.c CommitCache()).

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// cutReplyLine is the line that dreaderd puts under an article it has only a part of.
const cutReplyLine = "(spool server died prior to completion of the article dump)"

// cutOnceServer is a spool server with the article art. Its answer to the first ARTICLE stops in
// the middle of the body; what follows depends on how:
//
//	server closed    the connection closes once cut has been called
//	server silent    nothing, the connection stays open
//	older dreaderd   cutReplyLine and ".", as an older dreaderd sends them too when its spool
//	                 server closes the connection
//
// Every later ARTICLE gets the whole article. asked counts the ARTICLE commands.
func cutOnceServer(t *testing.T, how string, art []string) (srv *fakeserver.Server, cut func(), asked *atomic.Int32) {
	t.Helper()
	release := make(chan struct{})
	cut = sync.OnceFunc(func() { close(release) })
	asked = &atomic.Int32{}
	srv = fakeserver.New(t, fakeserver.Options{Deadline: 3 * time.Minute, Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if len(f) < 2 || !strings.EqualFold(f[0], "article") {
				c.WriteLines("500 unknown command")
				continue
			}
			part := art
			first := asked.Add(1) == 1
			if first {
				part = art[:len(art)/2]
			}
			c.WriteLines("220 0 article " + f[1])
			c.WriteLines(part...)
			if first && how == "server closed" {
				<-release
				return
			}
			if first && how == "server silent" {
				for err == nil { // until dreaderd closes the connection
					_, err = c.ReadLine()
				}
				return
			}
			if first {
				c.WriteLines(cutReplyLine)
			}
			c.WriteLines(".")
		}
	}})
	t.Cleanup(cut) // before the server is stopped, also when the test fails
	return
}

// TestReaderCacheCutArticle: front (readercache on) fetches an article from another dreaderd,
// whose spool server closes the connection in the middle of the body, or says nothing more
// until the T flag of dserver.hosts closes it; or from a server that sends the end of such a
// reply itself, as an older dreaderd does when its spool server closes the connection. The first
// client gets the part that came, with the line about it. The second client gets the whole
// article, the third one gets it from the cache.
func TestReaderCacheCutArticle(t *testing.T) {
	for _, how := range []string{"server closed", "server silent", "older dreaderd"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			id := msgID(t)
			body := make([]string, 3000)
			for i := range body {
				body[i] = fmt.Sprintf("line %04d %s", i, strings.Repeat("b", 60))
			}
			spool, cut, asked := cutOnceServer(t, how, newArticle(id, "e2e.test", "cut", body...))
			addr := spool.Addr()
			if how != "older dreaderd" {
				flags := "s1"
				if how == "server silent" {
					flags = "s1T10"
				}
				middle := NewReaderSite(t, ReaderOptions{SpoolAddr: addr,
					Files: map[string]string{"dserver.hosts": fmt.Sprintf("127.0.0.1\t%sp%d\n", flags, spool.Port())}})
				defer keepBusy(t, middle)()
				addr = middle.Addr
			}
			front := NewReaderSite(t, ReaderOptions{SpoolAddr: addr, Config: map[string]string{"readercache": "on"}})
			defer keepBusy(t, front)()
			for client, want := range []struct {
				whole bool
				asked int32 // ARTICLE commands at the spool server so far
			}{{false, 1}, {true, 2}, {true, 2}} {
				c := front.Reader(t)
				c.Deadline = 90 * time.Second
				c.ExpectCmd(220, "ARTICLE %s", id) // a part of the body is on its way to the client now
				cut()
				_, got := splitArticle(c.ReadDotLines())
				c.Close()
				switch {
				case want.whole && !slices.Equal(got, body):
					t.Errorf("client %d gets %d body lines, the last %.70q, want the whole article with %d",
						client+1, len(got), tailOfLines(got), len(body))
				case !want.whole && (len(got) >= len(body) || tailOfLines(got) != cutReplyLine):
					t.Fatalf("client %d gets %d body lines, the last %.70q, want a part and the line that says so",
						client+1, len(got), tailOfLines(got))
				}
				if n := asked.Load(); n != want.asked {
					t.Errorf("client %d: %d ARTICLE commands at the spool server so far, want %d", client+1, n, want.asked)
				}
			}
		})
	}
}

// TestReaderCacheArticleWithCutLine: an article that has the line dreaderd puts under a part of
// an article in its own text. As the last line it cannot be told from the real one: every client
// gets the article whole, but it is not kept in the cache. With another line after it, or quoted
// in the last line, the article is cached like any other, and so is one that is shorter than the
// line.
func TestReaderCacheArticleWithCutLine(t *testing.T) {
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{"readercache": "on"}})
	for _, tc := range []struct {
		name  string
		body  []string
		asked int // ARTICLE commands for three clients
	}{
		{"short article", []string{"x"}, 1},
		{"last line", []string{"what does this mean?", cutReplyLine}, 3},
		{"not the last line", []string{cutReplyLine, "what does this mean?"}, 1},
		{"quoted", []string{"what does this mean?", "> " + cutReplyLine}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := msgID(t)
			head, _ := splitArticle(newArticle(id, "e2e.test", tc.name))
			if tc.name == "short article" {
				id = "<short@e2e.test>"
				head = []string{"Message-ID: " + id}
			}
			st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: tc.body})
			before := spool.Count("ARTICLE")
			for client := range 3 {
				c := s.Reader(t)
				c.ExpectCmd(220, "ARTICLE %s", id)
				if _, got := splitArticle(c.ReadDotLines()); !slices.Equal(got, tc.body) {
					t.Errorf("client %d gets the body %q, want %q", client+1, got, tc.body)
				}
				c.Close()
			}
			if n := spool.Count("ARTICLE") - before; n != tc.asked {
				t.Errorf("%d ARTICLE commands at the spool server for three clients, want %d", n, tc.asked)
			}
		})
	}
}
