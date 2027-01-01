
/*
 * DIDUMP.C	Dump or trace a dhistory file
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 */

#include "defs.h"
#include <stdint.h>

int TraceMode = 0;
int DNPOpt = 0;
int FOpt = 0;
off_t FCount = 0;
off_t StartOff = 0;
int LineModeOpt = 0;
int VerboseOpt = 0;
int QuietOpt = 0;
int VerifyHistory = 0;
int NextOpt = 0;
int EntriesOpt = 0;
int EmptyOpt = 0;
int ShowProgress = 0;
int DumpHashOnly = 0;
char *FindHash = NULL;
time_t MaxAge = -1;
int HistoryVersion = 0;
off_t HOffset = 0;

HistIndex ExpireDropCount, ExpireKeepCount, MaxAgeCount;
HistIndex ZeroGmtCount, LookupCount, DumpedCount;

void DumpTrace(int fd, uint32 hsize, int rsize);
void DumpQuick(int fd, int rsize);
void DumpChain(int fd, uint32 hsize, int rsize, hash_t *hv);

void
Usage(void)
{
    printf("Dump the history file entries to stdout.\n\n");
    printf("didump [-e] [-f] [-H msgid|hash] [-h] [-l] [-n] [-p] [-r remember] [-t]\n");
    printf("\t[-TN] [-v] [-x] [-C diablo.config] [-d[n]] [-V] [@offset] dhistory-file\n");
    printf("  where:\n");
    printf("\tdefault\t- quick dump\n");
    printf("\t-e\t- also dump an ENTRIES line - useful for diload progress\n");
    printf("\t-f\t- 'tail -f' the history file\n");
    printf("\t-H\t- dump hash trace for specified Message-ID or hash\n");
    printf("\t-h\t- display entries not found with a HistoryLookup\n");
    printf("\t-l\t- line mode - flush output after every line\n");
    printf("\t-m\t- dump msgid hashes only\n");
    printf("\t-n\t- also dump the value of the 'next' pointer\n");
    printf("\t-p\t- show progress on stderr\n");
    printf("\t-q\t- quiet - don't show stats\n");
    printf("\t-rN\t- set rememberdays\n");
    printf("\t-t\t- hash table trace (slow)\n");
    printf("\t-TN\t- don't dump articles older than N seconds\n");
    printf("\t-v\t- Include additional (synthesized) info\n");
    printf("\t-x\t- do not dump records older than rememberdays old\n");
    printf("\t-z\t- include entries with a gmt of zero in the dump\n");
    printf("\t-Cfile\t- specify diablo.config to use\n");
    printf("\t-d[n]\t- set debug [with optional level]\n");
    printf("\t-V\t- print version and exit\n");
    printf("\t@\t- specify the starting offset (in bytes)\n");
    exit(1);
}

