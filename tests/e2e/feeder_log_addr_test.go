package e2e

// Since D-242 a feeder session matched by a dnewsfeeds name entry through the addresses the
// host cache has for it is named by that entry (HName), not by each server's PTR name, so the
// servers of a peer behind one name log their sessions under the same name. The lines that
// named the peer only by HName now end with addr=<the peer's address>.

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
)

// logAddrName is the dnewsfeeds name entry that the shim below resolves to two addresses.
const logAddrName = "multi.logaddr.test"

// logAddrSource is preloaded into diablo: getaddrinfo() of logAddrName answers 127.0.0.2 and
// 127.0.0.5 (one name, two servers) and writes the mark "MULTI <name>"; freeaddrinfo() frees
// such an answer itself. Every other name goes to the C library.
const logAddrSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <netdb.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <sys/types.h>
/*MARK*/
struct multi {
    struct addrinfo ai[2];
    struct sockaddr_in sin[2];
};
static struct multi *made[64];

int
getaddrinfo(const char *node, const char *service, const struct addrinfo *hints, struct addrinfo **res)
{
    static int (*real)(const char *, const char *, const struct addrinfo *, struct addrinfo **);
    static const char *ip[2] = { "127.0.0.2", "127.0.0.5" };
    struct multi *m;
    int i, slot;

    if (real == NULL)
	real = (int (*)(const char *, const char *, const struct addrinfo *, struct addrinfo **))
	    dlsym(RTLD_NEXT, "getaddrinfo");
    if (node == NULL || strcmp(node, "` + logAddrName + `") != 0)
	return real(node, service, hints, res);
    for (slot = 0; slot < 64 && made[slot] != NULL; ++slot)
	;
    if (slot == 64 || (m = calloc(1, sizeof(*m))) == NULL)
	return EAI_MEMORY;
    for (i = 0; i < 2; ++i) {
	m->sin[i].sin_family = AF_INET;
#ifdef SIN6_LEN
	m->sin[i].sin_len = sizeof(m->sin[i]);
#endif
	inet_pton(AF_INET, ip[i], &m->sin[i].sin_addr);
	m->ai[i].ai_family = AF_INET;
	m->ai[i].ai_socktype = SOCK_STREAM;
	m->ai[i].ai_protocol = IPPROTO_TCP;
	m->ai[i].ai_addrlen = sizeof(m->sin[i]);
	m->ai[i].ai_addr = (struct sockaddr *)&m->sin[i];
	m->ai[i].ai_next = (i == 0) ? &m->ai[1] : NULL;
    }
    made[slot] = m;
    shim_mark("MULTI %s", node);
    *res = &m->ai[0];
    return 0;
}

