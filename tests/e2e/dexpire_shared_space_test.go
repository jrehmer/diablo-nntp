package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// sharedSpaceSource makes up file systems for dexpire: each spool directory named in
// SHARED_SETS has a device number of its own (stat()), and its free space and free files
// (statfs(), statvfs() on NetBSD and illumos) are those of the disk or pool it is put on.
//
//	SHARED_SETS   "name,pool,blocksize,quota,dev ...": name is the path below SHARED_HOME, pool
//	              the index in SHARED_POOLS; quota: the bytes free in this one alone, or -1;
//	              dev: the device number
//	SHARED_POOLS  "bytes,files,filesperdir ...": what is free on each at the start; files -1:
//	              not known (f_files 0, as btrfs), -2: one for each 512 bytes free, as ZFS
//	SHARED_DIRS   the number of D.* directories in each of them at the start
//	SHARED_LATE   the free space changes only between two passes, as ZFS for some seconds
//	SHARED_WRITE  "n,bytes": from the n-th question on, so many bytes less are free on pool 0
//	              (diablo writes), or more if negative (somebody deletes)
//	SHARED_RENAME rename() of a D.* directory fails until the second pass, as on a full dataset
//	SHARED_MARK   file that gets a line for each answer
//
// A directory whose one file is gone has freed 64 KiB, the size of that file. A file takes its size
// on the disk (st_blocks), whatever the real file system says. sleep(10), the pause between
// two passes, returns at once.
const sharedSpaceSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#if defined(__NetBSD__)
#define REAL_STAT "__stat50"	/* see statFailSource */
#else
#define REAL_STAT "stat"
#endif
#include <dirent.h>
#include <dlfcn.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/types.h>
#include <sys/stat.h>
#if defined(__linux__)
#include <sys/vfs.h>
#define ASK statfs
#elif defined(__NetBSD__) || defined(__sun)
#include <sys/statvfs.h>
#define ASK statvfs
#define ASK_VFS 1
#else
#include <sys/param.h>
#include <sys/mount.h>
#define ASK statfs
#endif

#define DIRBYTES 65536LL
#define MAXSET 8

static struct set { char name[64]; int pool; long long bsize, quota; int dev, gone; } sets[MAXSET];
static struct pool { long long bytes, files, perdir; } pools[MAXSET];
static int nsets = -1, asked, counted, passes;
static struct set other = { "other", MAXSET - 1, 4096, -1, 0, 0 };	/* spool 00, not in the test */

static void
mark(const char *what, const char *name)
{
    const char *m = getenv("SHARED_MARK");
    FILE *f;

    if (m != NULL && (f = fopen(m, "a")) != NULL) {
	fprintf(f, "%s %s\n", what, name);
	fclose(f);
    }
}

static void
setup(void)
{
    const char *s = getenv("SHARED_SETS"), *p = getenv("SHARED_POOLS");
    int n, i;

    if (nsets >= 0)
	return;
    nsets = 0;
    pools[other.pool].bytes = 12345678;
    pools[other.pool].files = 77;
    while (s != NULL && nsets < MAXSET && sscanf(s, " %63[^,],%d,%lld,%lld,%d%n", sets[nsets].name,
		&sets[nsets].pool, &sets[nsets].bsize, &sets[nsets].quota, &sets[nsets].dev, &n) == 5) {
	s += n;
	++nsets;
    }
    for (i = 0; p != NULL && i < other.pool && sscanf(p, " %lld,%lld,%lld%n", &pools[i].bytes,
		&pools[i].files, &pools[i].perdir, &n) == 3; ++i)
	p += n;
}

/* the set path is in, the longest name that fits, or NULL */
static struct set *
find(const char *path)
{
    struct set *best = NULL;
    int i;

    setup();
    for (i = 0; i < nsets; ++i) {
	if (strstr(path, sets[i].name) != NULL &&
		(best == NULL || strlen(sets[i].name) > strlen(best->name)))
	    best = &sets[i];
    }
    return best;
}