int
main(int ac, char **av)
{
    int fd;
    int i;
    uint32 hsize = 1024 * 1024;
    int rsize;
    struct stat st;
    char *fileName = NULL;

    LoadDiabloConfig(ac, av);

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];

	if (*ptr != '-') {
	    if (*ptr == '@') {
		StartOff = strtoll(ptr + 1, NULL, 0);
		continue;
	    }
	    if (fileName) {
		fprintf(stderr, "unexpected argument\n");
		exit(1);
	    }
	    fileName = ptr;
	    continue;
	}
	ptr += 2;
	switch(ptr[-1]) {
	case 'e':
	    EntriesOpt = 1;
	    break;
	case 'f':
	    FOpt = 1;
	    if (*ptr)
		FCount = strtoll(ptr, NULL, 0);
	    break;
	case 'H':
	    FindHash = (*ptr ? ptr : av[++i]);
	    break;
	case 'h':
	    VerifyHistory = 1;
	    break;
	case 'l':
	    LineModeOpt = 1;
	    break;
	case 'm':
	    DumpHashOnly = 1;
	    break;
	case 'n':
	    NextOpt = 1;
	    break;
	case 'p':
	    ShowProgress = 1;
	    break;
	case 'q':
	    QuietOpt = 1;
	    break;
	case 'r':
	    if (!*ptr)
		ptr = av[++i];
	    DOpts.RememberSecs = TimeSpec(ptr, "d");
	    if (DOpts.RememberSecs == -1)
		Usage();
	    break;
	case 'T':
	    MaxAge = btimetol(*ptr ? ptr : av[++i]);
	    break;
	case 't':
	    TraceMode = 1;
	    break;
	case 'v':
	    if (*ptr)
		VerboseOpt = strtol(ptr, NULL, 0);
	    else
		++VerboseOpt;
	    break;
	case 'x':
	    DNPOpt = 1;
	    break;
	case 'z':
	    EmptyOpt = 1;
	    break;
	/* Common options */
	case 'C':		/* parsed by LoadDiabloConfig */
	    if (*ptr == 0)
		++i;
	    break;
	case 'd':
	    DebugOpt = 1;
	    if (*ptr)
		DebugOpt = strtol(ptr, NULL, 0);
	    break;
	case 'V':
	    PrintVersion();
	    break;
	default:
	    if (isdigit((unsigned char)ptr[-1])) {
		FCount = strtoll(ptr - 1, NULL, 0);
	    } else {
		fprintf(stderr, "illegal option: %s\n", ptr - 2);
		Usage();
	    }
	}
    }

    if (fileName == NULL) {
	Usage();
    }

    /*
     * -H and -h hash with the msgidhash method of this file's entries,
     * whatever diablo.config says (HGF_FILEHASH); so does the dump below,
     * from the header it reads.
     */
    if (VerifyHistory || FindHash != NULL)
	HistoryOpen(fileName, HGF_READONLY | HGF_FILEHASH);

    if (VerboseOpt)
	LoadSpoolCtl(0, 1);

    if (DNPOpt && TraceMode) {
	fprintf(stderr, "-x only works for quick dumps\n");
	exit(1);
    }

    if ((fd = open(fileName, O_RDONLY)) >= 0 && fstat(fd, &st) == 0) {
	/*
	 * the history file starts with a header
	 */
	HistHead hh;

	if (read(fd, &hh, sizeof(hh)) != sizeof(hh)) {
	    fprintf(stderr, "corrupted history file\n");
	    exit(1);
	}
	if (!HistHeadMagicOK(&hh)) {
	    fprintf(stderr, "corrupted history file\n");
	    exit(1);
	}
	if (hh.version > HVERSION) {
	    fprintf(stderr, "WARNING! Version mismatch file V%d, expecting V%d\n", hh.version, HVERSION);
	    fprintf(stderr, "dump may be invalid\n");
	}
	HistoryVersion = hh.version;
	/* -f hashes a Message-ID with the method of this file's entries */
	DOpts.MsgIdHashMethod = HistHeadMsgIdHash(&hh);
	/*
	 * A damaged header must not make the record size 0 or smaller
	 * than a record (pieces of records dumped as entries, a read
	 * past the last one).
	 */
	if (hh.henSize < HistRecSize(HistoryVersion) || hh.henSize > 4096) {
	    fprintf(stderr, "corrupted history file - record size %d (expected %d)\n",
		(int)hh.henSize, (int)HistRecSize(HistoryVersion));
	    exit(1);
	}
	rsize = hh.henSize;
	hsize = hh.hashSize;
	HOffset = hh.headSize + (off_t)hsize * HistSlotSize(HistoryVersion);

	lseek(fd, hh.headSize, 0);

	if (!QuietOpt)
	    fprintf(stderr, "Dumping, hash table %u entries, record size %d\n",
							hsize, rsize);

	if (TraceMode) {
	    DumpTrace(fd, hsize, rsize);
	} else if (FindHash != NULL) {
	    hash_t hv;
	    if (*FindHash == '<')
		hv = msgidhash(FindHash);
	    else
		sscanf(FindHash, "%x.%x", &hv.h1, &hv.h2);
	    DumpChain(fd, hsize, rsize, &hv);
	} else {
	    DumpQuick(fd, rsize);
	}
	close(fd);
    } else {
	fprintf(stderr, "open failed\n");
	exit(1);
    }
    return(0);
}

