package e2e

// D-572: KPDBSort() in lib/kpdb.c stores the sorted offsets of dactive.kp in
// place.  A process that was killed inside these stores left a table that is
// half old and half new.  The next open sorted again only when no other
// process had the file open; the lookups of a running daemon missed groups
// that are there, and a write made a second record for them.
//
// The TestKPDB... tests compile lib/kpdb.c unchanged with a stand-in for
// defs.h (kpRelockDefs) and a driver.  The sort runs in a second process, and
// the driver ends that one with SIGKILL at a fixed store, or runs it at a
// fixed step of a lookup: no timing is involved.  They need a C compiler and
// the source tree, see wmCC() and wildmatSource().  TestActiveSortKilled runs
// dreaderd and dgrpctl on a dactive.kp made as such a kill leaves it.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// killedSortDriver builds lib/kpdb.c with the driver below.
func killedSortDriver(t *testing.T) string {
	t.Helper()
	cc := wmCC(t)
	root := wildmatSource(t)
	dir := t.TempDir()
	files := map[string]string{
		"defs.h":   kpRelockDefs + killedSortDefs,
		"driver.c": killedSortMain,
	}
	for _, f := range []string{"kpdb.c", "kpdb.h"} {
		b, err := os.ReadFile(filepath.Join(root, "lib", f))
		if err != nil {
			t.Fatal(err)
		}
		files[f] = string(b)
	}
	for f, text := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(dir, "killedsort")
	cmd := exec.Command(cc, "-O1", "-g", "-std=gnu99", "-D_GNU_SOURCE", "-D_FILE_OFFSET_BITS=64",
		"-o", exe, filepath.Join(dir, "kpdb.c"), filepath.Join(dir, "driver.c"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling the kpdb driver: %v\n%s", err, out)
	}
	return exe
}

// killedSortExec runs one mode of the driver on the new database db.
func killedSortExec(exe, db, mode string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, append([]string{mode, db}, args...)...).CombinedOutput()
	return string(out), err
}

// killedSortRun runs one mode of the driver on a new database and wants each
// of the lines in its output.
func killedSortRun(t *testing.T, exe, mode string, want ...string) {
	t.Helper()
	mode, read, _ := strings.Cut(mode, " ")
	out, err := killedSortExec(exe, filepath.Join(t.TempDir(), "active.kp"), mode, read)
	if err != nil {
		t.Fatalf("driver %s: %v\n%s", mode, err, out)
	}
	for _, w := range want {
		if !strings.Contains("\n"+out, "\n"+w+"\n") {
			t.Errorf("no %q in the output:\n%s", w, out)
		}
	}
}

// TestKPDBKilledSort (D-572): a process with the database open has 600 sorted
// keys and 100 new ones that sort in front, and a second process is killed in
// the middle of the sort of all 700.
//
//   - lookup: the first process finds all 700 keys, and the sort is done;
//   - create: KPDBCreate() of a key that the half sorted table hides says
//     that it exists, and makes no second record;
//   - replace: KPDBWrite() of a longer field of such a key replaces its
//     record and keeps the other field;
//   - appendlock: the key is made, and the sort killed, after the writer's
//     first look and before it has the append lock: no second record.
func TestKPDBKilledSort(t *testing.T) {
	exe := killedSortDriver(t)
	t.Run("lookup", func(t *testing.T) {
		killedSortRun(t, exe, "lookup", "sort killed, marker set", "missed 0", "marker cleared", "missed after a new open 0")
	})
	t.Run("create", func(t *testing.T) {
		killedSortRun(t, exe, "create", "sort killed, marker set", "create returns 1", "live records 1", "marker cleared")
	})
	t.Run("replace", func(t *testing.T) {
		killedSortRun(t, exe, "replace", "sort killed, marker set", "live records 1", "NB kept", "marker cleared")
	})
	t.Run("appendlock", func(t *testing.T) {
		killedSortRun(t, exe, "appendlock", "sort killed, marker set", "create returns 1", "live records 1", "marker cleared")
	})
}