/* how many directories have lost their file in each set */
static void
count(void)
{
    char d[1024], f[1400];
    struct dirent *den;
    DIR *dir;
    int i;

    for (i = 0; i < nsets; ++i) {
	sets[i].gone = atoi(getenv("SHARED_DIRS"));
	snprintf(d, sizeof(d), "%s/%s", getenv("SHARED_HOME"), sets[i].name);
	if ((dir = opendir(d)) == NULL)
	    abort();
	while ((den = readdir(dir)) != NULL) {
	    snprintf(f, sizeof(f), "%s/%s/B.0001", d, den->d_name);
	    sets[i].gone -= (den->d_name[0] == 'D' && access(f, F_OK) == 0);
	}
	closedir(dir);
    }
    counted = 1;
}

/* what is free in set s: blocks of its size, free files and whether they are known */
static void
numbers(struct set *s, long long *blocks, long long *ffree, int *known)
{
    struct pool *p = &pools[s->pool];
    const char *w = getenv("SHARED_WRITE");
    long long bytes = p->bytes;
    int i, gone = 0;

    mark("statfs", s->name);
    if (getenv("SHARED_LATE") == NULL || !counted)
	count();
    for (i = 0; i < nsets; ++i) {
	if (sets[i].pool == s->pool)
	    gone += sets[i].gone;
    }
    if (w != NULL && s != &other && ++asked >= atoi(w) && s->pool == 0)
	bytes -= atoll(strchr(w, ',') + 1);
    bytes += gone * DIRBYTES;
    if (s->quota >= 0 && s->quota + s->gone * DIRBYTES < bytes)
	bytes = s->quota + s->gone * DIRBYTES;
    *blocks = bytes / s->bsize;
    *known = (p->files != -1);
    *ffree = (p->files == -1) ? 0 : (p->files == -2) ? bytes / 512 : p->files + gone * p->perdir;
}

#define FILL(st, s) do {				\
	long long b, f;					\
	int known;					\
	numbers((s), &b, &f, &known);			\
	memset((st), 0, sizeof(*(st)));			\
	(st)->f_bsize = (s)->bsize;			\
	(st)->f_blocks = b + 1000;			\
	(st)->f_bfree = b;				\
	(st)->f_bavail = b;				\
	(st)->f_files = known ? f + 10 : 0;		\
	(st)->f_ffree = f;				\
    } while (0)

int
ASK(const char *path, struct ASK *st)
{
    struct set *s = find(path);

    if (s == NULL)
	s = &other;
    FILL(st, s);
#if defined(ASK_VFS) || defined(__linux__)
    st->f_frsize = s->bsize;
#endif
    return 0;
}

#ifdef __GLIBC__	/* the name statfs() has with _FILE_OFFSET_BITS=64 */
int
statfs64(const char *path, struct statfs64 *st)
{
    struct set *s = find(path);

    if (s == NULL)
	s = &other;
    FILL(st, s);
    st->f_frsize = s->bsize;
    return 0;
}
#endif

#define CHANGE(path, st) do {						\
	struct set *s = find(path);					\
	if (S_ISREG((st)->st_mode))					\
	    (st)->st_blocks = ((st)->st_size + 511) / 512;		\
	if (S_ISDIR((st)->st_mode) && s != NULL) {			\
	    (st)->st_dev = 1000 + s->dev;					\
	    mark("stat", s->name);					\
	}								\
    } while (0)

int
stat(const char *path, struct stat *st)
{
    static int (*real)(const char *, struct stat *);

    if (real == NULL)
	real = (int (*)(const char *, struct stat *))dlsym(RTLD_NEXT, REAL_STAT);
    if (real(path, st) != 0)
	return -1;
    CHANGE(path, st);
    return 0;
}

#ifdef __GLIBC__	/* the name stat() has with _FILE_OFFSET_BITS=64 */
int
stat64(const char *path, struct stat64 *st)
{
    static int (*real)(const char *, struct stat64 *);

    if (real == NULL)
	real = (int (*)(const char *, struct stat64 *))dlsym(RTLD_NEXT, "stat64");
    if (real(path, st) != 0)
	return -1;
    CHANGE(path, st);
    return 0;
}
#endif

int
rename(const char *from, const char *to)
{
    static int (*real)(const char *, const char *);

    if (getenv("SHARED_RENAME") != NULL && passes == 0 && strncmp(from, "D.", 2) == 0) {
	mark("rename", from);
	errno = EDQUOT;
	return -1;
    }
    if (real == NULL)
	real = (int (*)(const char *, const char *))dlsym(RTLD_NEXT, "rename");
    return real(from, to);
}

