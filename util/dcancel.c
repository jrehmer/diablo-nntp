
/*
 * DCANCEL.C	- cancel articles and rewrite spool files.
 *
 * (c)Copyright 2003, Russell Vincent, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 */

#include <dreaderd/defs.h>

void CancelReader(char *msgid);
void AddToSpoolCancel(History *h);
void RewriteFiles(void);
void PrintCancelList(void);

typedef struct HistoryList {
    History h;
    struct HistoryList *nextent;
    struct HistoryList *nextspool;
    struct HistoryList *nextdir;
    struct HistoryList *nextfile;
} HistoryList;

int VerboseOpt = 1;
int ForReal = 1;
int HistoryCancel = 0;
int ReaderCancel = 0;
int SpoolCancel = 0;
HistoryList *CancelList = NULL;
int CancelCount = 0;
int HistoryFailed = 0;	/* a history update failed: exit 1 */
int SpoolFailed = 0;	/* a spool operation failed: exit 1 */
int SpoolRefused = 0;	/* a retained article would move: exit 2 unless an error wins */
int RewriteCount = 0;
int RemoveCount = 0;
int ReaderCount = 0;
int UnExpire = 0;
KPDB *KDBActive;

void
Usage(void)
{
	printf("This program performs a cancel on a set of msgid's\n");
	printf("dcancel {-a|-h|-s|-r} [-n] [-v]\n");
	printf("dcancel -h -u [-n] [-v]\n");
	printf("\t-a\tstandard cancel (history and spool)\n");
	printf("\t-h\tcancel articles in feeder history\n");
	printf("\t-s\tcancel articles in feeder spool - not recommended\n");
	printf("\t-r\tcancel articles in reader header index (group:number)\n");
	printf("\t-u\tuncancel history entries (with -h only)\n");
	printf("\t-v\tbe more verbose\n");
	printf("\t-C file\tspecify diablo.config to use\n");
	printf("\t-d[n]\tset debug [with optional level]\n");
	printf("\t-V\tprint version and exit\n");
	printf("\n");
	printf("By default, the list of msgid's is read from stdin\n");
	exit(0);
}


int
main(int ac, char **av)
{
    int n;
    char buf[32768];
    char *msgid;
    FILE *inputFile = NULL;
    History h;

    DebugOpt = 1;
    LoadDiabloConfig(ac, av);

    for (n = 1; n < ac; ++n) {
	char *ptr = av[n];

	if (*ptr == '-') {
	    ptr += 2;
	    switch(ptr[-1]) {
	    case 'a':
		HistoryCancel = 1;
		SpoolCancel = 1;
		break;
	    case 'h':
		HistoryCancel = 1;
		break;
	    case 'n':
		ForReal = 0;
		break;
	    case 'r':
		ReaderCancel = 1;
		break;
	    case 's':
		SpoolCancel = 1;
		break;
	    case 'u':
		UnExpire = 1;
		break;
	    case 'v':
		VerboseOpt = (*ptr) ? strtol(ptr, NULL, 0) : 1;
		break;
	    case 'C':		/* parsed by LoadDiabloConfig */
		if (*ptr == 0)
		    ++n;
		break;
	    case 'd':
		VerboseOpt++;
		if (isdigit((int)(unsigned char)*ptr)) {
		    DebugOpt = strtol(ptr, NULL, 0);
		} else {
		    --ptr;
		    while (*ptr == 'd') {
			++DebugOpt;
			++ptr;
		    }
		}
		break;
	    case 'V':
		PrintVersion();
		break;
	    default:
		fprintf(stderr, "Illegal option: %s\n", ptr - 2);
		exit(1);
	    }
	} else {
	    fprintf(stderr, "Illegal argument: %s\n", ptr);
	    exit(1);
	}
    }

    /*
     * this isn't an error, but a request to list 
     * valid arguments, then exit.
     */

    if (UnExpire && (SpoolCancel || ReaderCancel)) {
	fprintf(stderr, "-u cannot be combined with -a, -s or -r; use -h -u for history only\n");
	exit(1);
    }
    if (ac == 1)
	Usage();
    if (!HistoryCancel && !ReaderCancel && !SpoolCancel)
	Usage();
    if (HistoryCancel || SpoolCancel) {
	HistoryOpen(NULL, 0);
	LoadSpoolCtl(0, 1);
    }

    if (inputFile == NULL)
	inputFile = stdin;
    while (fgets(buf, sizeof(buf), inputFile) != NULL) {
	msgid = buf;
	while (isspace((unsigned char)*msgid))
	    msgid++;
	strtok(msgid, " \t\n");
	if (HistoryCancel && !ForReal) {
	    /* -n: report only, leave history alone */
	    if (HistoryLookup(msgid, &h) == 0) {
		CancelCount++;
		printf("Would %scancel history entry for: %s\n",
					UnExpire ? "un" : "", msgid);
		if (SpoolCancel)
		    AddToSpoolCancel(&h);
	    } else {
		printf("No history entry for: %s\n", msgid);
	    }
	} else if (HistoryCancel) {
	    int r = HistoryExpire(msgid, &h, UnExpire);

	    if (r < 0) {
		fprintf(stderr, "Unable to update the history entry for %s: %s\n",
						msgid, strerror(errno));
		HistoryFailed = 1;
	    } else if (r == 2) {
		printf("History replaced meanwhile, no entry left for: %s\n",
								msgid);
	    } else if (r > 0) {
		if (h.iter == (uint16)-1) {
		    fprintf(stderr, "Already removed %s\n", msgid);
		    continue;
		}
		CancelCount++;
		if (VerboseOpt)
		    printf("%sCancelled history entry for: %s\n",
					UnExpire ? "Un" : "", msgid);
		if (SpoolCancel)
		    AddToSpoolCancel(&h);
	    } else {
		printf("No history entry for: %s\n", msgid);
	    }
	} else if (SpoolCancel) {
	    if (HistoryLookup(msgid, &h) == 0)
		AddToSpoolCancel(&h);

	}
	if (ReaderCancel)
	    CancelReader(msgid);
    }
    PrintCancelList();
    if (SpoolCancel && ForReal)
	RewriteFiles();
    if (VerboseOpt)
	printf("Rewrote %d spool files with %d articles removed\n",
						RewriteCount, RemoveCount);
    if (HistoryFailed || SpoolFailed)
	exit(1);
    exit(SpoolRefused ? 2 : 0);
}

