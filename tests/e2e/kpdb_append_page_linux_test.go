package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// appendPageSource: at a pwrite() at the end of append.kp, into a page that holds a part of the
// file already, it marks whether that page is in the page table of the process, which is only so
// for a page that is in the page cache with its data. An append at the start of a page is not
// marked. The page table is read from /proc/self/pagemap, so nothing depends on the file system.
const appendPageSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
/*FDPATH*/
/*MARK*/
static void
look(int fd, long long off)
{
    char path[4096], line[4400];
    long pg = getpagesize();
    long long page = off - off % pg;
    struct stat st;
    FILE *f;
    int maps = 0, in = 0, pm;

    fdpath(fd, path, sizeof(path));
    if (strstr(path, "/append.kp") == NULL || fstat(fd, &st) < 0 || off != st.st_size || off == page)
	return;
    if ((pm = open("/proc/self/pagemap", O_RDONLY)) < 0 || (f = fopen("/proc/self/maps", "r")) == NULL) {
	shim_mark("no pagemap");
	return;
    }
    while (fgets(line, sizeof(line), f) != NULL) {
	unsigned long start, end;
	unsigned long long moff;
	uint64_t e = 0;

	if (strstr(line, path) == NULL || sscanf(line, "%lx-%lx %*s %llx", &start, &end, &moff) != 3)
	    continue;
	++maps;
	if (page < (long long)moff || page - (long long)moff >= (long long)(end - start))
	    continue;
	if (pread(pm, &e, sizeof(e), (off_t)((start + (page - moff)) / pg * 8)) != sizeof(e))
	    shim_mark("no pagemap");
	in |= (int)(e >> 63);		/* page present */
    }
    fclose(f);
    close(pm);
    shim_mark("append %lld in %d maps %d", off, in, maps);
}

#define PWRITE(name, type) \
ssize_t name(int fd, const void *buf, size_t len, type off) \
{ \
    __typeof__(&name) real = dlsym(RTLD_NEXT, #name); \
    look(fd, off); \
    return real(fd, buf, len, off); \
}
PWRITE(pwrite, off_t)
#ifdef __GLIBC__
PWRITE(pwrite64, off64_t)
#endif
`

// TestKPDBAppendPagePresent (D-715): dkp has the last page of the file mapped and read when it
// appends to that page. On ZFS on Linux the page can otherwise come into the page cache during the
// write, by a lookup or a LIST of another process, and stay there with zeros over the new record
// (openzfs/zfs #14548). A race would be needed to see the zeros, so the test looks at the page
// table of dkp at each append.
//
// The file has 5000 groups in the order of their names. dkp changes the first ones, which it finds
// without a look at the end of the file.
func TestKPDBAppendPagePresent(t *testing.T) {
	so := preloadShim(t, "appendpage", withFdPath(withMark(appendPageSource)))
	page := os.Getpagesize()
	for _, tc := range []struct {
		name    string
		tail    func(size int) int // bytes of a torn record at the end
		change  int                // groups changed
		appends int                // appends into a page that holds data
	}{
		{"replace", func(int) int { return 0 }, 5, 5},
		// the newline that ends the torn record, and the new record
		{"torn tail", func(size int) int { return 2*page - size%page - page/2 }, 1, 2},
		// the newline begins a new page, the record follows it there
		{"torn tail to the end of its page", func(size int) int { return 2*page - size%page }, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "append.kp")
			var b strings.Builder
			b.WriteString("$V00.00 00000000 00000000 0FFFFFFF\n")
			for i := range 5000 {
				fmt.Fprintf(&b, "+00000000.0000:e2e.g%04d S=y NB=0000000001 NE=0000000007 CTS=6770ab12 LMTS=6770ab12 GD=old\n", i)
			}
			if err := os.WriteFile(db, []byte(b.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			dkpRun(t, "", "-s", db)
			old, err := os.ReadFile(db)
			if err != nil {
				t.Fatal(err)
			}
			if c := string(old[26:34]); c != "00000000" || len(old) != b.Len() {
				t.Fatalf("setup: dkp -s left %q in the control line and %d bytes, want 00000000 and %d", c, len(old), b.Len())
			}
			if n := tc.tail(len(old)); n > 0 {
				torn := "+00000000.0000:e2e.torn GD="
				if err := os.WriteFile(db, append(old, torn+strings.Repeat("x", n-len(torn))...), 0o644); err != nil {
					t.Fatal(err)
				}
				// the time in the control line: a later one makes the next open sort
				sec, err := strconv.ParseInt(string(old[17:25]), 16, 64)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(db, time.Unix(sec, 0), time.Unix(sec, 0)); err != nil {
					t.Fatal(err)
				}
			}

			var in strings.Builder
			for i := range tc.change {
				fmt.Fprintf(&in, "e2e.g%04d GD=longer.%d\n", i, i)
			}
			mark := filepath.Join(t.TempDir(), "mark")
			cmd := exec.Command(filepath.Join(bin(t), "dkp"), "-w", db)
			cmd.Env = append(os.Environ(), lockFaultEnv(so), "SHIM_MARK="+mark)
			cmd.Stdin = strings.NewReader(in.String())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("dkp -w: %v\n%s", err, out)
			}
			for i := range tc.change {
				g := fmt.Sprintf("e2e.g%04d", i)
				if live, _, _ := kpRecords(t, db, g); len(live) != 1 || !strings.HasSuffix(live[0], fmt.Sprintf(" NE=0000000007 CTS=6770ab12 LMTS=6770ab12 GD=longer.%d", i)) {
					t.Errorf("records of %s after dkp -w: %q", g, live)
				}
			}

			if len(shimMarked(mark, "no pagemap")) > 0 {
				t.Skip("this process may not read /proc/self/pagemap")
			}
			marks := shimMarked(mark, " append ")
			if len(marks) != tc.appends {
				t.Errorf("%d appends into a page with data, want %d: %q", len(marks), tc.appends, marks)
			}
			for _, l := range marks {
				var pid, off, present, maps int
				if _, err := fmt.Sscanf(l, "%d append %d in %d maps %d", &pid, &off, &present, &maps); err != nil {
					t.Fatalf("mark %q: %v", l, err)
				}
				if present != 1 {
					t.Errorf("the append at %d goes into a page that dkp has not in its page table", off)
				}
				if maps > 2 { // the database and its last page
					t.Errorf("the append at %d: dkp has the file mapped %d times, want at most 2", off, maps)
				}
			}
		})
	}
}