void
PrintTrace(int fd, HistIndex index, int rsize)
{
    off_t off;
    int maxChainLen = 1000;

    while (index) {
	History h = { 0 };

	unsigned char raw[sizeof(History)];
	int len = HistRecSize(HistoryVersion);

	if (index > (HistIndex)(INT64_MAX - HOffset) / rsize) {
	    fprintf(stderr, "record number out of range\n");
	    break;
	}
	off = HistoryVersion > 1 ? HOffset + (off_t)index * rsize : (off_t)index;
	if (pread(fd, raw, len, off) != len) {
	    fprintf(stderr, "read error @ %llu (%lld)", index, (long long)off);
	    break;
	} else {
	    HistoryDecode(&h, raw, HistoryVersion);
	    printf(" [%llu,%llu %08x.%08x.%04x gm=%d ex=%d boff=%d bsize=%d F=%s part=%d]",
		index, h.next,
		h.hv.h1,
		h.hv.h2,
		(int)h.iter,
		(int)h.gmt,
		(int)h.exp,
		(int)h.boffset,
		(int)h.bsize,
		((h.exp & EXPF_HEADONLY) ? "H" : ""),
		(int)H_SPOOL(h.exp)
	    );
	}
	if (VerboseOpt) {
	    char buf[1024];
	    printf("\n");
	    ArticleFileName(buf, sizeof(buf), &h, ARTFILE_FILE);
	    printf("\tfile=\"%s\"", buf);
	    {
		struct tm *tp;
		time_t t;
		char tbuf[64];

		t = h.gmt * 60;   
		tp = localtime(&t);
		strftime(tbuf, sizeof(tbuf), "%d-%b-%Y %H:%M:%S", tp);
		printf("\ttime=%s\n", tbuf);
	    }
	}
	HistIndex previous = index;
	index = h.next;
	if (HistoryVersion == 4 ? index >= previous : --maxChainLen == 0) {
	    printf(" MAXIMUM CHAIN LENGTH EXCEEDED!");
	    break;
	}
    }
    if (index)
	printf(" offset error: %llu", index);
    printf("\n");
}

static void
readSlots(int fd, void *buf, off_t pos, size_t len)
{
    if ((HistoryVersion == 4 && rflock(fd, pos, len, XLOCK_SH) < 0) ||
	HistoryReadAt(fd, buf, len, pos) < 0 ||
	(HistoryVersion == 4 && rflock(fd, pos, len, XLOCK_UN) < 0)) {
	fprintf(stderr, "Unable to read hash table array\n");
	exit(1);
    }
}

void
DumpTrace(int fd, uint32 hsize, int rsize)
{
    static unsigned char buf[1024 * 1024];
    unsigned width = HistSlotSize(HistoryVersion);
    uint32 i;
    off_t start = lseek(fd, 0, SEEK_CUR);

    for (i = 0; i < hsize; ++i) {
	size_t offset = (i % (sizeof(buf) / width)) * width;
	HistIndex index;

	if (offset == 0) {
	    off_t left = (off_t)(hsize - i) * width;
	    readSlots(fd, buf, start + (off_t)i * width, left < (off_t)sizeof(buf) ? (size_t)left : sizeof(buf));
	}
	index = HistoryIndex(buf + offset, HistoryVersion);
	if (index != 0) {
	    printf("Index %u: ", i);
	    PrintTrace(fd, index, rsize);
	}
    }
}

void
DumpChain(int fd, uint32 hsize, int rsize, hash_t *hv)
{
    unsigned char buf[8];
    unsigned width = HistSlotSize(HistoryVersion);
    off_t slot = (hv->h1 ^ hv->h2) & (hsize - 1);

    readSlots(fd, buf, lseek(fd, 0, SEEK_CUR) + slot * width, width);
    PrintTrace(fd, HistoryIndex(buf, HistoryVersion), rsize);
}