/*
 * Create a linked list of spool objects, directories and filenames
 * so that we can work on all entries in one file at a time
 */
void
AddToSpoolCancel(History *h)
{
    HistoryList *hl;
    HistoryList *thl;
    int spool = H_SPOOL(h->exp);
    int dir = h->gmt;
    int f = h->iter;

    hl = (HistoryList *)malloc(sizeof(HistoryList));
    if (hl == NULL) {
	fprintf(stderr, "malloc error: %s\n", strerror(errno));
	exit(1);
    }
    bzero(hl, sizeof(HistoryList));
    hl->h = *h;
    if (CancelList == NULL) {
	CancelList = hl;
	return;
    }
    thl = CancelList;
    while (thl->nextspool != NULL && H_SPOOL(thl->h.exp) != spool)
	thl = thl->nextspool;
    if (H_SPOOL(thl->h.exp) != spool) {
	thl->nextspool = hl;
	return;
    }
    while (thl->nextdir != NULL && thl->h.gmt != dir)
	thl = thl->nextdir;
    if (thl->h.gmt != dir) {
	thl->nextdir = hl;
	return;
    }
    while (thl->nextfile != NULL && thl->h.iter != f)
	thl = thl->nextfile;
    if (thl->h.iter != f) {
	thl->nextfile = hl;
	return;
    }
    while (thl->nextent != NULL)
	thl = thl->nextent;
    thl->nextent = hl;
}

void
PrintCancelList(void)
{
    HistoryList *hl_sp;
    HistoryList *hl_dir;
    HistoryList *hl_file;
    HistoryList *hl;

    for (hl_sp = CancelList; hl_sp != NULL; hl_sp = hl_sp->nextspool) {
	printf("SPOOL: %d\n", H_SPOOL(hl_sp->h.exp));
	for (hl_dir = hl_sp; hl_dir != NULL; hl_dir = hl_dir->nextdir) {
	    printf(" DIR: D.%08x\n", hl_dir->h.gmt);
	    hl_file = hl_dir;
	    while (hl_file != NULL) {
		printf("   FILE: B.%04x\n", hl_file->h.iter);
		hl = hl_file;
		while (hl != NULL) {
		    PrintHistory(&hl->h);
		    hl = hl->nextent;
		}
		hl_file = hl_file->nextfile;
	    }
	}
    }
}

/*
 * Undo GetOverInfo(): unmap the index, drop the shared lock, close it and
 * free the memory.  dcancel -r opens the group of each input line anew, so
 * without this every line kept a descriptor and a mapping.
 */
