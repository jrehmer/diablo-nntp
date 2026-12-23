package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Model ENOSPC beyond the original index's allocated end. The replacement
// is matched too: passing only by avoiding writes to the original is not a
// valid fault-injection test. A marker proves the fault fired.
const expiryFullSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <fcntl.h>
/*FDPATH*/
ssize_t write(int fd, const void *buf, size_t n) {
    static ssize_t (*real)(int,const void *,size_t);
    const char *limit = getenv("EXPIRY_LIMIT");
    const char *marker = getenv("EXPIRY_FAULT");
    char path[4096];
    if (!real) real = dlsym(RTLD_NEXT,"write");
    fdpath(fd,path,sizeof(path));
    if (limit && marker && (strstr(path,"/o.0.e2e.test") ||
            strstr(path,"/.o.0.e2e.test") || strstr(path,"/.resize-"))) {
        off_t at = lseek(fd,0,SEEK_CUR), end = atoll(limit);
        if (at >= end) {
            int f = open(marker,O_WRONLY|O_CREAT,0600);
            if (f >= 0) close(f);
            errno = ENOSPC; return -1;
        }
        if ((off_t)n > end-at) n = end-at;
    }
    return real(fd,buf,n);
}
`

func TestOverviewResizeFailureRetainsIndex(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			_, spool := spoolStore(t)
			s := NewReaderSite(t, ReaderOptions{Spool: spool, NoStart: true,
				Config: map[string]string{"readergrouphash": "hierarchy"},
				Files:  map[string]string{"dexpire.ctl": "*:x30:a2048\n"}})
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NE", "=5000")
			s.Run(t, "dgrpctl", "adjust", "e2e.test", "NB", "=5001")
			restartReader(t, s)
			ids := expiryFeed(t, s, "e2e.test", 1500)
			s.Proc.Stop()
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			index := filepath.Join(home, "e2e", "o.0.e2e.test")
			before, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "fault")
			limit := int64((len(before) + 4095) / 4096 * 4096)
			if !full {
				limit *= 2
			}
			so := preloadShim(t, "expiry-full", expiryFullSource)
			out, runErr := runWith(t, s, "", []string{lockFaultEnv(so),
				fmt.Sprintf("EXPIRY_LIMIT=%d", limit), "EXPIRY_FAULT=" + marker}, "dexpireover", "-a", "-v")
			_, faultErr := os.Stat(marker)
			if (faultErr == nil) != full {
				t.Fatalf("fault activation=%v, want %v\n%s", faultErr == nil, full, out)
			}
			if full {
				if runErr == nil {
					t.Errorf("failed resize reported success\n%s", out)
				}
				after, err := os.ReadFile(index)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Error("failed resize changed the original index")
				}
			} else if runErr != nil {
				t.Fatalf("control resize: %v\n%s", runErr, out)
			}
			restartReader(t, s)
			_, over := expiryOver(t, s, "e2e.test", 5001, 6500)
			if missing, n := expiryMissing(over, 5001, ids); n != 0 {
				t.Errorf("%d articles lost: %s", n, missing)
			}
		})
	}
}
