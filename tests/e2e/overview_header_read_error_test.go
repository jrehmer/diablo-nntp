package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// overHeadFailSource is an LD_PRELOAD shim: while the file $OVERHEAD_ON exists, calls on a descriptor
// whose path ends in $OVERHEAD_PATH fail with EIO, as on a disk with errors. $OVERHEAD_CALL:
//
//	read	each read()
//	once	the first read() of the process
//	short	each read() gives 10 bytes only, so the header comes in parts
//	part	a read() from the start fails or gives 10 bytes only, in turns; the next one fails
//	end	a read() from the start gives 10 bytes only, the next one the end of the file
//	lseek	each lseek(), and the read() before it gives 10 bytes only
//	fstat	each fstat()
//	fstat2	the fstat() after a read(), which gives 10 bytes only
//	pwrite	each pwrite()
const overHeadFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#if defined(__NetBSD__)
#define REAL_FSTAT "__fstat50"	/* <sys/stat.h> renames fstat() to this */
#else
#define REAL_FSTAT "fstat"
#endif
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
static int cut;		/* the last read() has given 10 bytes only */

static const char *
failing(int fd)
{
    const char *call = getenv("OVERHEAD_CALL");
    const char *on = getenv("OVERHEAD_ON");
    const char *suffix = getenv("OVERHEAD_PATH");
    char path[4096];
    size_t n, m;
    int e = errno, r;

    if (call == NULL || on == NULL || suffix == NULL)
	return "";
    r = access(on, F_OK);
    errno = e;
    if (r != 0)
	return "";
    fdpath(fd, path, sizeof(path));
    n = strlen(path);
    m = strlen(suffix);
    errno = e;
    return (n < m || strcmp(path + n - m, suffix) != 0) ? "" : call;
}

ssize_t
read(int fd, void *buf, size_t len)
{
    static int calls;
    const char *call = failing(fd);

    if (strcmp(call, "read") == 0 || (strcmp(call, "once") == 0 && calls++ == 0)) {
	errno = EIO;
	return -1;
    }
    if (strcmp(call, "part") == 0 || strcmp(call, "end") == 0) {
	int start = ((off_t (*)(int, off_t, int))dlsym(RTLD_NEXT, "lseek"))(fd, 0, SEEK_CUR) == 0;

	if (!start && strcmp(call, "end") == 0)
	    return 0;
	cut = start && !cut;
	if (!start || (cut && strcmp(call, "part") == 0)) {
	    errno = EIO;
	    return -1;
	}
	len = len > 10 ? 10 : len;
    }
    if (len > 10 && (strcmp(call, "short") == 0 ||
	((strcmp(call, "lseek") == 0 || strcmp(call, "fstat2") == 0) && !cut))) {
	cut = 1;
	len = 10;
    }
    return ((ssize_t (*)(int, void *, size_t))dlsym(RTLD_NEXT, "read"))(fd, buf, len);
}

#ifdef __GLIBC__
ssize_t
__read_chk(int fd, void *buf, size_t len, size_t buflen)
{
    (void)buflen;
    return read(fd, buf, len);
}
#endif

#define SHIM(FSTAT, REAL, ST, LSEEK, NAME, OFF, PWRITE, PNAME)				\
ssize_t											\
PWRITE(int fd, const void *buf, size_t len, OFF pos)					\
{											\
    if (strcmp(failing(fd), "pwrite") == 0) {						\
	errno = EIO;									\
	return -1;									\
    }											\
    return ((ssize_t (*)(int, const void *, size_t, OFF))dlsym(RTLD_NEXT, PNAME))(fd, buf, len, pos);	\
}											\
int											\
FSTAT(int fd, struct ST *st)								\
{											\
    const char *call = failing(fd);							\
											\
    if (strcmp(call, "fstat") == 0 || (strcmp(call, "fstat2") == 0 && cut)) {		\
	cut = 0;									\
	errno = EIO;									\
	return -1;									\
    }											\
    return ((int (*)(int, struct ST *))dlsym(RTLD_NEXT, REAL))(fd, st);			\
}											\
OFF											\
LSEEK(int fd, OFF off, int whence)							\
{											\
    if (strcmp(failing(fd), "lseek") == 0) {						\
	cut = 0;									\
	errno = EIO;									\
	return -1;									\
    }											\
    return ((OFF (*)(int, OFF, int))dlsym(RTLD_NEXT, NAME))(fd, off, whence);		\
}