static void
dcancelFreeOverInfo(OverInfo *ov)
{
    if (ov->ov_Head != NULL)
	xunmap((void *)ov->ov_Head, ov->ov_Size);
    if (ov->ov_OFd >= 0) {
	hflock(ov->ov_OFd, 4, XLOCK_UN);
	close(ov->ov_OFd);
    }
    zfreeStr(&SysMemPool, &ov->ov_Group);
    zfree(&SysMemPool, ov, sizeof(OverInfo));
}

void
CancelReader(char *grpinfo)
{
	OverInfo *ov;
	char *group;
	artno_t artno;

	group = strchr(grpinfo, ':');
	if (group == NULL) {
		printf("Missing article number in %s\n", grpinfo);
		return;
	}
	*group++ = '\0';
	artno = atoll(group);
	group = grpinfo;
	if (!ForReal) {
	    printf("Would cancel %lld in %s\n", (long long)artno, group);
	    return;
	}
	ov = GetOverInfo(group);
	if (CancelOverArt(ov, artno)) {
		printf("%lld in %s cancelled\n", artno, group);
	} else {
		printf("Unable to cancel %lld in %s\n", artno, group);
	}
	if (ov != NULL)
		dcancelFreeOverInfo(ov);
}

/*
 * Return the Message-ID of the article in buf (a static buffer), or NULL.
 * buf holds size bytes: the spool header (headLen bytes), then the
 * article, whose header block is the hdrLen bytes after the spool header.
 * The header block is scanned from its first byte to its last, and never
 * past size bytes (a damaged spool header may claim more).  A header line
 * starts at the start of the block or after a newline.
 */
char *
getMsgId(const char *buf, int size, int headLen, uint32 hdrLen)
{
    static char msgid[MAXMSGIDLEN + 1];
    const char *p;
    const char *q;
    const char *end;
    int n;

    bzero(msgid, sizeof(msgid));
    if (headLen < 0 || headLen > size) {
	fprintf(stderr, "Cannot find Message-ID header!\n");
	return(NULL);
    }
    p = buf + headLen;
    end = (hdrLen < (uint32)(size - headLen)) ? p + hdrLen : buf + size;
    for (;;) {
	if (end - p < 11) {
	    fprintf(stderr, "Cannot find Message-ID header!\n");
	    return(NULL);
	}
	if (strncasecmp(p, "Message-ID:", 11) == 0)
	    break;
	if ((q = memchr(p, '\n', end - p)) == NULL) {
	    fprintf(stderr, "Cannot find Message-ID header!\n");
	    return(NULL);
	}
	p = q + 1;
    }
    p += 11;
    while (p < end && isspace((unsigned char)*p))
	p++;
    if (p == end || *p != '<') {
	fprintf(stderr, "Invalid Message-ID header!\n");
	return(NULL);
    }
    if ((q = memchr(p, '>', end - p)) == NULL) {
	fprintf(stderr, "Invalid Message-ID header!\n");
	return(NULL);
    }
    n = q - p + 1;
    if (n >= sizeof(msgid))
	n = sizeof(msgid) - 1;
    strncpy(msgid, p, n);
    return(msgid);
}

/*
 * Map an uncompressed article into memory (size bytes at offset, its
 * spool header included).
 *
 * Returns:
 *	pointer	Success
 *	NULL	Failure
 */
char *
MapArticle(int fd, char *fname, off_t offset, uint32 size, int *artSize, FILE *logFo)
{
    static char *mmapBase = NULL;
    static off_t mmapLen = 0;

    if (mmapBase != NULL)
	xunmap(mmapBase, mmapLen);
    mmapBase = NULL;

    *artSize = 0;
    mmapLen = size;
    mmapBase = xmap(NULL, mmapLen, PROT_READ, MAP_SHARED, fd, offset);
    if (mmapBase == NULL) {
	fprintf(logFo, "Unable to map file %s: %s (%lld,%u)\n",
				fname, strerror(errno),
				(long long)offset, size);
	return(NULL);
    }
    *artSize = size;
    return(mmapBase);
}

/*
 * Uncompress the article whose spool header *ah is at offset into a
 * buffer laid out like a mapped one: the spool header, then the article.
 * SpoolGunzip() reads with pread(), so fd's offset is left alone.
 *
 * Returns:
 *	pointer	Success
 *	NULL	Failure (bad data)
 */