// TestKPDBKilledSortMarkerRead (D-572): the "appendlock" case of
// TestKPDBKilledSort, and the read that tells the writer whether the marker is
// still in the file does not give it at once. Without an answer the writer
// must not make a second record:
//
//   - interrupted once (EINTR), or only half of it read: the read goes on, and
//     the record is found;
//   - it fails (EIO), or is interrupted again and again: the writer ends with
//     an error that names the file, and the one record is still there.
func TestKPDBKilledSortMarkerRead(t *testing.T) {
	exe := killedSortDriver(t)
	for _, read := range []string{"interrupted", "short"} {
		t.Run(read, func(t *testing.T) {
			killedSortRun(t, exe, "appendlock "+read, "sort killed, marker set", "marker read "+read,
				"create returns 1", "live records 1", "marker cleared")
		})
	}
	for _, read := range []string{"fails", "always-interrupted"} {
		t.Run(read, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "active.kp")
			out, err := killedSortExec(exe, db, "appendlock", read)
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Errorf("the writer ended with %v, want exit status 1", err)
			}
			if !strings.Contains(out, "marker read "+read) || !strings.Contains(out, "KPDB sort marker read failed for "+db) {
				t.Errorf("no error for the read of the marker in the output:\n%s", out)
			}
			if rec, _, _ := kpRecords(t, db, "z.last"); len(rec) != 1 {
				t.Errorf("%d live records of z.last, want 1:\n%s", len(rec), strings.Join(rec, "\n"))
			}
		})
	}
}

// TestKPDBSortInsideLookup (D-572): another process sorts from the first step
// to the last during a lookup. The "needs sort" marker is gone when the lookup
// ends, but the key it looks for has got another place in the order: it must
// be found all the same.
//
//   - search: the sort runs between two steps of the binary search, and the
//     key goes to the half that was left out;
//   - remap: the lookup has mapped the grown file again, and before it
//     searches the new map 100 keys are added and sorted: the place of the key
//     is past the end of the map.
func TestKPDBSortInsideLookup(t *testing.T) {
	exe := killedSortDriver(t)
	for _, mode := range []string{"search", "remap"} {
		t.Run(mode, func(t *testing.T) {
			killedSortRun(t, exe, mode, "sorted inside the lookup", "marker cleared", "key found")
		})
	}
}

