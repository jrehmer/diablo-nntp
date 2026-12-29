package e2e

import (
	"os/exec"
	"strings"
	"testing"
)

// TestReaderBanExpiredEntryKeepsChain (D-734): a ban that has run out leaves the list
// (lib/iplist.c, readerban of dreaderd) without the bans behind it in the same hash chain.
// The entry was cleared with its link to the next one, so hosts with a ban still running
// were let in again. A driver calls the functions with a hash of one chain; dreaderd only
// uses them in a build with READER_BAN_LISTS.
func TestReaderBanExpiredEntryKeepsChain(t *testing.T) {
	exe := libdiabloDriver(t, ipListDriver, "iplistdrv", "ban list driver")
	out, err := exec.Command(exe).CombinedOutput()
	if err != nil {
		t.Fatalf("ban list driver: %v\n%s", err, out)
	}
	want := []string{
		"expired a: -1",
		"b behind it: 0",
		"c behind it: 0",
		"d in the free place: 0",
		"b after d was added: 0",
		"c after d was added: 0",
		"c added again behind a free place: 0",
		"entries: 2",
	}
	if got := strings.TrimSpace(string(out)); got != strings.Join(want, "\n") {
		t.Errorf("ban list driver:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

// Each address is banned (count 0) when added; time 1000 is when they are added.
const ipListDriver = `#include "defs.h"

int VerboseOpt;

static IPList *List;

static void
add(char *ip, int count, time_t expire)
{
    IPListAdd(&List, ip, count, expire, 1, 8);
}

static void
check(const char *what, char *ip, time_t t)
{
    printf("%s: %d\n", what, IPListCheck(List, ip, 0, 0, t, 1));
}

int
main(void)
{
    IPList *ipl;
    int n = 0;

    add("192.0.2.1", 0, 1010);
    add("192.0.2.2", 0, 1100);
    add("192.0.2.3", 0, 1100);
    check("expired a", "192.0.2.1", 1020);
    check("b behind it", "192.0.2.2", 1020);
    check("c behind it", "192.0.2.3", 1020);

    /* the place of a is used again */
    add("192.0.2.4", 0, 1030);
    check("d in the free place", "192.0.2.4", 1020);
    check("b after d was added", "192.0.2.2", 1020);
    check("c after d was added", "192.0.2.3", 1020);

    /* d runs out; c is still found behind it, and not entered a second time */
    (void)IPListCheck(List, "192.0.2.4", 0, 0, 1040, 1);
    add("192.0.2.3", 5, 1100);
    check("c added again behind a free place", "192.0.2.3", 1040);
    for (ipl = List; ipl != NULL; ipl = ipl->il_next)
	n += (ipl->il_ip != NULL);
    printf("entries: %d\n", n);
    return 0;
}
`