char *
InflateArticle(int fd, char *fname, off_t offset, const SpoolArtHdr *ah, int *artSize)
{
    static char *base = NULL;
    static size_t baseLen = 0;
    size_t need;

    *artSize = 0;
    if (ah->HeadLen < 8 || ah->HeadLen > sizeof(SpoolArtHdr) ||
						ah->ArtLen > (1U << 30)) {
	fprintf(stderr, "Invalid compressed article header at %lld in %s\n",
						(long long)offset, fname);
	return(NULL);
    }
    need = (size_t)ah->HeadLen + ah->ArtLen + 1;
    if (need > baseLen) {
	char *nb = realloc(base, need);

	if (nb == NULL) {
	    fprintf(stderr, "Unable to malloc %lu bytes for article (%s)\n",
					(unsigned long)need, strerror(errno));
	    return(NULL);
	}
	base = nb;
	baseLen = need;
    }
    bcopy(ah, base, ah->HeadLen);
    if (SpoolGunzip(fd, offset + ah->HeadLen, base + ah->HeadLen, ah->ArtLen) < 0) {
	fprintf(stderr, "Unable to uncompress the article at %lld in %s\n",
						(long long)offset, fname);
	return(NULL);
    }
    base[ah->HeadLen + ah->ArtLen] = 0;
    *artSize = ah->HeadLen + ah->ArtLen;
    return(base);
}

/*
 * Store the history entries queued by rewriteFile() if the rewritten spool
 * file was installed. Otherwise drop them, so that the history keeps the
 * offsets of the old spool file. Frees the queue.
 */
static void
HistoryStoreQueue(HistoryList *pl, int installed)
{
    HistoryList *next;

    for (; pl != NULL; pl = next) {
	next = pl->nextent;
	if (installed && HistoryStore(&pl->h) < 0) {
	    fprintf(stderr, "Unable to store the history entry %08x.%08x: %s\n",
		pl->h.hv.h1, pl->h.hv.h2, strerror(errno));
	    HistoryFailed = 1;
	}
	free(pl);
    }
}

