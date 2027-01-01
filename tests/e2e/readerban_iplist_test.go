package e2e

import (
	"os/exec"
	"strings"
	"testing"
)

// TestReaderBanExpiredEntryKeepsChain (D-734): a ban that has run out leaves the list
// (lib/iplist.c, readerban of dreaderd) without the bans behind it in the same hash chain.
// The entry was cleared with its link to the next one, so hosts with a ban still running
// were let in again. A ban that has run out also makes room for a new one when its host does
// not come back; else a full chain took no more bans. A driver calls the functions with a hash of one chain; dreaderd only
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
		"places: 3",
		"c added again behind a free place: 0",
		"entries: 2",
		"e in a chain that was full: 0",
	}
	if got := strings.TrimSpace(string(out)); got != strings.Join(want, "\n") {
		t.Errorf("ban list driver:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

// Each address is banned (count 0) when added. The times are seconds from now.
const ipListDriver = `#include "defs.h"

int VerboseOpt;

static IPList *List;
static time_t Now;

static void
add(char *ip, int count, time_t expire)
{
    IPListAdd(&List, ip, count, Now + expire, 1, 2);
}

static void
check(const char *what, char *ip, time_t t)
{
    printf("%s: %d\n", what, IPListCheck(List, ip, 0, 0, Now + t, 1));
}

int
main(void)
{
    IPList *ipl;
    int n = 0;

    Now = time(NULL);
    add("192.0.2.1", 0, 100);
    add("192.0.2.2", 0, 1000);
    add("192.0.2.3", 0, 1000);
    check("expired a", "192.0.2.1", 200);
    check("b behind it", "192.0.2.2", 200);
    check("c behind it", "192.0.2.3", 200);

    /* the place of a is used again */
    add("192.0.2.4", 0, 300);
    check("d in the free place", "192.0.2.4", 200);
    check("b after d was added", "192.0.2.2", 200);
    check("c after d was added", "192.0.2.3", 200);
    for (ipl = List; ipl != NULL; ipl = ipl->il_next)
	++n;
    printf("places: %d\n", n);
    n = 0;

    /* d runs out; c is still found behind it, and not entered a second time */
    (void)IPListCheck(List, "192.0.2.4", 0, 0, Now + 400, 1);
    add("192.0.2.3", 5, 1000);
    check("c added again behind a free place", "192.0.2.3", 400);
    for (ipl = List; ipl != NULL; ipl = ipl->il_next)
	n += (ipl->il_ip != NULL);
    printf("entries: %d\n", n);

    /* the chain is full of bans that have run out, and nobody has asked for these */
    List = NULL;
    add("192.0.2.1", 0, -1);
    List->il_next = calloc(3, sizeof(*ipl));
    for (n = 0, ipl = List; n < 3; ++n) {
	if (n > 0)
	    ipl->il_next = ipl + 1;
	ipl = ipl->il_next;
	ipl->il_ip = strdup("192.0.2.9");
	ipl->il_expire = Now - 1;
    }
    add("192.0.2.5", 0, 1000);
    check("e in a chain that was full", "192.0.2.5", 200);
    return 0;
}
`