unsigned int
sleep(unsigned int secs)
{
    static unsigned int (*real)(unsigned int);

    if (secs == 10) {
	counted = 0;
	++passes;
	return 0;
    }
    if (real == NULL)
	real = (unsigned int (*)(unsigned int))dlsym(RTLD_NEXT, "sleep");
    return real(secs);
}
`

// TestDexpireSharedFreeSpace (D-756): the datasets of a ZFS pool share its free space, but each
// has its own device number. dexpire counted the free space for each of them alone, so with n
// datasets up to n times as much was removed as needed. Now file systems that report the same
// free space and the same free files are taken to share them: what goes from one counts for all.
//
// A preloaded library makes up the file systems, so no ZFS is needed. Each dataset or disk has
// 6 directories of 64 KiB, and their ages alternate. "Short of 3" is a minfree 2.5 directories
// above the free space. want is how many of the oldest go from each, over all passes.
func TestDexpireSharedFreeSpace(t *testing.T) {
	if glibcBefore(2, 33) {
		t.Skip("the shim interposes stat(), which glibc before 2.33 does not export (programs call __xstat)")
	}
	so := preloadShim(t, "sharedspace", sharedSpaceSource)
	const (
		dirs = 6
		dir  = 64 << 10
		free = 100 << 20
	)
	body := randBytes(dir, 1)
	// the limits of a spool that is short of n directories (half a directory less is missing)
	short := func(bytes, n int) string { return fmt.Sprintf("minfree %dk", (bytes+n*dir-dir/2)>>10) }
	zfs := fmt.Sprintf("%d,-2,0", free)
	one := []string{"0,512,-1", "0,512,-1", "0,512,-1"}
	two := []string{"0,4096,-1", "1,4096,-1"}
	for _, tc := range []struct {
		name   string
		sets   []string // pool,blocksize,quota of P.01, P.02 ...; then the device, if not its own
		pools  string
		limits []string // of each spool; one is for all
		args   []string
		env    []string
		want   []int
		passes int // at least
	}{
		// one pool, short of 3. The space comes back late, or at once as with -s
		{"pool", one, zfs, []string{short(free, 3)}, nil, []string{"SHARED_LATE=1"}, []int{1, 1, 1}, 2},
		{"pool_at_once", one, zfs, []string{short(free, 3)}, nil, nil, []int{1, 1, 1}, 2},
		{"pool_one_pass", one, zfs, []string{short(free, 3)}, []string{"-O1"}, []string{"SHARED_LATE=1"}, []int{1, 1, 1}, 1},
		{"pool_dirsize", one, zfs, []string{short(free, 3) + "\nexpiremethod dirsize"}, nil, nil, []int{1, 1, 1}, 2},
		{"pool_z", one, zfs, []string{short(free, 3)}, []string{"-z"}, nil, []int{1, 1, 1}, 2},
		{"pool_maxsize", one, zfs, []string{short(free, 3) + "\nmaxsize 100g"}, nil, nil, []int{1, 1, 1}, 2},
		{"pool_dry_run", one, zfs, []string{short(free, 3)}, []string{"-n"}, nil, []int{1, 1, 1}, 1},
		{"pool_full", one, "0,-2,0", []string{short(0, 3)}, nil, []string{"SHARED_LATE=1"}, []int{1, 1, 1}, 2},
		// one spool whose N.xx directories are the datasets
		{"pool_spooldirs", one, zfs, []string{short(free, 3) + "\nspooldirs 3"}, nil, []string{"SHARED_LATE=1"}, []int{1, 1, 1}, 2},
		// two spools on the second dataset
		{"pool_two_spools_on_one", []string{"0,512,-1,0", "0,512,-1,1", "0,512,-1,1"}, zfs, []string{short(free, 3)}, nil,
			[]string{"SHARED_LATE=1"}, []int{1, 1, 1}, 2},
		// another expiremethod, and a spool that gives up 2 directories for its keeptime
		{"pool_two_methods", one[:2], zfs, []string{short(free, 3), short(free, 3) + "\nexpiremethod dirsize"}, nil,
			[]string{"SHARED_LATE=1"}, []int{2, 1}, 2},
		{"pool_keeptime", one[:2], zfs, []string{short(free, 3), "keeptime 960m"}, nil, []string{"SHARED_LATE=1"}, []int{2, 2}, 2},
		// ZFS on Linux rounds the free space to the recordsize of each dataset
		{"pool_recordsizes", []string{"0,65536,-1", "0,32768,-1", "0,4096,-1"}, fmt.Sprintf("%d,-2,0", free+5000),
			[]string{short(free, 3)}, nil, []string{"SHARED_LATE=1"}, []int{1, 1, 1}, 2},
		// diablo writes while dexpire compares P.01 and P.02, which are its questions 8 to 10
		// (P.01, P.02, P.01): the space changes before the 9th, and before the 10th
		{"pool_written_before", one, zfs, []string{short(free, 3)}, nil, []string{"SHARED_LATE=1", "SHARED_WRITE=9,16384"}, []int{1, 1, 1}, 2},
		{"pool_written_after", one, zfs, []string{short(free, 3)}, nil, []string{"SHARED_LATE=1", "SHARED_WRITE=10,16384"}, []int{1, 1, 1}, 2},
		// each spool has its own limit: 1 directory is enough for
		// spool 01, 5 in all for spool 02
		{"pool_two_limits", one[:2], zfs, []string{short(free, 1), short(free, 5)}, nil, []string{"SHARED_LATE=1"}, []int{1, 4}, 2},
		{"pool_two_file_limits", one[:2], fmt.Sprintf("%d,1000,2", free),
			[]string{"minfreefiles 1001\nexpiremethod dirsize", "minfreefiles 1009\nexpiremethod dirsize"}, nil, nil, []int{1, 4}, 2},
		// P.03 has a quota and is short of 2 below it: counted for itself
		{"pool_quota", []string{"0,512,-1", "0,512,-1", fmt.Sprintf("0,512,%d", 10<<20)}, zfs,
			[]string{short(free, 3), short(free, 3), short(10<<20, 2)}, nil, []string{"SHARED_LATE=1"}, []int{2, 1, 2}, 2},
		// a full pool whose datasets refuse the rename of a directory in the first pass
		{"pool_full_no_rename", one, "0,-2,0", []string{short(0, 3)}, nil, []string{"SHARED_LATE=1", "SHARED_RENAME=1"}, []int{1, 1, 1}, 2},
		// two datasets that have used up their quotas report the same as a full pool, 0. Each
		// is short of 3, and after the first pass there must be another one
		{"quotas_full", []string{"0,512,0", "0,512,0"}, zfs, []string{short(0, 3)}, nil, []string{"SHARED_LATE=1"}, []int{3, 3}, 3},
		{"quotas_full_no_rename", []string{"0,512,0", "0,512,0"}, zfs, []string{short(0, 3)}, nil, []string{"SHARED_LATE=1", "SHARED_RENAME=1"}, []int{3, 3}, 3},
		// the free files are not known (btrfs)
		{"pool_no_files", one, fmt.Sprintf("%d,-1,0", free), []string{short(free, 3)}, nil, []string{"SHARED_LATE=1"}, []int{1, 1, 1}, 2},
		// two disks, each short of 3: with other numbers, with the same free space only, both
		// full without known files (one pass is enough: they are not taken for one)
		{"disks", two, fmt.Sprintf("%d,1000,2 %d,1000,2", free, free+8192), []string{short(free, 3)}, []string{"-O1"}, nil, []int{3, 3}, 1},
		{"disks_same_space", two, fmt.Sprintf("%d,1000,2 %d,1001,2", free, free), []string{short(free, 3)}, []string{"-O1"}, nil, []int{3, 3}, 1},
		{"disks_full_no_files", two, "0,-1,0 0,-1,0", []string{short(0, 3)}, []string{"-O1"}, nil, []int{3, 3}, 1},
		// two disks with the same numbers by chance are taken for one: the first pass frees
		// too little, the next ones the rest, and not more
		{"disks_same_numbers", two, fmt.Sprintf("%d,1000,2 %d,1000,2", free, free), []string{short(free, 3)}, nil, nil, []int{3, 3}, 3},
		{"disks_same_numbers_late", two, fmt.Sprintf("%d,1000,2 %d,1000,2", free, free), []string{short(free, 3)}, nil, []string{"SHARED_LATE=1"}, []int{3, 3}, 3},
		{"disks_same_numbers_dirsize", two, fmt.Sprintf("%d,1000,2 %d,1000,2", free, free), []string{short(free, 3) + "\nexpiremethod dirsize"}, nil, nil, []int{3, 3}, 3},
		{"disks_same_numbers_one_pass", two, fmt.Sprintf("%d,1000,2 %d,1000,2", free, free), []string{short(free, 3)}, []string{"-O1"}, nil, []int{2, 1}, 1},
		// the same with free files: a directory of disk 0 frees 100, 2 are enough for spool 01;
		// one of disk 1 frees 1, too few for spool 02. That must not cost spool 01 more
		{"disks_same_numbers_files", two, fmt.Sprintf("%d,1000,100 %d,1000,1", free, free),
			[]string{"minfreefiles 1150", "minfreefiles 2000"}, nil, nil, []int{2, 5}, 2},
		// P.01 and P.03 are one pool, P.02 is a disk that had the same numbers when it was
		// compared with P.01. Before question 11, the first for P.03, 3 directories' worth is
		// written to the pool, and only P.03 is found short; or 4 are deleted from it, and P.02
		// is still short of 3
		{"disk_in_pool_written", []string{"0,4096,-1", "1,4096,-1", "0,4096,-1"}, zfs + " " + zfs, []string{fmt.Sprintf("minfree %dk", free>>10)}, nil,
			[]string{fmt.Sprintf("SHARED_WRITE=11,%d", 3*dir)}, []int{0, 0, 3}, 2},
		{"disk_in_pool_freed", []string{"0,4096,-1", "1,4096,-1", "0,4096,-1"}, zfs + " " + zfs, []string{short(free, 3)}, nil,
			[]string{fmt.Sprintf("SHARED_WRITE=11,%d", -4*dir)}, []int{1, 3, 0}, 3},
		// each file system goes by its own number. One pool, two recordsizes: P.02 rounds down
		// to 100 MiB, P.01 has 102912 KiB, and both have enough
		{"pool_rounded_down", []string{"0,4096,-1", "0,1048576,-1"}, "105381888,-2,0", []string{"minfree 102656k", "minfree 102400k"}, nil, nil, []int{0, 0}, 1},
		// the directory of P.01 fills the next MiB, so that P.02, which has more free then than
		// its first number and 64 KiB, needs none
		{"pool_cross_block", []string{"0,4096,-1", "0,1048576,-1"}, "105840640,-2,0", []string{"minfree 101m"}, nil, nil, []int{1, 0}, 2},
		// the same with free files, of which ZFS has one for each 512 bytes: short of 3
		{"pool_file_limit", one[:2], zfs, []string{fmt.Sprintf("minfreefiles %d", (free+3*dir-dir/2)/512)}, nil, nil, []int{2, 1}, 2},
		// two disks whose numbers differ by less than a block of P.02: P.01 is short of 2
		{"disks_within_a_block", []string{"0,4096,-1", "1,1048576,-1"}, "104726528,1000,2 104857600,1000,2", []string{"minfree 100m"}, nil, nil, []int{2, 0}, 2},
		// P.02 is asked first with 99 MiB (question 6), and has the 100 MiB of P.01 when they are
		// compared (8 to 10). By its first number it gives up one directory, as it always did;
		// P.01 is not short
		{"disks_older_number", []string{"1,4096,-1", "0,4096,-1", "2,4096,-1"}, "103809024,-2,0 104857600,-2,0 115343360,-2,0",
			[]string{"minfree 100m"}, nil, []string{"SHARED_WRITE=9,-1048576"}, []int{0, 1, 0}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Unix() / 60
			var names, sets []string
			spooldirs := strings.Contains(tc.limits[0], "spooldirs")
			ctl, meta := "", ""
			for i, set := range tc.sets {
				name := fmt.Sprintf("P.%02d", i+1)
				if spooldirs {
					name = fmt.Sprintf("P.01/N.%02d", i)
				}
				names = append(names, name)
				if strings.Count(set, ",") == 2 {
					set += fmt.Sprintf(",%d", i)
				}
				sets = append(sets, name+","+set)
				if !spooldirs || i == 0 {
					ctl += fmt.Sprintf("spool %02d\n    %s\nend\n", i+1, strings.ReplaceAll(tc.limits[min(i, len(tc.limits)-1)], "\n", "\n    "))
					meta += fmt.Sprintf("    spool %02d\n", i+1)
				}
			}
			var home string
			dirOf := func(set, n int) string { // the n-th oldest directory of a set
				age := int64(1000 - 10*(n*len(names)+set))
				return filepath.Join(home, names[set], fmt.Sprintf("D.%08x", now-age))
			}
			s := NewSite(t, SiteOptions{
				NoStart:  true,
				SpoolCtl: ctl + "metaspool m\n" + meta + "end\nexpire * m\n",
				Setup: func(tb testing.TB, s *Site) {
					home = filepath.Join(s.Dir, "spool", "news")
					for set := range names {
						for n := range dirs {
							d := dirOf(set, n)
							if err := os.MkdirAll(d, 0o755); err != nil {
								tb.Fatal(err)
							}
							if err := os.WriteFile(filepath.Join(d, "B.0001"), body, 0o644); err != nil {
								tb.Fatal(err)
							}
						}
					}
				},
			})
			mark := filepath.Join(t.TempDir(), "asked")
			args := append([]string{"-a", "-h0", "-v"}, tc.args...)
			base := s.Env
			s.Env = append(slices.Clone(base), lockFaultEnv(so), "SHARED_HOME="+home, "SHARED_SETS="+strings.Join(sets, " "),
				"SHARED_POOLS="+tc.pools, fmt.Sprintf("SHARED_DIRS=%d", dirs), "SHARED_MARK="+mark)
			s.Env = append(s.Env, tc.env...)
			out, err := s.TryRun("dexpire", args...)
			s.Env = base
			if err != nil {
				t.Errorf("dexpire %q: %v", args, err)
			}
			b, _ := os.ReadFile(mark)
			for _, name := range names {
				for _, call := range []string{"stat ", "statfs "} {
					if !strings.Contains(string(b), call+name+"\n") {
						t.Fatalf("the shim was never asked for %s%s:\n%s", call, name, out)
					}
				}
			}
			if strings.Contains(strings.Join(tc.env, " "), "SHARED_WRITE") {
				var asked []string
				for _, l := range strings.Split(string(b), "\n") {
					if name, ok := strings.CutPrefix(l, "statfs P."); ok {
						asked = append(asked, name)
					}
				}
				want := "01 02 03 01 01 02 02 01 02 01 03"
				if got := strings.Join(asked, " "); !strings.HasPrefix(got, want) {
					t.Errorf("the questions for the free space: %s ..., want %s", got[:min(len(want), len(got))], want)
				}
			}
			if strings.HasSuffix(tc.name, "_no_rename") && !strings.Contains(string(b), "rename D.") {
				t.Errorf("no rename was refused")
			}
			for set, name := range names {
				gone := 0
				for n := range dirs {
					if slices.Contains(tc.args, "-n") {
						if strings.Contains(out, fmt.Sprintf("    -%s/%s ... done.\n", name, filepath.Base(dirOf(set, n)))) {
							gone++
						}
						f := filepath.Join(dirOf(set, n), "B.0001")
						if b, err := os.ReadFile(f); err != nil || !bytes.Equal(b, body) {
							t.Errorf("-n changed %s: %d bytes, %v", f, len(b), err)
						}
					} else if _, err := os.Stat(filepath.Join(dirOf(set, n), "B.0001")); err != nil {
						if gone != n {
							t.Errorf("the file of %s is gone, but not one that is older", dirOf(set, n))
						}
						gone++
					}
				}
				if gone != tc.want[set] {
					t.Errorf("%s: %d directories removed, want %d", name, gone, tc.want[set])
				}
			}
			if n := strings.Count(out, "Spool scan pass"); n < tc.passes {
				t.Errorf("%d passes, want %d or more", n, tc.passes)
			}
			if t.Failed() {
				t.Logf("dexpire %q:\n%s", args, out)
			}
		})
	}
}