void
rewriteFile(HistoryList *hl_file)
{
    int oldf;
    int newf = -1;
    static char *artBuf = NULL;
    int n;
    int eof = 0;
    char opath[PATH_MAX];
    char npath[PATH_MAX];
    SpoolArtHdr artHdr;
    off_t filepos;
    size_t dirlen;
    HistoryList *hl;
    History h;
    int copyArt;
    char *msgid;
    int artSize;
    int compressed;
    off_t recLen;
    off_t newpos;
    int removed = 0;
    int refused = 0;		/* this file only */
    hash_t hv;
    HistoryList *pend = NULL;	/* history entries to store after the rename */
    HistoryList *pl;
    
    /*
     * Get the article filename and open it
     */
    ArticleFileName(opath, sizeof(opath), &hl_file->h, ARTFILE_FILE_REL);

    printf("Rewriting: %s\n", opath);

    if ((oldf = open(opath, O_RDONLY)) == -1) {
	if (errno == ENOENT) {
	    /*
	     * No such file (dexpire removes whole spool directories and
	     * leaves the history entries): its articles are already gone,
	     * nothing to rewrite, not a failure.
	     */
	    printf("Already removed: %s\n", opath);
	    return;
	}
	fprintf(stderr, "Cannot open %s : %s\n", opath, strerror(errno));
	SpoolFailed = 1;
	return;
    }

    /*
     * Keep the copy out of the feeder's B.<iter> names, even between
     * close() and rename().  The dot at offset 8 lets dexpire remove
     * a leftover when it expires the directory.
     */
    ArticleFileName(npath, sizeof(npath), &hl_file->h, ARTFILE_DIR_REL);
    dirlen = strlen(npath);
    for (n = 0; n <= 200; ++n) {
	int len = snprintf(npath + dirlen, sizeof(npath) - dirlen,
				"/.dcancel.%ld.%d", (long)getpid(), n);

	if (len < 0 || (size_t)len >= sizeof(npath) - dirlen) {
	    errno = ENAMETOOLONG;
	    break;
	}
	newf = open(npath, O_RDWR|O_CREAT|O_EXCL, 0644);
	if (newf >= 0 || errno != EEXIST)
	    break;
    }
    if (newf < 0) {
	fprintf(stderr, "Cannot create new spool file %s : %s\n",
						npath, strerror(errno));
	close(oldf);
	SpoolFailed = 1;
	return;
    }

    /*
     * Copy all the articles except the ones at the specified locations
     */
    filepos = 0;
    while (!eof) {
	lseek(oldf, filepos, SEEK_SET);
	/*
	 * Read the article's spool header
	 */
	n = read(oldf, &artHdr, sizeof(artHdr));
	if (n == 0) {
	    eof = 1;
	    break;
	}
	if (n != sizeof(artHdr)) {
	    fprintf(stderr, "Error reading article header at %lld in %s\n",
						(long long)filepos, opath);
	    break;
	}
	if (artHdr.Magic1 != STORE_MAGIC1 || artHdr.Magic2 != STORE_MAGIC2) {
	    fprintf(stderr, "Invalid article header at %lld (%x.%x)in %s\n",
					(long long)filepos,
					artHdr.Magic1, artHdr.Magic2, opath);
	    break;
	}

	/*
	 * An article on a compressed spool object is one gzip member after
	 * its header (see diablo's store): StoreLen counts the header and the
	 * member, and the terminator follows.  For an uncompressed article
	 * StoreLen includes the terminator.  The flag is per article, so a
	 * spool object whose compresslvl was changed is read either way.
	 */
	compressed = (artHdr.StoreType & STORETYPE_GZIP) != 0;
	recLen = (off_t)artHdr.StoreLen + (compressed ? 1 : 0);

	/*
	 * Get the article into memory (including the artHdr): mapped, or
	 * uncompressed into a buffer, which only serves to find its
	 * Message-ID; a kept compressed article is copied as it is.
	 */
	if (compressed)
	    artBuf = InflateArticle(oldf, opath, filepos, &artHdr, &artSize);
	else
	    artBuf = MapArticle(oldf, opath, filepos, artHdr.StoreLen,
							&artSize, stderr);
	if (artBuf == NULL)
	    break;

	/*
	 * Extract the Message-ID from the article headers (artBuf starts
	 * with the spool header)
	 */
	msgid = getMsgId(artBuf, artSize, artHdr.HeadLen, artHdr.ArtHdrLen);
	if (msgid == NULL)
	    break;
	hv = msgidhash(msgid);

	/* Select the requested articles in this spool file. */
	copyArt = 1;
	for (hl = hl_file; hl != NULL; hl = hl->nextent) {
	    if (hl->h.hv.h1 == hv.h1 && hl->h.hv.h2 == hv.h2)
		copyArt = 0;
	}
	if (copyArt) {
	    /*
	     * Feed queues still refer to this offset.  Leave history
	     * alone: the entry may be gone or refer to a newer copy.
	     */
	    newpos = lseek(newf, 0, SEEK_CUR);
	    if (newpos < 0) {
		fprintf(stderr, "Cannot seek in %s : %s\n",
						npath, strerror(errno));
		break;
	    }
	    if (newpos != filepos) {
		fprintf(stderr, "Refusing to rewrite %s: retained article at %lld would move to %lld; spool file unchanged\n",
		    opath, (long long)filepos, (long long)newpos);
		refused = 1;
		break;
	    }
	    printf("Copying article at offset %lld to offset %lld\n",
					(long long)filepos, (long long)newpos);
	    if (compressed) {
		/* the stored record as it is: header, member, terminator */
		static char *recBuf = NULL;
		static size_t recBufLen = 0;

		if ((size_t)recLen > recBufLen) {
		    char *nb = realloc(recBuf, (size_t)recLen);

		    if (nb == NULL) {
			fprintf(stderr, "Unable to malloc %lld bytes for article (%s)\n",
					(long long)recLen, strerror(errno));
			break;
		    }
		    recBuf = nb;
		    recBufLen = (size_t)recLen;
		}
		if (pread(oldf, recBuf, (size_t)recLen, filepos) != recLen) {
		    fprintf(stderr, "Error reading article in %s (%s)\n",
							opath, strerror(errno));
		    break;
		}
		if (write(newf, recBuf, (size_t)recLen) != recLen) {
		    fprintf(stderr, "Error writing article in %s (%s)\n",
							npath, strerror(errno));
		    break;
		}
	    } else {
    	        if (write(newf, artBuf, artSize) != artSize) {
		    fprintf(stderr, "Error writing article in %s (%s)\n",
							npath, strerror(errno));
		    break;
		}
	    }
	    filepos += recLen;
	} else {
	    if (HistoryLookup(msgid, &h) != 0) {
		fprintf(stderr, "Cannot find %s in history - leaving %s unchanged\n",
							msgid, opath);
		break;
	    }
	    printf("Skipped article at offset %lld in old, currently at %d in new\n",
					(long long)filepos, h.boffset);
	    filepos += recLen;
	    lseek(oldf, filepos, SEEK_SET);
	    h.iter = (uint16)-1;
	    h.boffset = 0;
	    h.bsize = 0;
	    h.gmt = 0;
	    h.exp |= EXPF_EXPIRED;
	    removed++;

	    /* Store the cancellation only after installation, also for -s. */
	    pl = (HistoryList *)malloc(sizeof(HistoryList));
	    if (pl == NULL) {
		fprintf(stderr, "malloc error: %s\n", strerror(errno));
		break;
	    }
	    bzero(pl, sizeof(HistoryList));
	    pl->h = h;
	    pl->nextent = pend;
	    pend = pl;
	}
    }
    close(oldf);
    if (close(newf) < 0) {
	/*
	 * A failed close can mean that the copy is incomplete (EIO, a
	 * deferred NFS write error): handle it like a failed copy below.
	 */
	fprintf(stderr, "Cannot write %s : %s\n", npath, strerror(errno));
	eof = 0;
	SpoolFailed = 1;
    }
    if (eof == 1) {
	if (ForReal) {
	    struct stat sb;
	    if (stat(npath, &sb) == 0 && sb.st_size == 0) {
		/* every article was cancelled: the old file goes */
		if (remove(npath) < 0) {
		    fprintf(stderr, "Cannot remove %s : %s\n", npath, strerror(errno));
		    HistoryStoreQueue(pend, 0);
		    SpoolFailed = 1;
		} else if (remove(opath) == 0) {
		    RewriteCount++;
		    RemoveCount += removed;
		    HistoryStoreQueue(pend, 1);
		} else {
		    fprintf(stderr, "Cannot remove %s : %s\n",
				opath, strerror(errno));
		    HistoryStoreQueue(pend, 0);
		    SpoolFailed = 1;
		}
	    } else if (rename(npath, opath) == 0) {
		RewriteCount++;
		RemoveCount += removed;
		HistoryStoreQueue(pend, 1);
	    } else {
		fprintf(stderr, "Cannot rename %s to %s : %s\n",
				npath, opath, strerror(errno));
		if (remove(npath) < 0 && errno != ENOENT)
		    fprintf(stderr, "Cannot remove %s : %s\n", npath, strerror(errno));
		HistoryStoreQueue(pend, 0);
		SpoolFailed = 1;
	    }
	}
    } else {
	/* On refusal or error the original file and offsets stay in place. */
	if (ForReal && remove(npath) < 0) {
	    fprintf(stderr, "Cannot remove %s : %s\n", npath, strerror(errno));
	    SpoolFailed = 1;
	}
	HistoryStoreQueue(pend, 0);
	if (refused)
	    SpoolRefused = 1;
	else
	    SpoolFailed = 1;
    }
}