// breakActiveSort leaves the KP file db as a sort that is killed after half of
// its stores: the marker is set, the records of the first half have the
// offsets of the finished sort, the others those of before. The finished sort
// is one of dkp. It returns the offsets that the records then hold.
func breakActiveSort(t *testing.T, s *Site, db string) map[int]bool {
	t.Helper()
	read := func() string {
		b, err := os.ReadFile(db)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := read()
	s.Run(t, "dkp", "-s", db)
	sorted := read()
	if len(before) != len(sorted) {
		t.Fatalf("setup: dkp -s changed the size of %s from %d to %d", db, len(before), len(sorted))
	}
	f, err := os.OpenFile(db, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write := func(v string, off int) {
		if _, err := f.WriteAt([]byte(v), int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	const counter = 26 // the cccccccc field of the control line
	write("0FFFFFFF", counter)
	lines := strings.SplitAfter(before, "\n")
	lines = lines[:len(lines)-1]
	offsets := map[int]bool{}
	pos := len(lines[0])
	for i, l := range lines[1:] {
		v := sorted[pos+1 : pos+9]
		if i >= len(lines)/2 {
			v = l[1:9]
			write(v, pos+1)
		}
		n, err := strconv.ParseInt(v, 16, 64)
		if err != nil {
			t.Fatalf("setup: offset %q in %q", v, l)
		}
		offsets[int(n)] = true
		pos += len(l)
	}
	return offsets
}

// TestActiveSortKilled (D-572): dreaderd runs with 600 groups m.g.NNN (last
// number 300), dsyncgroups adds 100 that sort in front of them, and
// dactive.kp is left as a sort of all of them that was killed half way
// (breakActiveSort). Each case starts with such a file:
//
//   - group: GROUP finds every group, and says 411 for one that is not there;
//   - article: an article for a group that the table hides gets number 301;
//   - newgroup: "dgrpctl newgroup" for it leaves its one record with the last
//     number 300.
func TestActiveSortKilled(t *testing.T) {
	const hidden = "m.g.300"
	for _, name := range []string{"group", "article", "newgroup"} {
		t.Run(name, func(t *testing.T) {
			st, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true})
			db := filepath.Join(s.Dir, "dactive.kp")
			var old, add []string
			groups := []string{"e2e.test", "e2e.other"}
			for i := range 600 {
				g := fmt.Sprintf("m.g.%03d", i)
				groups = append(groups, g)
				old = append(old, g+" 300 1 y")
			}
			for i := range 100 { // fewer than the 128 after which a write sorts
				g := fmt.Sprintf("a.new.%03d", i)
				groups = append(groups, g)
				add = append(add, g+" 300 1 y")
			}
			deepRevSync(t, s, old, "-f", db, "-g", "-a", "-NE")
			s.Run(t, "dkp", "-s", db)
			_, port, _ := strings.Cut(s.Addr, ":")
			startReader(t, s, "[127.0.0.1]:"+port)
			deepRevSync(t, s, add, "-f", db, "-g", "-a", "-NE")
			offsets := breakActiveSort(t, s, db)
			rec, _, _ := kpRecords(t, db, hidden)
			if len(rec) != 1 {
				t.Fatalf("setup: %d records of %s: %q", len(rec), hidden, rec)
			}
			if offsets[strings.Index(s.ReadFile(t, "dactive.kp"), rec[0])] {
				t.Fatalf("setup: the half sorted table still leads to %s", hidden)
			}

			switch name {
			case "group":
				r := s.Reader(t)
				r.ExpectCmd(411, "GROUP no.such.group")
				var missed []string
				for _, g := range groups {
					if code, _ := r.Cmd("GROUP %s", g); code != 211 {
						missed = append(missed, g)
					}
				}
				if len(missed) > 0 {
					t.Errorf("GROUP does not find %d of %d groups in dactive.kp, %s to %s", len(missed), len(groups), missed[0], missed[len(missed)-1])
				}
			case "article":
				st.AddGroup(hidden, "")
				feedReader(t, s, st, hidden, newArticle(msgID(t), hidden, "hidden group", "body"))
				if ne := deepRevNE(t, db, hidden); ne != "0000000301" {
					t.Errorf("NE=%s of %s after an article, want 0000000301", ne, hidden)
				}
				r := s.Reader(t)
				code, line := r.Cmd("GROUP %s", hidden)
				if f := strings.Fields(line); code != 211 || len(f) < 4 || f[3] != "301" {
					t.Errorf("GROUP %s after an article: %d %q, want the last number 301", hidden, code, line)
				}
			case "newgroup":
				out := s.Run(t, "dgrpctl", "newgroup", hidden, "y")
				if rec, _, _ := kpRecords(t, db, hidden); len(rec) != 1 {
					t.Fatalf("%d records of %s after dgrpctl newgroup (%q), want 1:\n%s", len(rec), hidden, out, strings.Join(rec, "\n"))
				}
				if ne := deepRevNE(t, db, hidden); ne != "0000000300" {
					t.Errorf("NE=%s of %s after dgrpctl newgroup, want 0000000300", ne, hidden)
				}
			}
			if _, _, header := kpRecords(t, db, hidden); strings.HasSuffix(header, "0FFFFFFF") {
				t.Errorf("the table is still marked as not sorted: %q", header)
			}
		})
	}
}

const killedSortDefs = `
/* kpdb.c calls these, so the driver can stop it at a store or a step */
ssize_t ks_pwrite(int fd, const void *buf, size_t len, off_t offset);
ssize_t ks_pread(int fd, void *buf, size_t len, off_t offset);
long ks_strtol(const char *s, char **end, int base);
#define pwrite ks_pwrite
#define pread ks_pread
#define strtol ks_strtol
`

const killedSortMain = `#include "defs.h"
#include <signal.h>
#include <sys/wait.h>
#undef pwrite
#undef pread
#undef strtol

KPDB *KPDBOpen(const char *fileName, int oflags);
void KPDBReSort(KPDB *kpdb);
int KPDBLookup(KPDB *kpdb, const char *key, int lockMe, int forceCheck);
int KPDBWrite(KPDB *kpdb, const char *key, const char *tok, const char *data, int lockMe);
int KPDBCreate(KPDB *kpdb, const char *key, const char *tok, const char *data, int lockMe);
const char *KPDBRead(KPDB *kpdb, const char *key, const char *tok, int lockMe, int *plen, const char *def);

#define MARKER_OFF	26		/* the C counter in the control line */
#define NOLD		600		/* m.0000 ..., sorted */
#define NNEW		100		/* a.0000 ..., sort in front of them */
#define HIDDEN		"m.0300"	/* old place 300, new place 400 */

MemPool *SysMemPool;
volatile int DebugOpt;

static const char *Path;
static int StoresLeft = -1;		/* sort: SIGKILL after so many stores */
static void (*AtAppendLock)(void);	/* once, before the append lock is asked for */
static void (*AtAppendUnlock)(void);	/* once, after it is given back */
static const char *MarkerRead = "";	/* what the pread() of the marker does */
static int StepsLeft = -1;		/* lookup: sortNow() before this strtol() */

static void sortNow(void);

void *zalloc(MemPool **mp, int bytes) { (void)mp; return calloc(1, bytes); }
void zfree(MemPool **mp, void *ptr, int bytes) { (void)mp; (void)bytes; free(ptr); }
void logit(int priority, const char *ctl, ...) { (void)priority; (void)ctl; }
void *pagealloc(int *psize, int bytes) { *psize = bytes; return calloc(1, bytes); }
void pagefree(void *p, int bytes) { (void)bytes; free(p); }

/*
 * The process that is to be killed gets no writable map: KPDBSort() then
 * stores the same offsets in the same order, each with a pwrite().
 */
void *
xmap(void *addr, size_t len, int prot, int flags, int fd, off_t offset)
{
    void *p;

    if (StoresLeft >= 0 && (prot & PROT_WRITE))
	return NULL;
    p = mmap(addr, len, prot, flags, fd, offset);
    return (p == MAP_FAILED) ? NULL : p;
}
void xunmap(void *addr, size_t len) { munmap(addr, len); }

ssize_t
ks_pwrite(int fd, const void *buf, size_t len, off_t offset)
{
    if (StoresLeft >= 0 && len == 8 && offset > MARKER_OFF && StoresLeft-- == 0) {
	kill(getpid(), SIGKILL);
	for (;;)
	    pause();
    }
    return pwrite(fd, buf, len, offset);
}

/* kpdb.c reads the marker with pread() and nothing else in that place */
ssize_t
ks_pread(int fd, void *buf, size_t len, off_t offset)
{
    static int said;

    if (*MarkerRead != 0 && offset >= MARKER_OFF && offset < MARKER_OFF + 8) {
	const char *how = MarkerRead;

	if (!said++)
	    printf("marker read %s\n", how);
	fflush(stdout);
	if (strcmp(how, "short") == 0) {
	    MarkerRead = "";
	    len = 4;
	} else {
	    if (strcmp(how, "interrupted") == 0)
		MarkerRead = "";
	    errno = (strcmp(how, "fails") == 0) ? EIO : EINTR;
	    return -1;
	}
    }
    return pread(fd, buf, len, offset);
}

long
ks_strtol(const char *s, char **end, int base)
{
    if (StepsLeft > 0 && --StepsLeft == 0)
	sortNow();
    return strtol(s, end, base);
}

int
hflock(int fd, off_t offset, int flags)
{
    struct flock fl;
    int r;

    if (AtAppendLock != NULL && offset == 4 && (flags & 0x0F) == XLOCK_EX) {
	void (*f)(void) = AtAppendLock;

	AtAppendLock = NULL;
	f();
    }
    memset(&fl, 0, sizeof(fl));
    switch (flags & 0x0F) {
    case XLOCK_SH: fl.l_type = F_RDLCK; break;
    case XLOCK_EX: fl.l_type = F_WRLCK; break;
    case XLOCK_UN: fl.l_type = F_UNLCK; break;
    }
    fl.l_whence = SEEK_SET;
    fl.l_start = offset;
    fl.l_len = 4;
    r = fcntl(fd, (flags & XLOCK_NB) ? F_SETLK : F_SETLKW, &fl);
    if (AtAppendUnlock != NULL && offset == 4 && (flags & 0x0F) == XLOCK_UN) {
	void (*f)(void) = AtAppendUnlock;

	AtAppendUnlock = NULL;
	f();
    }
    return r;
}

static void
fail(const char *what)
{
    printf("driver: %s\n", what);
    exit(3);
}

/*
 * The file, with a 0 behind it.  Its descriptor stays open: a close() would
 * drop the locks this process has on the file.
 */
static char *
slurp(void)
{
    static char buf[1 << 20];
    static int fd = -1;
    ssize_t n;

    if (fd < 0)
	fd = open(Path, O_RDONLY);
    if (fd < 0 || (n = pread(fd, buf, sizeof(buf) - 1, 0)) < 35)
	fail("cannot read the database");
    buf[n] = 0;
    return buf;
}

static int
marked(void)
{
    return memcmp(slurp() + MARKER_OFF, "0FFFFFFF", 8) == 0;
}

static int
liveRecords(const char *key)
{
    char *p = strchr(slurp(), '\n') + 1;
    size_t l = strlen(key);
    int n = 0;

    for (; *p != 0; p = strchr(p, '\n') + 1) {
	if (p[0] == '+' && strncmp(p + 15, key, l) == 0 && p[15 + l] == ' ')
	    ++n;
    }
    return n;
}

static KPDB *
openIt(int oflags)
{
    KPDB *db = KPDBOpen(Path, O_RDWR | oflags);

    if (db == NULL)
	fail("cannot open the database");
    db->kp_ResortLimit = 1000000;	/* sorts only when we say so */
    return db;
}

static void
append(KPDB *db, char prefix, int count)
{
    char key[16];
    int i;

    for (i = 0; i < count; ++i) {
	snprintf(key, sizeof(key), "%c.%04d", prefix, i);
	KPDBWrite(db, key, "NB", "0000000001", 0);
    }
}

static int
missed(KPDB *db)
{
    char key[16];
    int i;
    int n = 0;

    for (i = 0; i < NOLD + NNEW; ++i) {
	if (i < NOLD)
	    snprintf(key, sizeof(key), "m.%04d", i);
	else
	    snprintf(key, sizeof(key), "a.%04d", i - NOLD);
	if (KPDBLookup(db, key, 0, 0) != 0)
	    ++n;
    }
    return n;
}

/*
 * Another process, which has its own descriptor, as dsyncgroups or dkp has:
 * it adds newKey (unless NULL) and count keys a.0000 ..., and sorts to the
 * end (SORT_ALL), until it has made so many stores and is killed, or not at
 * all (SORT_NONE).
 */
#define SORT_ALL	(-1)
#define SORT_NONE	(-2)

static void
second(const char *newKey, int count, int stores)
{
    pid_t p;
    int st;

    fflush(stdout);
    if ((p = fork()) == 0) {
	KPDB *db;

	alarm(30);
	MarkerRead = "";
	db = openIt(0);
	if (newKey != NULL)
	    KPDBWrite(db, newKey, "NB", "0000000001", 0);
	append(db, 'a', count);
	if (stores != SORT_NONE) {
	    StoresLeft = stores;
	    KPDBReSort(db);
	}
	_exit(0);
    }
    if (p < 0 || waitpid(p, &st, 0) != p)
	fail("no second process");
    if (stores < 0) {
	if (!WIFEXITED(st) || WEXITSTATUS(st) != 0 || marked())
	    fail("the sort did not end");
	return;
    }
    if (!WIFSIGNALED(st) || WTERMSIG(st) != SIGKILL || !marked())
	fail("the sort was not killed between its stores");
    printf("sort killed, marker set\n");
}

static void
sortNow(void)
{
    second(NULL, 0, SORT_ALL);
    printf("sorted inside the lookup\n");
}

static void
addAndSort(void)
{
    second(NULL, NNEW, SORT_ALL);
    printf("sorted inside the lookup\n");
}

/*
 * The writer makes "z.last" when it is not there.  It looked, and before it
 * has the append lock the other process makes the key and NNEW more, and is
 * killed when it has stored all offsets but the last ones: the one of the
 * last key in the order, "z.last", is among them.
 */
static void
makeAndKill(void)
{
    second("z.last", NNEW, NOLD + NNEW / 2);
}

int
main(int ac, char **av)
{
    KPDB *db;
    int r;

    if (ac != 3 && ac != 4)
	return 2;
    Path = av[2];
    if (ac == 4)
	MarkerRead = av[3];
    alarm(50);
    db = openIt(O_CREAT);
    append(db, 'm', NOLD);
    KPDBReSort(db);
    if (strcmp(av[1], "appendlock") != 0 && strcmp(av[1], "remap") != 0)
	append(db, 'a', NNEW);
    /* maps the whole file; no miss from now on has to do it */
    if (KPDBLookup(db, "no.key", 0, 0) == 0 || marked())
	fail("setup");

    if (strcmp(av[1], "lookup") == 0) {
	second(NULL, 0, (NOLD + NNEW) / 2);
	printf("missed %d\n", missed(db));
	printf("missed after a new open %d\n", missed(openIt(0)));
    } else if (strcmp(av[1], "create") == 0) {
	second(NULL, 0, (NOLD + NNEW) / 2);
	r = KPDBCreate(db, HIDDEN, "NB", "0000000001", 0);
	printf("create returns %d\nlive records %d\n", r, liveRecords(HIDDEN));
    } else if (strcmp(av[1], "replace") == 0) {
	const char *v;
	int len = 0;

	second(NULL, 0, (NOLD + NNEW) / 2);
	KPDBWrite(db, HIDDEN, "NX", "0000000301", 0);
	printf("live records %d\n", liveRecords(HIDDEN));
	v = KPDBRead(db, HIDDEN, "NB", 0, &len, NULL);
	printf("NB %s\n", (v != NULL && len == 10 && memcmp(v, "0000000001", 10) == 0) ? "kept" : "lost");
    } else if (strcmp(av[1], "appendlock") == 0) {
	AtAppendLock = makeAndKill;
	r = KPDBCreate(db, "z.last", "NB", "0000000001", 0);
	printf("create returns %d\nlive records %d\n", r, liveRecords("z.last"));
    } else if (strcmp(av[1], "search") == 0) {
	/*
	 * The first step of the search reads line 350 of 700, old place 350,
	 * and goes to the lines in front of it for place 300.  The sort comes
	 * before the second step: these lines then hold the places 0 to 349,
	 * and the key has place 400.
	 */
	StepsLeft = 2;
	r = KPDBLookup(db, HIDDEN, 0, 0);
	printf("key %s\n", (r == 0) ? "found" : "missed");
    } else if (strcmp(av[1], "remap") == 0) {
	/*
	 * The key is new, so the first search misses, and the file is mapped
	 * again under the append lock: 601 lines.  Then it gets place 700.
	 */
	second("z.last", 0, SORT_NONE);
	AtAppendUnlock = addAndSort;
	r = KPDBLookup(db, "z.last", 0, 0);
	printf("key %s\n", (r == 0) ? "found" : "missed");
    } else {
	return 2;
    }
    printf("marker %s\n", marked() ? "still set" : "cleared");
    return 0;
}
`
