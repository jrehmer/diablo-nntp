package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// cacheLimitFunction takes the definition from the source beside DIABLO_BIN.
// It rejects a missing or ambiguous definition instead of testing a copied formula.
func cacheLimitFunction(t *testing.T, source string) string {
	t.Helper()
	starts := regexp.MustCompile(`(?m)^OverCacheLimit\(void\)[ \t\r\n]*\{`).FindAllStringIndex(source, -1)
	if len(starts) != 1 {
		t.Fatalf("OverCacheLimit definitions: %d, want exactly one", len(starts))
	}
	start := starts[0][0]
	brace := strings.IndexByte(source[start:], '{') + start
	depth, state := 0, byte('n')
	for i := brace; i < len(source); i++ {
		c := source[i]
		next := byte(0)
		if i+1 < len(source) {
			next = source[i+1]
		}
		switch state {
		case 'l':
			if c == '\n' {
				state = 'n'
			}
		case 'b':
			if c == '*' && next == '/' {
				state = 'n'
				i++
			}
		case 's', 'q':
			if c == '\\' {
				i++
			} else if (state == 's' && c == '"') || (state == 'q' && c == '\'') {
				state = 'n'
			}
		default:
			if c == '/' && next == '/' {
				state = 'l'
				i++
			} else if c == '/' && next == '*' {
				state = 'b'
				i++
			} else if c == '"' {
				state = 's'
			} else if c == '\'' {
				state = 'q'
			} else if c == '{' {
				depth++
			} else if c == '}' {
				depth--
				if depth == 0 {
					return "int\n" + source[start:i+1]
				}
			}
		}
	}
	t.Fatal("OverCacheLimit definition has no closing brace")
	return ""
}

func TestReaderOverviewCacheSourceLimit(t *testing.T) {
	b := os.Getenv(EnvBin)
	if b == "" || !filepath.IsAbs(b) {
		t.Fatalf("%s must be an absolute path to this test tree's dbin", EnvBin)
	}
	root := filepath.Dir(filepath.Clean(b))
	if filepath.Base(b) != "dbin" {
		t.Fatalf("%s=%s: want this tree's dbin directory", EnvBin, b)
	}
	for _, name := range []string{"dreaderd/defs.h", "lib/defs.h", "lib/config.h"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("source tree %s: %v", name, err)
		}
	}
	sourcePath := filepath.Join(root, "dreaderd", "group.c")
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	function := cacheLimitFunction(t, string(source))
	t.Logf("extracted OverCacheLimit from %s", sourcePath)
	harness := `#include "dreaderd/defs.h"
#include <sys/resource.h>
#include <sys/select.h>
#include <syslog.h>
#include <stdio.h>
#include <stdlib.h>
#include <stdarg.h>
/* Preserve and report native headers before a harness-only controlled ceiling.
 * Equal native macros cannot distinguish the two formulas. Lower only MAXFDS
 * in that case to model a smaller connection table; leave FD_SETSIZE alone.
 * This is a source contract test, not native illumos runtime evidence. */
enum { CacheNativeMaxFds = MAXFDS, CacheNativeFdSetSize = FD_SETSIZE };
#if MAXFDS == FD_SETSIZE
#undef MAXFDS
#define MAXFDS (CacheNativeMaxFds / 2)
#define CACHE_CONTROLLED_CEILING 1
#else
#define CACHE_CONTROLLED_CEILING 0
#endif
struct DiabloOpts DOpts;
static int OvCacheMax;
static long OvFdHigh;
static rlim_t TestLimit;
static int testGetrlimit(int resource, struct rlimit *rl) {
    if (resource != RLIMIT_NOFILE) abort();
    rl->rlim_cur = TestLimit;
    rl->rlim_max = TestLimit;
    return 0;
}
void logit(int priority, const char *format, ...) { (void)priority; (void)format; }
#define getrlimit testGetrlimit
` + function + `
#undef getrlimit
int main(void) {
    long bound, high, cap;
    int got;
    printf("native MAXFDS=%ld FD_SETSIZE=%ld sizeof(fd_set)=%zu\n",
        (long)CacheNativeMaxFds, (long)CacheNativeFdSetSize, sizeof(fd_set));
    printf("ceiling mode=%s effective MAXFDS=%ld FD_SETSIZE=%ld\n",
        CACHE_CONTROLLED_CEILING ? "controlled source contract" : "native source contract",
        (long)MAXFDS, (long)FD_SETSIZE);
    if (MAXFDS <= 0 || FD_SETSIZE <= MAXFDS) return 4;
    DOpts.ReaderThreads = 8;
    DOpts.ReaderOvCache = 10000;
    TestLimit = (rlim_t)FD_SETSIZE;
    got = OverCacheLimit();
    bound = MAXFDS;
    high = bound - 2L * DOpts.ReaderThreads - 64;
    if (high < bound / 2) high = bound / 2;
    cap = high / 3;
    if (cap < OV_CACHE_MAX) cap = OV_CACHE_MAX;
    printf("high-limit: cache=%d pressure=%ld expected=%ld/%ld\n", got, OvFdHigh, cap, high);
    if (got != cap || OvFdHigh != high) return 1;
    OvCacheMax = 0;
    TestLimit = (rlim_t)(MAXFDS / 2);
    got = OverCacheLimit();
    bound = (long)TestLimit;
    high = bound - 2L * DOpts.ReaderThreads - 64;
    if (high < bound / 2) high = bound / 2;
    cap = high / 3;
    if (cap < OV_CACHE_MAX) cap = OV_CACHE_MAX;
    printf("low-limit: cache=%d pressure=%ld expected=%ld/%ld\n", got, OvFdHigh, cap, high);
    if (got != cap || OvFdHigh != high) return 2;
    OvCacheMax = 0;
    DOpts.ReaderOvCache = 0;
    got = OverCacheLimit();
    printf("default: cache=%d\n", got);
    if (got != OV_CACHE_MAX) return 3;
    return 0;
}
`
	dir := t.TempDir()
	cfile := filepath.Join(dir, "cache-limit.c")
	exe := filepath.Join(dir, "cache-limit")
	if err := os.WriteFile(cfile, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	cc := shimCC(t)
	cmd := exec.Command(cc, "-I", root, "-o", exe, cfile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile extracted cache limit: %v\n%s", err, out)
	}
	cmd = exec.Command(exe)
	out, err := cmd.CombinedOutput()
	t.Logf("actual source result:\n%s", out)
	if err != nil {
		t.Fatalf("actual OverCacheLimit failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "high-limit:") || !strings.Contains(string(out), "low-limit:") || !strings.Contains(string(out), "default:") {
		t.Fatal(fmt.Sprintf("missing control output: %s", out))
	}
}