void
RewriteFiles(void)
{
    HistoryList *hl_spool;
    HistoryList *hl_dir;
    HistoryList *hl_file;
    HistoryList *hl;

    if (chdir(PatExpand(SpoolHomePat)) == -1) {
	fprintf(stderr, "Unable to chdir(%s): %s\n",
				PatExpand(SpoolHomePat), strerror(errno));
	exit(1);
    }
    if (VerboseOpt)
	printf("Rewriting spool file(s) for cancelled articles\n");

    hl_spool = CancelList;
    while (hl_spool != NULL) {
	printf("SPOOL: %d\n", H_SPOOL(hl_spool->h.exp));
	hl_dir = hl_spool;
	while (hl_dir != NULL) {
	    printf(" DIR: D.%08x\n", hl_spool->h.gmt);
	    hl_file = hl_dir;
	    while (hl_file != NULL) {
		printf("   FILE: B.%04x\n", hl_spool->h.iter);
		hl = hl_file;
		while (hl != NULL) {
		    PrintHistory(&hl->h);
		    hl = hl->nextent;
		}
		rewriteFile(hl_file);
		hl_file = hl_file->nextfile;
	    }
	    hl_dir = hl_dir->nextdir;
	}
	hl_spool = hl_spool->nextspool;
    }
}

OverInfo *
GetOverInfo(const char *group)
{
    OverInfo *ov = NULL;

    if (ov == NULL) {
	struct stat st;
	char path[PATH_MAX];
	int iter = 0;
	artno_t endNo = 0;

	bzero(&st, sizeof(st));

	ov = zalloc(&SysMemPool, sizeof(OverInfo));
	ov->ov_Group = zallocStr(&SysMemPool, group);
	ov->ov_OFd = -1;

	{
	    const char *rec;
	    int recLen;
	    /* once per run, not per input line */
	    if (KDBActive == NULL &&
		(KDBActive = KPDBOpen(PatDbExpand(ReaderDActivePat), O_RDWR)) == NULL) {
		fprintf(stderr, "Unable to open active file (%s)\n", strerror(errno));
		exit(1);
	    }
	    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK, &recLen)) == NULL) {
		dcancelFreeOverInfo(ov);
		return(NULL);
	    }
	    iter = strtol(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
	    endNo = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
	    KPDBUnlock(KDBActive, rec);
	}