SHIM(fstat, REAL_FSTAT, stat, lseek, "lseek", off_t, pwrite, "pwrite")
#ifdef __GLIBC__	/* the names they have with _FILE_OFFSET_BITS=64 */
SHIM(fstat64, "fstat64", stat64, lseek64, "lseek64", off64_t, pwrite64, "pwrite64")
#endif
`

func overHeadFailShim(t *testing.T) string {
	t.Helper()
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes fstat(), which glibc before 2.33 does not export (programs call __fxstat)")
	}
	return preloadShim(t, "overhead", overHeadFailSource)
}

// overHeadSite is a reader with the articles 1 to 3 in e2e.test, stopped, and its index file.
func overHeadSite(t *testing.T) (s *Site, st *fakeserver.Store, ids []string, over string) {
	t.Helper()
	st, spool := spoolStore(t)
	post := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{})})
	s = NewReaderSite(t, ReaderOptions{Spool: spool, Post: post, Config: map[string]string{"readergrouphash": "hierarchy"},
		Files: map[string]string{"dcontrol.ctl": "cancel:*:*:doit\n"}})
	for range 3 {
		ids = append(ids, msgID(t))
		feedReader(t, s, st, "e2e.test", newArticle(ids[len(ids)-1], "e2e.test", "kept", "body"))
	}
	s.Proc.Stop()
	return s, st, ids, filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "o.0.e2e.test")
}

// TestReaderOverviewHeaderReadError (D-781): dreaderd cannot read the header of an index that is
// there. It took that for a new file, cut it and made it again: the group was empty for the readers. A
// failed fstat() made it try again without end. Now the file stays as it is, the log has the reason,
// and the group is answered as one whose index cannot be opened: no articles, and 400 for a new one
// from the feed, which is offered again later and then gets the next number. A cancel that names the
// group gets 400 too (D-787). When the disk works again the group is there, without a restart. One failed read alone (once) does no harm, as the header is
// read twice, nor does a header that comes in parts (short).
func TestReaderOverviewHeaderReadError(t *testing.T) {
	so := overHeadFailShim(t)
	for _, call := range []string{"read", "once", "short", "part", "end", "lseek", "fstat", "fstat2"} {
		t.Run(call, func(t *testing.T) {
			s, st, ids, over := overHeadSite(t)
			before, err := os.ReadFile(over)
			if err != nil {
				t.Fatal(err)
			}
			on := filepath.Join(s.Dir, "on")
			touch(t, on)
			startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL="+call, "OVERHEAD_PATH=/o.0.e2e.test", "OVERHEAD_ON="+on)
			c := s.Reader(t)
			c.Deadline = 15 * time.Second
			list := func() []string {
				t.Helper()
				c.ExpectCmd(211, "GROUP e2e.test")
				c.ExpectCmd(224, "OVER 1-")
				return c.ReadDotLines()
			}
			unchanged := func(after string) {
				t.Helper()
				if b, _ := os.ReadFile(over); !bytes.Equal(b, before) {
					t.Fatalf("after %s: the index of e2e.test has changed (%d bytes, were %d)", after, len(b), len(before))
				}
			}
			id := msgID(t)
			art := newArticle(id, "e2e.test", "arrives", "body")
			if call != "once" && call != "short" {
				if l := list(); len(l) != 0 {
					t.Errorf("OVER: %q, want no articles while the index cannot be read", l)
				}
				unchanged("OVER")
				c.ExpectCmd(423, "STAT 1")
				if log := generalLog(s); !strings.Contains(log, "error reading overview index for e2e.test: ") || !strings.Contains(log, over) {
					t.Errorf("no log line with the reason:\n%s", log)
				}
				c.ExpectPost(240, []byte(client.Stuff(newArticle(msgID(t), "e2e.test", "posted", "body"))))
				unchanged("POST")
				offerFails(t, s, "IHAVE", id, art)
				unchanged("IHAVE")
				wantNE(t, s, "e2e.test", 3)
				cancel := cancelArticle(t, ids[0], "e2e.test")
				offerFails(t, s, "IHAVE", headerValue(cancel, "Message-ID"), cancel)
				unchanged("the cancel")
				if err := os.Remove(on); err != nil {
					t.Fatal(err)
				}
			}
			if l := list(); len(l) != 3 {
				t.Errorf("OVER lists %d articles, want the 3 from before: %q", len(l), l)
			}
			feedReader(t, s, st, "e2e.test", art)
			want := ids[:3:3]
			want = append(want, id)
			testkit.WaitFor(t, testkit.Deadline(), "article 4", func() bool { return len(list()) == 4 })
			for i, l := range list() {
				if f := strings.Split(l, "\t"); len(f) < 5 || f[0] != string(rune('1'+i)) || f[4] != want[i] {
					t.Errorf("OVER line %d: %q, want %s", i+1, l, want[i])
				}
			}
		})
	}
}

// TestReaderOverviewHeaderCut (D-781): an index that is really too short for its header is still made
// again, and the group takes articles.
func TestReaderOverviewHeaderCut(t *testing.T) {
	for _, size := range []int64{0, 10} {
		s, st, _, over := overHeadSite(t)
		if err := os.Truncate(over, size); err != nil {
			t.Fatal(err)
		}
		startReaderEnv(t, s)
		id := msgID(t)
		feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "after", "body"))
		c := s.Reader(t)
		c.ExpectCmd(211, "GROUP e2e.test")
		c.ExpectCmd(224, "OVER 1-")
		if l := c.ReadDotLines(); len(l) != 1 || !strings.HasPrefix(l[0], "4\t") || !strings.Contains(l[0], id) {
			t.Errorf("index of %d bytes: OVER lists %q, want article 4 alone", size, l)
		}
	}
}

// TestDcancelOverviewHeaderReadError (D-781): as TestReaderOverviewHeaderReadError for dcancel -r. It says
// why, goes on with the next line, and the index stays as it is; later the cancel works.
func TestDcancelOverviewHeaderReadError(t *testing.T) {
	so := overHeadFailShim(t)
	for _, call := range []string{"read", "once", "short", "part", "end", "lseek", "fstat", "fstat2"} {
		t.Run(call, func(t *testing.T) {
			s, _, over := overReaderSite(t)
			before, err := os.ReadFile(over)
			if err != nil {
				t.Fatal(err)
			}
			on := filepath.Join(s.Dir, "on")
			touch(t, on)
			// dcancel with a time limit: it must not try without end
			done := make(chan struct{})
			var out string
			go func() {
				defer close(done)
				out, err = runWith(t, s, "e2e.test:1\ne2e.other:1\n", []string{lockFaultEnv(so), "OVERHEAD_CALL=" + call,
					"OVERHEAD_PATH=/o.0.e2e.test", "OVERHEAD_ON=" + on}, "dcancel", "-r")
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				os.Remove(on)
				<-done
				t.Fatal("dcancel did not end while the index could not be read")
			}
			if err != nil {
				t.Errorf("dcancel -r: %v", err)
			}
			want := []string{"e2e.test: overview read failed: ", "Unable to cancel 1 in e2e.test", "1 in e2e.other cancelled"}
			harmless := call == "once" || call == "short"
			if harmless {
				want = []string{"1 in e2e.test cancelled", "1 in e2e.other cancelled"}
			}
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in the output of dcancel -r:\n%s", w, out)
				}
			}
			if harmless {
				return
			}
			if after, _ := os.ReadFile(over); !bytes.Equal(before, after) {
				t.Errorf("dcancel changed %s:\n%s", over, out)
			}
			if out, err := runWith(t, s, "e2e.test:1\n", nil, "dcancel", "-r"); err != nil || !strings.Contains(out, "1 in e2e.test cancelled") {
				t.Errorf("dcancel -r when the index can be read: %v\n%s", err, out)
			}
		})
	}
}

// crossSite is overHeadSite with one article in e2e.other too.
func crossSite(t *testing.T) (s *Site, st *fakeserver.Store, over string) {
	t.Helper()
	s, st, _, over = overHeadSite(t)
	st.AddGroup("e2e.other", "other")
	startReaderEnv(t, s)
	feedReader(t, s, st, "e2e.other", newArticle(msgID(t), "e2e.other", "kept", "body"))
	s.Proc.Stop()
	return s, st, over
}

// crossOver is what OVER lists in group.
func crossOver(t *testing.T, s *Site, group string) []string {
	t.Helper()
	c := s.Reader(t)
	defer c.Close()
	c.ExpectCmd(211, "GROUP %s", group)
	c.ExpectCmd(224, "OVER 1-")
	return c.ReadDotLines()
}

// TestReaderOverviewHeaderCrosspost (D-781): an article to e2e.other and e2e.test while the index
// of e2e.test cannot be read (read) or opened (open: a directory has its name). Each offer gets 400
// and writes to neither group: both offers that follow would write it to e2e.other again. In both
// orders of the Newsgroups line. Then the index works again, and the next offer gets 235 and one
// record in each group, with the next number.
//
// With readerxrefslavehost (slave) the numbers come with the article in Xref, and a new offer makes
// no second record: e2e.other gets its one with the first offer, although each offer gets 400, and
// e2e.test gets its one after the repair.
func TestReaderOverviewHeaderCrosspost(t *testing.T) {
	so := overHeadFailShim(t)
	for _, call := range []string{"read", "open", "slave/read", "slave/open"} {
		for _, order := range []struct{ name, groups string }{
			{"healthy-first", "e2e.other,e2e.test"}, {"healthy-last", "e2e.test,e2e.other"},
		} {
			t.Run(call+"/"+order.name, func(t *testing.T) {
				s, st, over := crossSite(t)
				kind, slave := strings.CutPrefix(call, "slave/")
				if slave {
					addConfig(t, s, "readerxrefslavehost\t"+PathHost)
				}
				on := filepath.Join(s.Dir, "on")
				if kind == "open" {
					if err := os.Rename(over, over+".aside"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(over, 0o755); err != nil {
						t.Fatal(err)
					}
				} else {
					touch(t, on)
				}
				startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL=read", "OVERHEAD_PATH=/o.0.e2e.test", "OVERHEAD_ON="+on)
				id := msgID(t)
				art := newArticle(id, order.groups, "cross", "body")
				if slave {
					art = append([]string{"Xref: " + PathHost + " e2e.other:4 e2e.test:4"}, art...)
				}
				// e2e.other has its article 1, and in slave mode the crosspost as article 4, once.
				once := func(after string) {
					t.Helper()
					testkit.WaitFor(t, testkit.Deadline(), "the crosspost in e2e.other", func() bool { return len(crossOver(t, s, "e2e.other")) >= 2 })
					l := crossOver(t, s, "e2e.other")
					if len(l) != 2 || !strings.HasPrefix(l[1], "4\t") || strings.Count(strings.Join(l, "\n"), "\t"+id+"\t") != 1 {
						t.Errorf("e2e.other after %s: %q, want 2 lines, the second article 4, %s", after, l, id)
					}
				}
				for i := range 3 {
					offerFails(t, s, "IHAVE", id, art)
					if slave && i == 0 {
						once("the first offer")
					}
				}
				if slave {
					once("3 offers")
				} else {
					wantNE(t, s, "e2e.other", 1)
					wantNE(t, s, "e2e.test", 3)
					if l := crossOver(t, s, "e2e.other"); len(l) != 1 {
						t.Errorf("e2e.other after 3 offers: %q, want its one article", l)
					}
				}
				if kind == "open" {
					if err := os.Remove(over); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(over+".aside", over); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Remove(on); err != nil {
					t.Fatal(err)
				}
				feedReader(t, s, st, "e2e.test", art)
				for group, want := range map[string]int{"e2e.other": 2, "e2e.test": 4} {
					testkit.WaitFor(t, testkit.Deadline(), group, func() bool { return len(crossOver(t, s, group)) >= want })
					l := crossOver(t, s, group)
					if len(l) != want || strings.Count(strings.Join(l, "\n"), "\t"+id+"\t") != 1 {
						t.Errorf("%s after the repair: %q, want %d lines, one of them %s", group, l, want, id)
					}
				}
			})
		}
	}
}

// TestReaderOverviewHeaderSmallCache (D-781): readerovcache 1 and a crosspost to e2e.other and
// e2e.test, when the index of e2e.test is open in the feed process and can no longer be read. The
// article is in both groups or in neither: opening e2e.other must not close e2e.test between the
// check and the write. In one order of the Newsgroups line e2e.test is checked first and held, and
// the first offer is accepted; in the other, opening e2e.other has closed it before its check, and
// the offer gets 400. Then the index can be read again: each group has the article once.
func TestReaderOverviewHeaderSmallCache(t *testing.T) {
	so := overHeadFailShim(t)
	for _, order := range []struct{ name, groups string }{
		{"healthy-first", "e2e.other,e2e.test"}, {"healthy-last", "e2e.test,e2e.other"},
	} {
		t.Run(order.name, func(t *testing.T) {
			s, st, _ := crossSite(t)
			addConfig(t, s, "readerovcache\t1")
			on := filepath.Join(s.Dir, "on")
			startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL=read", "OVERHEAD_PATH=/o.0.e2e.test", "OVERHEAD_ON="+on)
			feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "opens it", "body"))
			touch(t, on)
			id := msgID(t)
			art := newArticle(id, order.groups, "cross", "body")
			p := s.dialFrom(t, PeerIP)
			defer p.Close()
			p.ExpectCmd(335, "IHAVE %s", id)
			p.MustSend(client.Stuff(art))
			code, line, err := p.ReadStatus()
			if err != nil || code != 235 && code != 400 {
				t.Fatalf("IHAVE: %d %q %v, want 235 or 400", code, line, err)
			}
			t.Logf("first offer: %s", line)
			if err := os.Remove(on); err != nil {
				t.Fatal(err)
			}
			if code == 400 {
				wantNE(t, s, "e2e.other", 1)
				wantNE(t, s, "e2e.test", 4)
				if l := crossOver(t, s, "e2e.other"); len(l) != 1 {
					t.Errorf("e2e.other after the 400: %q, want its one article", l)
				}
				feedReader(t, s, st, "e2e.test", art)
			}
			for group, want := range map[string]int{"e2e.other": 2, "e2e.test": 5} {
				testkit.WaitFor(t, testkit.Deadline(), group, func() bool { return len(crossOver(t, s, group)) >= want })
				l := crossOver(t, s, group)
				if len(l) != want || strings.Count(strings.Join(l, "\n"), "\t"+id+"\t") != 1 {
					t.Errorf("%s: %q, want %d lines, one of them %s", group, l, want, id)
				}
			}
		})
	}
}

// TestReaderOverviewCrosspostManyGroups (D-781): a crosspost to 70 groups with readerovcache 1, more
// than the feed holds at once while it writes. It is accepted, each group has it once, and afterwards
// no more index is open than the cache allows (counted on Linux).
func TestReaderOverviewCrosspostManyGroups(t *testing.T) {
	st, spool := spoolStore(t)
	var groups []string
	for i := range 70 {
		g := fmt.Sprintf("e2e.g%02d", i)
		groups = append(groups, g)
		st.AddGroup(g, "many")
	}
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": "hierarchy", "readerovcache": "1"}})
	// the overview files open in the dreaderd processes, and how many of them are indexes
	open := func() (files, indexes int, ok bool) {
		for _, pid := range sitePids(t, s, "dreaderd") {
			names, listed := openFiles(pid, "/spool/group/e2e/")
			ok = ok || listed
			for _, n := range names {
				files++
				if strings.HasPrefix(filepath.Base(n), "o.") {
					indexes++
				}
			}
		}
		return files, indexes, ok
	}
	feedReader(t, s, st, groups[0], newArticle(msgID(t), groups[0], "one", "body"))
	before, _, ok := open()
	id := msgID(t)
	feedReader(t, s, st, groups[0], newArticle(id, strings.Join(groups, ","), "many", "body"))
	if after, indexes, _ := open(); ok && (indexes != 1 || after > before) {
		t.Errorf("open overview files after the crosspost: %d, %d of them indexes; before it: %d, want 1 index", after, indexes, before)
	}
	for i, g := range groups {
		want := 1
		if i == 0 {
			want = 2
		}
		testkit.WaitFor(t, testkit.Deadline(), g, func() bool { return len(crossOver(t, s, g)) >= want })
		l := crossOver(t, s, g)
		if len(l) != want || strings.Count(strings.Join(l, "\n"), "\t"+id+"\t") != 1 {
			t.Errorf("%s: %q, want %d lines, one of them %s", g, l, want, id)
		}
	}
}

// TestReaderOverviewCrosspostFewDescriptors (D-781): a crosspost to 60 groups, none open before,
// with readerovcache 1 and a limit of 100 open files (soft and hard, so dreaderd cannot raise it).
// The feed process has fewer than 40 files open anyway: the 60 indexes fit, the 60 indexes and
// their 60 data files do not. It is accepted at the first offer, each group has it once, and
// afterwards no more is open than the cache allows (counted on Linux). The index of a group that
// is written has to be given back for that: held to the end, the files cannot be closed, and the
// offer gets 400 when some groups have the article already.
func TestReaderOverviewCrosspostFewDescriptors(t *testing.T) {
	st, spool := spoolStore(t)
	var groups []string
	for i := range 60 {
		g := fmt.Sprintf("e2e.g%02d", i)
		groups = append(groups, g)
		st.AddGroup(g, "many")
	}
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: groups,
		Config: map[string]string{"readergrouphash": "hierarchy", "readerovcache": "1"}})
	s.Proc.Stop()
	startFewDescriptors(t, s)
	id := msgID(t)
	art := newArticle(id, strings.Join(groups, ","), "many", "body")
	// how many groups have the article, and how many records it has in them together (a group
	// without one answers OVER with 423)
	has := func() (n, records int) {
		t.Helper()
		c := s.Reader(t)
		defer c.Close()
		for _, g := range groups {
			c.ExpectCmd(211, "GROUP %s", g)
			if code, _ := c.Cmd("OVER 1-"); code == 224 {
				if k := strings.Count(strings.Join(c.ReadDotLines(), "\n"), "\t"+id+"\t"); k > 0 {
					n, records = n+1, records+k
				}
			}
		}
		return n, records
	}
	offer := func() (int, string) {
		t.Helper()
		p := s.dialFrom(t, PeerIP)
		defer p.Close()
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
		code, line, err := p.ReadStatus()
		if err != nil {
			t.Fatal(err)
		}
		return code, line
	}
	if code, line := offer(); code != 235 {
		time.Sleep(time.Second)
		n1, r1 := has()
		code2, line2 := offer()
		time.Sleep(time.Second)
		n2, r2 := has()
		t.Fatalf("first offer: %q, then %d records in %d of %d groups; second offer: %q (%d), then %d records in %d groups",
			line, r1, n1, len(groups), line2, code2, r2, n2)
	}
	// before a reader process opens one of the indexes
	files, indexes, all := 0, 0, 0
	for _, pid := range sitePids(t, s, "dreaderd") {
		if names, ok := openFiles(pid, "/spool/group/e2e/"); ok && len(names) > 0 {
			for _, n := range names {
				files++
				if strings.HasPrefix(filepath.Base(n), "o.") {
					indexes++
				}
			}
			every, _ := openFiles(pid, "")
			all = len(every)
		}
	}
	if runtime.GOOS == "linux" {
		t.Logf("overview files open: %d, %d of them indexes; files open in all in that process: %d", files, indexes, all)
		if indexes != 1 || files > 2 {
			t.Errorf("open overview files after the crosspost: %d, %d of them indexes, want 1 index and its data file at most", files, indexes)
		}
	}
	testkit.WaitFor(t, testkit.Deadline(), "the last group", func() bool { return len(crossOver(t, s, groups[59])) > 0 })
	for _, g := range groups {
		if l := crossOver(t, s, g); len(l) != 1 || !strings.Contains(l[0], "\t"+id+"\t") {
			t.Errorf("%s: %q, want one line, %s", g, l, id)
		}
	}
}

// TestReaderOverviewCrosspostNoDataFile (D-781): as TestReaderOverviewCrosspostFewDescriptors, with
// a limit of the files that the feed process has open anyway and the 60 indexes: not one data file
// can be opened. The offer gets 400 and no group has a record. With 100 open files one offer is
// accepted and each group has the article once. Linux only: the open files are counted in /proc.
func TestReaderOverviewCrosspostNoDataFile(t *testing.T) {
	crosspostNoDataFile(t, false)
}

// TestReaderOverviewCrosspostWarmGroup (D-783): the same, but the feed process has the index and the
// data file of the last of the 60 groups open already, and there is room for the other 59 indexes
// alone. That group needs no descriptor to be written, and it was, although the article got 400
// for the groups before it: each offer added a copy there.
func TestReaderOverviewCrosspostWarmGroup(t *testing.T) {
	crosspostNoDataFile(t, true)
}

func crosspostNoDataFile(t *testing.T, targetWarm bool) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the open files of the feed process are counted in /proc")
	}
	st, spool := spoolStore(t)
	var groups []string
	for i := range 60 {
		g := fmt.Sprintf("e2e.g%02d", i)
		groups = append(groups, g)
		st.AddGroup(g, "many")
	}
	st.AddGroup("e2e.warm", "one article first")
	warm := "e2e.warm"
	if targetWarm {
		warm = groups[59]
	}
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append(slices.Clone(groups), "e2e.warm"),
		Config: map[string]string{"readergrouphash": "hierarchy", "readerovcache": "1"}})
	s.Proc.Stop()
	// start runs dreaderd with a limit of n open files and returns a peer connection that has
	// fed one article, so that the feed process has open what it keeps
	start := func(n int) *client.Conn {
		t.Helper()
		startWithDescriptors(t, s, n)
		p := s.dialFrom(t, PeerIP)
		id := msgID(t)
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, warm, "first", "body")))
		p.ExpectStatus(235, "IHAVE "+id)
		return p
	}
	records := func(id string) (n int) {
		t.Helper()
		c := s.Reader(t)
		defer c.Close()
		for _, g := range groups {
			c.ExpectCmd(211, "GROUP %s", g)
			if code, _ := c.Cmd("OVER 1-"); code == 224 {
				n += strings.Count(strings.Join(c.ReadDotLines(), "\n"), "\t"+id+"\t")
			}
		}
		return n
	}

	p := start(100)
	m := regexp.MustCompile(`forked feed child process (\d+)`).FindStringSubmatch(s.Proc.Stderr())
	if m == nil {
		t.Fatalf("no feed process in:\n%s", s.Proc.Stderr())
	}
	pid, _ := strconv.Atoi(m[1])
	all, _ := openFiles(pid, "")
	over, _ := openFiles(pid, "/spool/group/e2e/")
	open := len(all) - len(over) // the overview files are closed for the next group
	if targetWarm {
		open++ // the data file of the warm group stays open
	}
	p.Close()
	s.Proc.Stop()

	// The process can have some files fewer open than the one that was counted: go down until the
	// first data file cannot be opened. Above that limit the article is accepted.
	var id string
	var art []string
	for n := open + len(groups); ; n-- {
		if n < open+len(groups)-5 {
			t.Fatalf("accepted with %d to %d open files, want 400 Error writing data", n+1, open+len(groups))
		}
		p := start(n)
		id = msgID(t)
		art = newArticle(id, strings.Join(groups, ","), "many", "body")
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(art))
		code, line, err := p.ReadStatus()
		if err == nil && code == 235 {
			p.Close()
			s.Proc.Stop()
			continue
		}
		if err != nil || line != "400 Error writing data" {
			t.Fatalf("limit %d: %d %q %v, want 400 Error writing data", n, code, line, err)
		}
		wantClosed(t, p, fmt.Sprintf("limit %d", n)) // one 400, not one for each group
		p.Close()
		time.Sleep(time.Second) // for the records that are still written
		if got := records(id); got != 0 {
			t.Fatalf("limit %d: after the 400: %d records, want none", n, got)
		}
		// it was a data file that could not be opened, not an index
		if log := generalLog(s); !strings.Contains(log, "error locking overview data for e2e.g00: ") {
			t.Errorf("limit %d: no failed data file in the log:\n%s", n, log)
		}
		s.Proc.Stop()
		break
	}

	startFewDescriptors(t, s)
	feedReader(t, s, st, groups[0], art)
	for _, g := range groups {
		lines := func() int { return strings.Count(strings.Join(crossOver(t, s, g), "\n"), "\t"+id+"\t") }
		testkit.WaitFor(t, testkit.Deadline(), g, func() bool { return lines() > 0 })
		if n := lines(); n != 1 {
			t.Errorf("%s: %d lines of %s, want one", g, n, id)
		}
	}
}

// TestReaderOverviewHeaderMovedAway (D-781): the error stays: an article from a feed gets 400 and
// the index file stays as it is. Then dreaderd is stopped, the file moved away and dreaderd started
// again (the disk then reads well: the new file is another one). The next article makes a new
// index: the group lists it alone, with the next number.
func TestReaderOverviewHeaderMovedAway(t *testing.T) {
	so := overHeadFailShim(t)
	s, st, _, over := overHeadSite(t)
	before, err := os.ReadFile(over)
	if err != nil {
		t.Fatal(err)
	}
	on := filepath.Join(s.Dir, "on")
	touch(t, on)
	env := []string{lockFaultEnv(so), "OVERHEAD_CALL=read", "OVERHEAD_PATH=/o.0.e2e.test", "OVERHEAD_ON=" + on}
	startReaderEnv(t, s, env...)
	refused := msgID(t)
	offerFails(t, s, "IHAVE", refused, newArticle(refused, "e2e.test", "refused", "body"))
	wantNE(t, s, "e2e.test", 3)
	s.Proc.Stop()
	if b, _ := os.ReadFile(over); !bytes.Equal(b, before) {
		t.Fatalf("the index of e2e.test has changed (%d bytes, were %d)", len(b), len(before))
	}
	if err := os.Rename(over, over+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(on); err != nil {
		t.Fatal(err)
	}
	startReaderEnv(t, s, env...)
	id := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(id, "e2e.test", "after", "body"))
	testkit.WaitFor(t, testkit.Deadline(), "the new article", func() bool { return len(crossOver(t, s, "e2e.test")) > 0 })
	if l := crossOver(t, s, "e2e.test"); len(l) != 1 || !strings.HasPrefix(l[0], "4\t") || !strings.Contains(l[0], id) {
		t.Errorf("OVER lists %q, want article 4 alone", l)
	}
}

// TestReaderOverviewLastNoIndex (D-781): LAST in a group whose index can no longer be opened looks
// for it once, as NEXT does, not once for each number below the current article.
func TestReaderOverviewLastNoIndex(t *testing.T) {
	st, spool := spoolStore(t)
	st.AddGroup("e2e.other", "other")
	// one cached index in one reader process: the one of e2e.other puts out that of e2e.test
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Config: map[string]string{
		"readergrouphash": "hierarchy", "readerforks": "1", "readerovcache": "1"}})
	for range 5 {
		feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "one", "body"))
	}
	feedReader(t, s, st, "e2e.other", newArticle(msgID(t), "e2e.other", "one", "body"))
	over := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), "e2e", "o.0.e2e.test")
	c, other := s.Reader(t), s.Reader(t)
	c.ExpectCmd(211, "GROUP e2e.test")
	testkit.WaitFor(t, testkit.Deadline(), "article 5", func() bool { code, _, _ := c.TryCmd("STAT 5"); return code == 223 })
	other.ExpectCmd(211, "GROUP e2e.other")
	other.ExpectCmd(223, "STAT 1")
	if err := os.Rename(over, over+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(over, 0o755); err != nil {
		t.Fatal(err)
	}
	const line = "Error on overview open/create for group e2e.test: "
	before := strings.Count(generalLog(s), line)
	c.ExpectCmd(422, "LAST")
	c.ExpectCmd(111, "DATE")
	testkit.WaitFor(t, testkit.Deadline(), "the log line", func() bool { return strings.Count(generalLog(s), line) > before })
	time.Sleep(200 * time.Millisecond)
	if n := strings.Count(generalLog(s), line) - before; n != 1 {
		t.Errorf("LAST wrote %d log lines about the index, want 1", n)
	}
}

// feedErrorSite is a stopped reader with e2e.test, e2e.other and groups, each with one article, and
// dcontrol.ctl as given.
func feedErrorSite(t *testing.T, dcontrol string, groups ...string) (*Site, *fakeserver.Store) {
	t.Helper()
	st, spool := spoolStore(t)
	groups = append([]string{"e2e.test", "e2e.other"}, groups...)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Groups: append(slices.Clone(groups), "e2e.empty"),
		Config: map[string]string{"readergrouphash": "hierarchy", "readercanlock": "all"}, Files: map[string]string{"dcontrol.ctl": dcontrol}})
	for _, g := range groups {
		st.AddGroup(g, "x")
		art := newArticle(msgID(t), g, "first", "body")
		if kind, ok := strings.CutPrefix(g, "control."); ok {
			art = withHeaders(art, "Control: "+kind) // no argument: not carried out
		}
		feedReader(t, s, st, g, art)
	}
	s.Proc.Stop()
	return s, st
}

// blockDataFile puts a directory in the place of the data file of the articles 0 to 255 of group, so
// that dreaderd cannot open it. The function it returns puts the file back.
func blockDataFile(t *testing.T, s *Site, group string) (unblock func()) {
	t.Helper()
	dir, _, _ := strings.Cut(group, ".")
	data := filepath.Join(strings.TrimSpace(s.Run(t, "dpath", "group")), dir, "d.0."+group)
	if err := os.Rename(data, data+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(data); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(data+".aside", data); err != nil {
			t.Fatal(err)
		}
	}
}

// countOver is how many records of the article id OVER lists in group.
func countOver(t *testing.T, s *Site, group, id string) int {
	t.Helper()
	return strings.Count(strings.Join(crossOver(t, s, group), "\n"), "\t"+id+"\t")
}

// TestReaderOverviewCrosspostWriteFails (D-783): a crosspost to five groups; the data files of the
// second and the fourth cannot be opened. Three offers: one 400 each. With own numbers no group has
// the article: the record in the first is taken back, the others are not written, and all numbers go
// back. Another article then takes the number in the last group, and no Xref names it for the first
// article. In xref slave mode the groups that can be written have it from the first offer on, once.
// After the repair one offer writes it where it is missing.
func TestReaderOverviewCrosspostWriteFails(t *testing.T) {
	groups := []string{"e2e.a", "e2e.b", "e2e.c", "e2e.d", "e2e.e"}
	for _, slave := range []bool{false, true} {
		t.Run(fmt.Sprintf("slave=%v", slave), func(t *testing.T) {
			s, st := feedErrorSite(t, "", groups...)
			if slave {
				addConfig(t, s, "readerxrefslavehost\t"+PathHost)
			}
			unblockB, unblockD := blockDataFile(t, s, "e2e.b"), blockDataFile(t, s, "e2e.d")
			startReaderEnv(t, s)
			id := msgID(t)
			art := newArticle(id, strings.Join(groups, ","), "cross", "body")
			if slave {
				x := "Xref: " + PathHost
				for _, g := range groups {
					x += " " + g + ":2"
				}
				art = append([]string{x}, art...)
			}
			for range 3 {
				offerFails(t, s, "IHAVE", id, art)
			}
			want := make([]int, len(groups))
			if slave {
				want = []int{1, 0, 1, 0, 1}
			}
			for i, g := range groups {
				if slave {
					wantNE(t, s, g, 2)
				} else {
					wantNE(t, s, g, 1)
				}
				testkit.WaitFor(t, testkit.Deadline(), g, func() bool { return countOver(t, s, g, id) >= want[i] })
				if n := countOver(t, s, g, id); n != want[i] {
					t.Errorf("%s after 3 offers: %d records, want %d", g, n, want[i])
				}
				if n := strings.Count(generalLog(s), " - "+id+" "+g+":2"); n != 3 && !slave {
					t.Errorf("%s: %d log lines of an article that is not there, want 3", g, n)
				}
			}
			if !slave {
				feedReader(t, s, st, "e2e.e", newArticle(msgID(t), "e2e.e", "another", "body"))
				wantNE(t, s, "e2e.e", 2)
			}
			s.Proc.Stop()
			unblockB()
			unblockD()
			startReaderEnv(t, s)
			feedReader(t, s, st, "e2e.a", art)
			for _, g := range groups {
				testkit.WaitFor(t, testkit.Deadline(), g, func() bool { return countOver(t, s, g, id) > 0 })
				if got := countOver(t, s, g, id); got != 1 {
					t.Errorf("%s after the repair: %d records, want 1", g, got)
				}
			}
		})
	}
}

// TestControlArticleNotWritten (D-786): a newgroup and an rmgroup whose article gets 400, as the
// index of control.newgroup or control.rmgroup cannot be read (index) or its data file not be
// opened (data). Nothing is carried out with three offers, and the number goes back. After the
// repair one offer is accepted, and the message is carried out.
func TestControlArticleNotWritten(t *testing.T) {
	so := overHeadFailShim(t)
	for _, kind := range []string{"newgroup", "rmgroup"} {
		for _, fault := range []string{"index", "data"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				group := "control." + kind
				s, st := feedErrorSite(t, "newgroup:*:*:doit\nrmgroup:*:*:doit\n", group)
				on := filepath.Join(s.Dir, "on")
				var repair func()
				if fault == "index" {
					touch(t, on)
					repair = func() { os.Remove(on) }
				} else {
					repair = blockDataFile(t, s, group)
				}
				startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL=read", "OVERHEAD_PATH=/o.0."+group, "OVERHEAD_ON="+on)
				target := map[string]string{"newgroup": "e2e.made", "rmgroup": "e2e.other"}[kind]
				there := func() bool { return kpFields(t, s, target) != nil }
				before := there()
				id := msgID(t)
				art := withHeaders(newArticle(id, "e2e.test", "cmsg "+kind+" "+target, "body"),
					"Control: "+kind+" "+target, "Approved: x@example.com")
				for range 3 {
					offerFails(t, s, "IHAVE", id, art)
				}
				time.Sleep(200 * time.Millisecond)
				if there() != before {
					t.Errorf("the %s of %s was carried out although its article got 400", kind, target)
				}
				wantNE(t, s, group, 1)
				repair()
				feedReader(t, s, st, group, art)
				testkit.WaitFor(t, testkit.Deadline(), kind+" "+target, func() bool { return there() != before })
				wantNE(t, s, group, 2)
			})
		}
	}
}

// TestCancelOverviewIndexFails (D-787): an article in e2e.other and e2e.test, and a cancel for it
// while the index of e2e.test cannot be read (read) or not be written (pwrite). Each offer gets 400,
// and the control log ends with "processing failed". The copy in e2e.other, whose Xref names the
// other one, stays until nothing fails any more. The record of the cancel: none in
// control.cancel, and its number is free again; in xref slave mode one, from the first offer on.
// After the repair one offer gets 235 and cancels both copies, and control.cancel has one record.
func TestCancelOverviewIndexFails(t *testing.T) {
	so := overHeadFailShim(t)
	for _, tc := range []struct {
		name, call string
		slave      bool
	}{{"read", "read", false}, {"pwrite", "pwrite", false}, {"slave", "read", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, st := feedErrorSite(t, "cancel:*:*:doit,break,log=cancel.log\n", "control.cancel")
			startReaderEnv(t, s)
			target := msgID(t)
			feedReader(t, s, st, "e2e.test", newArticle(target, "e2e.other,e2e.test", "target", "body"))
			s.Proc.Stop()
			if tc.slave {
				addConfig(t, s, "readerxrefslavehost\t"+PathHost)
			}
			on := filepath.Join(s.Dir, "on")
			touch(t, on)
			startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL="+tc.call, "OVERHEAD_PATH=/o.0.e2e.test", "OVERHEAD_ON="+on)
			cancel := cancelArticle(t, target, "e2e.other,e2e.test")
			id := headerValue(cancel, "Message-ID")
			if tc.slave {
				cancel = append([]string{"Xref: " + PathHost + " control.cancel:2"}, cancel...)
			}
			for i := range 3 {
				offerFails(t, s, "IHAVE", id, cancel)
				if n := countOver(t, s, "e2e.other", target); n != 1 {
					t.Errorf("offer %d: e2e.other has %d records of the target, want 1", i+1, n)
				}
			}
			why := map[string]string{"read": "1 items found, not done, error in another group",
				"pwrite": "2 items found, not done, error writing the overview index"}[tc.call]
			if log := s.ReadFile(t, "log/cancel.log"); strings.Count(log, why) != 3 ||
				strings.Count(log, ">> processing failed") != 3 {
				t.Errorf("the control log does not say three times %q and that it failed:\n%s", why, log)
			}
			records := 0
			if tc.slave {
				records = 1
			}
			wantNE(t, s, "control.cancel", 1+records)
			if n := countOver(t, s, "control.cancel", id); n != records {
				t.Errorf("control.cancel after 3 offers: %d records of the cancel, want %d", n, records)
			}
			if err := os.Remove(on); err != nil {
				t.Fatal(err)
			}
			if n := countOver(t, s, "e2e.test", target); n != 1 {
				t.Fatalf("e2e.test has %d records of the target before the last offer, want 1", n)
			}
			feedReader(t, s, st, "control.cancel", cancel)
			for _, g := range []string{"e2e.test", "e2e.other"} {
				testkit.WaitFor(t, testkit.Deadline(), "the cancel in "+g, func() bool { return countOver(t, s, g, target) == 0 })
			}
			wantNE(t, s, "control.cancel", 2)
			testkit.WaitFor(t, testkit.Deadline(), "the record of the cancel", func() bool { return countOver(t, s, "control.cancel", id) > 0 })
			if n := countOver(t, s, "control.cancel", id); n != 1 {
				t.Errorf("control.cancel: %d records of the cancel, want 1", n)
			}
		})
	}
}

// TestCancelDeepCopyAfterError (D-787): a target in e2e.third, where it is the newest article, and
// 900,001 records deep in e2e.test and e2e.other, more than their share of a cancel's lookup limit:
// only the Xref of the copy in e2e.third leads there. The index of e2e.other cannot be written: 400,
// the copy in e2e.test goes, and the one in e2e.third stays, as the next offer needs it. After the
// repair that offer gets 235, and no copy is left.
//
// In the second case there is no copy in e2e.third, and the index of e2e.other cannot be read. Its
// share goes to e2e.test, where the copy is found; with both indexes that would be too deep. So it
// is cancelled at once, and not kept for an offer that would not find it. The copy in e2e.other is
// beyond the limit, as it would be without the error.
func TestCancelDeepCopyAfterError(t *testing.T) {
	for _, tc := range []struct {
		call, groups string
		failed, done []bool // is the target in e2e.test, e2e.other, e2e.third: after the 400, the 235
	}{
		{"pwrite", "e2e.third,e2e.test,e2e.other", []bool{false, true, true}, []bool{false, false, false}},
		{"read", "e2e.test,e2e.other", []bool{false, true, false}, []bool{false, true, false}},
	} {
		t.Run(tc.call, func(t *testing.T) { cancelDeepCopy(t, tc.call, tc.groups, tc.failed, tc.done) })
	}
}

func cancelDeepCopy(t *testing.T, call, groups string, failed, done []bool) {
	t.Helper()
	so := overHeadFailShim(t)
	s, st := cancelScanBare(t, nil, "e2e.test", "e2e.other")
	target := msgID(t)
	feedReader(t, s, st, "e2e.test", newArticle(target, groups, "target", "body"))
	waitTop(t, s, 1, strings.Split(groups, ",")...)
	fillAbove(t, s, st, cancelScanBigNE, "e2e.test", "e2e.other")
	index := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.other"))[0]
	s.Proc.Stop()
	on := filepath.Join(s.Dir, "on")
	touch(t, on)
	startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL="+call, "OVERHEAD_PATH=/"+index, "OVERHEAD_ON="+on)
	cancel := cancelArticle(t, target, groups)
	check := func(when string, want []bool) {
		t.Helper()
		os.Remove(on)
		s.Proc.Stop() // no reader process keeps an index that could not be read
		startReaderEnv(t, s)
		r := s.Reader(t)
		defer r.Close()
		for i, g := range []string{"e2e.test", "e2e.other", "e2e.third"} {
			if got := storedIn(t, r, g, 1); got != want[i] {
				t.Errorf("%s: the target in %s: %v, want %v", when, g, got, want[i])
			}
		}
		for _, g := range []string{"e2e.test", "e2e.other"} {
			if !storedIn(t, r, g, cancelScanBigNE+1) {
				t.Errorf("%s: the newest article of %s is gone", when, g)
			}
		}
	}
	offerFails(t, s, "IHAVE", headerValue(cancel, "Message-ID"), cancel)
	check("after the 400", failed)
	feedReader(t, s, st, "e2e.test", cancel)
	check("after the 235", done)
}

// TestCancelAcceptedAsBefore (D-787): cancels that get 235 although not all of their groups can be
// looked at: a group that is not carried, a group that never had an article, and, with no line
// for cancels in dcontrol.ctl, a group whose index cannot be read, as nothing is looked up then.
// And a cancel whose own article cannot be written (control.cancel cannot be read) gets 400, but
// cancels its target with the first offer, as before.
func TestCancelAcceptedAsBefore(t *testing.T) {
	so := overHeadFailShim(t)
	start := func(t *testing.T, dcontrol, bad string) (*Site, *fakeserver.Store, string) {
		t.Helper()
		s, st := feedErrorSite(t, dcontrol, "control.cancel")
		startReaderEnv(t, s)
		target := msgID(t)
		feedReader(t, s, st, "e2e.other", newArticle(target, "e2e.other", "target", "body"))
		s.Proc.Stop()
		on := filepath.Join(s.Dir, "on")
		touch(t, on)
		startReaderEnv(t, s, lockFaultEnv(so), "OVERHEAD_CALL=read", "OVERHEAD_PATH=/o.0."+bad, "OVERHEAD_ON="+on)
		return s, st, target
	}
	t.Run("not carried or empty", func(t *testing.T) {
		s, st, target := start(t, "cancel:*:*:doit\n", "none")
		feedReader(t, s, st, "control.cancel", cancelArticle(t, target, "e2e.absent,e2e.empty,e2e.other"))
		testkit.WaitFor(t, testkit.Deadline(), "the cancel", func() bool { return countOver(t, s, "e2e.other", target) == 0 })
	})
	t.Run("not carried out", func(t *testing.T) {
		s, st, target := start(t, "", "e2e.test")
		feedReader(t, s, st, "control.cancel", cancelArticle(t, target, "e2e.other,e2e.test"))
		wantNE(t, s, "control.cancel", 2)
		if n := countOver(t, s, "e2e.other", target); n != 1 {
			t.Errorf("e2e.other has %d records of the target, want 1", n)
		}
	})
	t.Run("own record", func(t *testing.T) {
		s, _, target := start(t, "cancel:*:*:doit\n", "control.cancel")
		cancel := cancelArticle(t, target, "e2e.other")
		offerFails(t, s, "IHAVE", headerValue(cancel, "Message-ID"), cancel)
		wantNE(t, s, "control.cancel", 1)
		if n := countOver(t, s, "e2e.other", target); n != 0 {
			t.Errorf("e2e.other has %d records of the target, want none", n)
		}
	})
}