void
DumpQuick(int fd, int rsize)
{
    char *hbuf;
    int n;
    int hlen;
    int rememberMins = DOpts.RememberSecs / 60;
    uint32 gmt = time(NULL) / 60;
    History th;
    off_t seekpos = 0;
    HistIndex totalentries = 0;
    HistIndex count = 0;
    int i;
    int readError = 0;
    History entry, *h = &entry;


    hlen = rsize * 4096;;
    if ((hbuf = (char *)malloc(hlen)) == NULL) {
	fprintf(stderr, "ERROR: Unable to malloc %dB for history cache (%s)\n",
				hlen, strerror(errno));
	/* nothing dumped: no end mark, exit status 1 (as for a read error) */
	exit(1);
    }
    if (StartOff)
	seekpos = lseek(fd, StartOff, 0);
    else if (FOpt || FCount) {
	/* whole records from the first one on, as a plain dump has them */
	off_t first = (off_t)HOffset + (HistoryVersion > 1 ? rsize : 0);
	off_t records = (lseek(fd, 0, 2) - first) / rsize;

	if (records > FCount)
	    first += (records - FCount) * rsize;
	seekpos = lseek(fd, first, 0);
    } else
	seekpos = lseek(fd, HOffset + (HistoryVersion > 1 ? rsize : 0), SEEK_SET);

    {
	struct stat st;

	if (fstat(fd, &st) == -1) {
	    fprintf(stderr, "Unable to fstat history: %s\n", strerror(errno));
	    exit(1);
	}
	totalentries = st.st_size > seekpos ? (st.st_size - seekpos) / rsize : 0;
	if (EntriesOpt)
	    printf("ENTRIES %llu\n", totalentries);
    }
    /*
     * diload loads the hashes as they are, into a history of its own
     * msgidhash method: say which method they are of.  Not for msgidhash
     * hash, so that such a dump stays as it was (and older diloads read it),
     * and not with -m, whose hash list is read by dilookup -s.
     */
    if (!DumpHashOnly && DOpts.MsgIdHashMethod != MSGIDHASH_HASH)
	printf("MSGIDHASH %s\n", MsgIdHashName(DOpts.MsgIdHashMethod));

    if (!QuietOpt)
	fprintf(stderr, "@%lld  %llu records (%d bytes per record)\n",
				(long long)lseek(fd, 0L, 1),
				totalentries, rsize);

top:
    while ((n = HistoryReadRecords(fd, hbuf, hlen, rsize)) > 0) {

	n /= rsize;
	gmt = time(NULL) / 60;

	for (i = 0; i < n; ++i) {
	    HistoryDecode(h, hbuf + i * rsize, HistoryVersion);


	    if (ShowProgress && (count++ % 32768) == 0)
		fprintf(stderr, "%llu/%llu  (%d%%)    \r", count, totalentries,
			(int)((double)count * 100.0 / (double)totalentries));

	    /*
	     * A gmt of zero is an empty entry - don't print it out unless
	     * we are verifying history
	     */
	    if (h->gmt == 0 && !VerifyHistory && !EmptyOpt) {
		ZeroGmtCount++;
		continue;
	    }

	    /*
	     * If we specified a maximum age, then deal with it
	     */
	    if (MaxAge != -1) {
		int32 dgmt = (gmt - h->gmt) * 60;	/* Delta seconds */
		if (dgmt > MaxAge) {
		    MaxAgeCount++;
		    continue;
		}
	    }

	    if (DNPOpt && DOpts.RememberSecs != 0 && H_EXPIRED(h->exp)) {
		int32 dgmt = gmt - h->gmt;	/* DELTA MINUTES */
		if (dgmt < -rememberMins || dgmt > rememberMins) {
		    ExpireDropCount++;
		    continue;
		} else {
		    ExpireKeepCount++;
		}
	    }

	    if (VerifyHistory && HistoryLookupByHash(h->hv, &th) == 0) {
		LookupCount++;
		continue;
	    }

	    if (DumpHashOnly) {
		printf("%08x.%08x\n", h->hv.h1, h->hv.h2);
		continue;
	    }
	    printf("DUMP %08x.%08x.%04x gm=%d ex=%-2d",
		h->hv.h1,
		h->hv.h2,
		(int)h->iter,
		(int)h->gmt,
		(int)h->exp
	    );
	    printf(" boff=%-7d bsize=%-6d", (int)h->boffset, (int)h->bsize);
	    if (VerboseOpt) {
		char buf[1024];
		ArticleFileName(buf, sizeof(buf), h, ARTFILE_FILE);
		printf(" file=\"%s\"", buf);
	    }
	    printf(" flags=%s",
		((h->exp & EXPF_HEADONLY) ? "H" : "")
	    );
	    if (NextOpt)
		printf(" next=%llu", h->next);
	    printf("\n");
	    DumpedCount++;
	    if (LineModeOpt)
		fflush(stdout);
	}
    }
    if (n < 0) {
	fprintf(stderr, "Error reading file: %s\n", strerror(errno));
	readError = 1;
    }

    /*
     * -f waits at the end of the file for more entries; a read error
     * ends it like the plain dump (no end mark, exit status 1).
     */
    if (FOpt && !readError) {
	usleep(100000);
	goto top;
    }
    if (!QuietOpt && count > 0)
	fprintf(stderr, "%llu/%llu  (%d%%)    \n", count, totalentries,
			(int)((double)count * 100.0 / (double)totalentries));
    if (!QuietOpt)
	fprintf(stderr, "%llu entries dumped\n", DumpedCount);
    if (VerifyHistory) {
	fprintf(stderr, "%llu entries found\n", LookupCount);
    } else if (!QuietOpt) {
	fprintf(stderr, "%llu expired entries kept\n", ExpireKeepCount);
	fprintf(stderr, "%llu expired entries dropped\n", ExpireDropCount);
	fprintf(stderr, "%llu dropped as beyond max age\n", MaxAgeCount);
	fprintf(stderr, "%llu dropped with gmt=0\n", ZeroGmtCount);
    }
    free(hbuf);
    /*
     * The dump is cut: no end mark, so that it does not look complete,
     * and exit status 1 for the caller that installs what diload made.
     */
    if (readError) {
	fprintf(stderr, "dump incomplete: read error\n");
	exit(1);
    }
    if (!QuietOpt)
	printf(".\n");
}