again:
	{
	    const char *gfname = GFName(group, GRPFTYPE_OVER, 0, 1, iter,
						&DOpts.ReaderGroupHashMethod);

	ov->ov_OFd = -1;
	if (snprintf(path, sizeof(path), "%s/%s", PatExpand(GroupHomePat),
				gfname) >= (int)sizeof(path)) {
	    errno = ENAMETOOLONG;
	    logit(LOG_ERR, "Overview path too long for group %s", group);
	} else if (MakeGroupDirectory(path) == -1)
		logit(LOG_ERR, "Error on overview dir open/create: %s (%s)",
						path, strerror(errno));
	    else
		ov->ov_OFd = xopen(O_RDWR|O_CREAT, 0644, "%s", path);
	}
	if (ov->ov_OFd < 0) {
	    logit(LOG_ERR, "Error on overview open/create for group %s: %s (%s)",
						group, path, strerror(errno));
	    dcancelFreeOverInfo(ov);
	    ov = NULL;
	} else {
	    OverHead oh;
	    int r;

	    /*
	     * Leave a shared lock on the over.* file so expireover knows when
	     * it is OK to resize the file.  If the file was renamed-over,
	     * we have to re-open it.
	     */

	    if (hflock(ov->ov_OFd, 4, XLOCK_SH) < 0) {
		int error = errno;

		logit(LOG_ERR, "Error on overview lock for group %s: %s (%s)",
						group, path, strerror(error));
		fprintf(stderr, "%s: overview lock failed: %s\n",
						group, strerror(error));
		dcancelFreeOverInfo(ov);
		return(NULL);
	    }

	    if (fstat(ov->ov_OFd, &st) < 0 || st.st_nlink == 0) {
		hflock(ov->ov_OFd, 4, XLOCK_UN);
		close(ov->ov_OFd);
		ov->ov_OFd = -1;
		goto again;
	    }

	    /*
	     * check if new overview file or illegal overview file and size 
	     * accordingly
	     */
	    r = (read(ov->ov_OFd, &oh, sizeof(oh)) != sizeof(oh));
	    if (r == 0 && oh.oh_ByteOrder != OH_BYTEORDER) {
		logit(LOG_CRIT, "Incorrect overview byte order for %s (%s)",
								group, path);
		r = -1;
	    }
	    if (r == 0 && oh.oh_Version > OH_VERSION) {
		logit(LOG_CRIT, "Incorrect overview version for %s (%s)",
								group, path);
		r = -1;
	    }
	    if (r == 0 &&
		(off_t)st.st_size - (off_t)oh.oh_HeadSize < (off_t)sizeof(OverArt)) {
		/* header present but no room for even one OverArt: treat as a
		 * new/empty file so it is re-initialised, instead of computing
		 * ov_MaxArts 0 and taking a modulo by zero. */
		r = -1;
	    }
	    if (r != 0) {
		if (hflock(ov->ov_OFd, 0, XLOCK_EX) < 0) {
		    int error = errno;

		    logit(LOG_ERR, "Error on overview lock for group %s: %s (%s)",
						group, path, strerror(error));
		    fprintf(stderr, "%s: overview lock failed: %s\n",
						group, strerror(error));
		    dcancelFreeOverInfo(ov);
		    return(NULL);
		}
		/*
		 * we have to test again after we got the lock in case
		 * another process had a lock and adjusted the file.  Use the
		 * size as it is now, not the stale fstat from before the lock.
		 */
		if (fstat(ov->ov_OFd, &st) < 0)
		    st.st_size = 0;
		lseek(ov->ov_OFd, 0L, 0);
		if (read(ov->ov_OFd, &oh, sizeof(oh)) != sizeof(oh) ||
		    oh.oh_ByteOrder != OH_BYTEORDER ||
		    (off_t)st.st_size - (off_t)oh.oh_HeadSize < (off_t)sizeof(OverArt)
		) {
		    OverExpire save;

		    GetOverExpire(group, &save);

		    /*
		     * If 'aInitArts' option not given in expireCtl
		     */

		    if (save.oe_InitArts <= 0)
			save.oe_InitArts = DEFARTSINGROUP;

		    st.st_size = sizeof(oh) + sizeof(OverArt) * save.oe_InitArts;
		    if (ftruncate(ov->ov_OFd, 0) < 0 ||
			ftruncate(ov->ov_OFd, st.st_size) < 0)
			fprintf(stderr, "%s: overview truncate failed: %s\n",
						group, strerror(errno));
		    fsync(ov->ov_OFd);
		    lseek(ov->ov_OFd, 0L, 0);
		    bzero(&oh, sizeof(oh));
		    oh.oh_Version = OH_VERSION;
		    oh.oh_ByteOrder = OH_BYTEORDER;
		    oh.oh_HeadSize = sizeof(oh);
		    oh.oh_MaxArts = save.oe_InitArts;
		    strncpy(oh.oh_Gname, group, sizeof(oh.oh_Gname) - 1);
		    oh.oh_DataEntries = save.oe_DataSize;
		    if (WriteAll(ov->ov_OFd, &oh, sizeof(oh)) < 0)
			fprintf(stderr, "%s: overview header write failed: %s\n",
						group, strerror(errno));
		    fsync(ov->ov_OFd);
		}
		hflock(ov->ov_OFd, 0, XLOCK_UN);
	    }
	    if (oh.oh_Version < 3)
		oh.oh_DataEntries = OD_HARTS;
	    if (oh.oh_Version > 1 && strcmp(oh.oh_Gname, group) != 0) {
		hflock(ov->ov_OFd, 4, XLOCK_UN);
		close(ov->ov_OFd);
		ov->ov_OFd = -1;
		iter++;
		goto again;
	    }
	    if (iter > 0) {
		char tsBuf[64];
		sprintf(tsBuf,"%06d", iter);
		KPDBWrite(KDBActive, group, "ITER", tsBuf, 0);   
	    }
	    ov->ov_Iter = iter;
	    ov->ov_endNo = endNo;
	    ov->ov_Size = st.st_size;
	    ov->ov_MaxArts = (st.st_size - oh.oh_HeadSize) / sizeof(OverArt);
	    ov->ov_DataEntryMask = oh.oh_DataEntries - 1;
	    ov->ov_Head = xmap(NULL, ov->ov_Size, PROT_READ, MAP_SHARED, ov->ov_OFd, 0);
	    if (ov->ov_Head == NULL) {
		logit(LOG_ERR, "Error on overview mmap for group %s (%s)",
						group, strerror(errno));
		dcancelFreeOverInfo(ov);
		ov = NULL;
	    }
	}
    }
    if (ov)
	++ov->ov_Refs;
    return(ov);
}