void
freeaddrinfo(struct addrinfo *ai)
{
    static void (*real)(struct addrinfo *);
    int i;

    for (i = 0; i < 64; ++i) {
	if (made[i] != NULL && ai == &made[i]->ai[0]) {
	    free(made[i]);
	    made[i] = NULL;
	    return;
	}
    }
    if (real == NULL)
	real = (void (*)(struct addrinfo *))dlsym(RTLD_NEXT, "freeaddrinfo");
    real(ai);
}
`

// logAddrSession returns the general log written from offset from until the end of the
// session from ip (its Disconnect line), after waiting for that line.
func logAddrSession(t *testing.T, s *Site, from int, ip string) string {
	t.Helper()
	end := regexp.MustCompile(`(?m)Disconnect \d+ from \S+ ` + regexp.QuoteMeta(ip) + ` \(`)
	var chunk string
	testkit.WaitFor(t, 10*time.Second, "the end of the session from "+ip+" in general.log", func() bool {
		chunk = generalLog(s)[from:]
		return end.MatchString(chunk)
	})
	return chunk
}

// TestFeederSessionLogsPeerAddress: dnewsfeeds label peer has the name entry
// multi.logaddr.test, which resolves to 127.0.0.2 and 127.0.0.5 (a preloaded getaddrinfo()).
// A session from 127.0.0.2 offers one good article (235) and one without Subject: (437); a
// session from 127.0.0.5 offers one good article. Both sessions are named multi.logaddr.test
// (the Connection lines). Expected: each session's status line ("multi.logaddr.test
// secs=... (N/sec)") and "Path element fails to match aliases" line (the label has no alias)
// end with " addr=<its own address>", and so do the 127.0.0.2 session's "header error in
// article" and "rejstats" lines. The sessions run one after the other, and each one's lines
// are those logged up to its Disconnect line (the general log has no pid). Fails on main: the
// lines end without the address ("(N/sec)", "err=N"), so the two servers cannot be told
// apart.
func TestFeederSessionLogsPeerAddress(t *testing.T) {
	if !preloadHost(false) {
		t.Skip("the resolver shim uses LD_PRELOAD")
	}
	so := preloadShim(t, "logaddr", withMark(logAddrSource))
	mark := filepath.Join(t.TempDir(), "mark")
	feeds := GlobalLabel + "label peer\n    inhost " + logAddrName + "\n    addgroup *\nend\n"
	s := NewSite(t, SiteOptions{
		Newsfeeds: feeds,
		Env:       []string{lockFaultEnv(so), "SHIM_MARK=" + mark},
	})
	if len(shimMarked(mark, "MULTI "+logAddrName)) == 0 {
		t.Fatalf("the getaddrinfo shim never answered %s: it does not take effect here (marks: %v)",
			logAddrName, shimMarks(mark))
	}

	offer := func(ip string, bad bool) {
		t.Helper()
		p := s.dialFrom(t, ip)
		defer p.Close()
		if !strings.HasPrefix(p.Greeting, "200 ") {
			t.Fatalf("greeting from %s: %q, want 200 (label peer by %s)", ip, p.Greeting, logAddrName)
		}
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "log addr", "body")))
		p.ExpectStatus(235, "IHAVE article from "+ip)
		if bad {
			id := msgID(t)
			var lines []string
			for _, l := range newArticle(id, "e2e.test", "log addr", "body") {
				if !strings.HasPrefix(l, "Subject:") {
					lines = append(lines, l)
				}
			}
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(lines))
			if code, line, err := p.ReadStatus(); err != nil || code != 437 {
				t.Fatalf("IHAVE without Subject: from %s: %d %q (%v), want 437", ip, code, line, err)
			}
		}
		p.ExpectCmd(205, "QUIT")
	}
	for _, c := range []struct {
		ip   string
		bad  bool     // also offer an article without Subject:
		kind []string // the lines that must be there: "<name> +<kind>", each ending with addr=ip
	}{
		{"127.0.0.2", true, []string{"secs=", "header error in article ", "rejstats ", "Path element fails to match aliases: "}},
		{"127.0.0.5", false, []string{"secs=", "Path element fails to match aliases: "}},
	} {
		from := len(generalLog(s))
		offer(c.ip, c.bad)
		log := logAddrSession(t, s, from, c.ip)
		conn := regexp.MustCompile(`Connection \d+ from (\S+) ` + regexp.QuoteMeta(c.ip) + ` \[peer\]`).FindStringSubmatch(log)
		if conn == nil || conn[1] != logAddrName {
			t.Errorf("session from %s: Connection line %q, want it named %s (D-242: the name entry)", c.ip, conn, logAddrName)
		}
		for _, k := range c.kind {
			re := regexp.MustCompile(`(?m)^.*diablo(\[\d+\])?: ` + regexp.QuoteMeta(logAddrName) + ` +` + regexp.QuoteMeta(k) + `.*$`)
			got := re.FindAllString(log, -1)
			if len(got) == 0 {
				t.Errorf("session from %s: no line %q", c.ip, logAddrName+" "+k+"...")
			}
			for _, l := range got {
				if !strings.HasSuffix(l, " addr="+c.ip) {
					t.Errorf("session from %s: line does not end with addr=%s:\n%s", c.ip, c.ip, l)
				}
			}
		}
	}
}