const OverArt *
GetOverArt(OverInfo *ov, artno_t artno, off_t *ppos)
{
    const OverArt *oa;
    off_t ovpos = ov->ov_Head->oh_HeadSize + 
	    ((artno & 0x7FFFFFFFFFFFFFFFLL) % ov->ov_MaxArts) * sizeof(OverArt);

    /*
     * memory map the overview data.  Check overview record to
     * see if we actually have the requested information.
     */

    oa = (const OverArt *)((const char *)ov->ov_Head + ovpos);

    if (ppos)
	*ppos = ovpos;

    if (DebugOpt > 2)
	printf("OA %08lx %d,%lld %s\n", (long)oa, oa->oa_ArtNo, artno, OA_ARTNOEQ(artno, oa->oa_ArtNo) ? "(match)" : "(MISMATCH)");
    return(oa);
}

/*
 * CancelOverMsgId() - cancel overview by message-id given article number.
 */

int 
CancelOverArt(OverInfo *ov, artno_t artNo)
{
    int r = 0;

    if (ov != NULL) { 
	off_t ovpos = 0;
	const OverArt *oa;

	if (hflock(ov->ov_OFd, 0, XLOCK_EX) < 0) {
	    fprintf(stderr, "%s: overview lock failed: %s\n",
					ov->ov_Group, strerror(errno));
	    return(0);
	}
	oa = GetOverArt(ov, artNo, &ovpos);
	if (OA_ARTNOEQ(artNo, oa->oa_ArtNo)) {
	    OverArt copy = *oa;

	    copy.oa_ArtNo = -1;		/* CANCELED! */
	    lseek(ov->ov_OFd, ovpos, 0);
	    if (WriteAll(ov->ov_OFd, &copy, sizeof(copy)) == 0)
		r = 1;
	}
	hflock(ov->ov_OFd, 0, XLOCK_UN);
    }
    return(r);
}

