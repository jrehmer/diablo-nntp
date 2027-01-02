
/*
 * DREADOVER group:article
 *
 *	Read the overview record related to an article in a specific group.
 *	This command is typically used for debugging purposes only.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include <dreaderd/defs.h>
#include <limits.h>

char * allocTmpCopy(const char *buf, int bufLen);
int GroupIter(const char *group);
int OtherGroup(const OverHead *oh, const char *group);
void ShowHeader(char *path);
void DReadOver(char *data);
void Usage(void);
void OverDump(char *doGroup);

int ForceOpt = 0;
int ViewData = 0;
int DumpHeader = 0;
int ExitCode = 0;	/* 1 after a damaged or unreadable file or record */

char *
allocTmpCopy(const char *buf, int bufLen)
{
    static char *SaveAry[8];
    static int SaveCnt;
    char **pptr;

    SaveCnt = (SaveCnt + 1) % arysize(SaveAry);
    pptr = &SaveAry[SaveCnt];
    if (*pptr)
        free(*pptr);
    *pptr = malloc(bufLen + 1);
    memcpy(*pptr, buf, bufLen);
    (*pptr)[bufLen] = 0;
    return(*pptr);
}

/*
 * GroupIter() - the iteration in the names of group's over and data files:
 * the ITER field of its record in the reader active file, as dreaderd and
 * dgrpctl read it (D-371).  0 for a group with no ITER field or not in the
 * active file, as before.
 */
int
GroupIter(const char *group)
{
    static KPDB *KDBActive;
    static int Opened;
    const char *rec;
    int recLen;

    if (!Opened) {
	Opened = 1;
	KDBActive = KPDBOpen(PatDbExpand(ReaderDActivePat), O_RDWR);
    }
    if (KDBActive == NULL ||
	(rec = KPDBReadRecord(KDBActive, group, 0, &recLen)) == NULL)
	return(0);
    return(strtol(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10));
}

/*
 * OtherGroup() - 1 if the over file header oh names a group other than
 * group (version 2 and later), as dreaderd's OpenOverInfo() decides: the
 * file is that group's, one whose name hash is the same (D-371).
 */
int
OtherGroup(const OverHead *oh, const char *group)
{
    return(oh->oh_Version > 1 &&
	strncmp(oh->oh_Gname, group, sizeof(oh->oh_Gname)) != 0);
}

int
main(int ac, char **av)
{
    int i;
    int Doneone = 0;

    LoadDiabloConfig(ac, av);
    RequireNativeOverview();

    if (ac < 2)
	Usage();

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];

	if (*ptr != '-' || strcmp(ptr, "-") == 0) {
	    if (*ptr != '-') {
		if (DumpHeader) {
	    	    OverDump(ptr);
		} else {
		    DReadOver(ptr);
		}
	    } else {
		char buf[512];
		while (fgets(buf, sizeof(buf), stdin) != NULL)
		    DReadOver(buf);
	    }
	    Doneone = 1;
	    continue;
	}
	ptr += 2;
	switch(ptr[-1]) {
	case 'a':
	    OverDump(NULL);
	    Doneone = 1;
	    break;
	case 'C':
	    /* diablo.config path */
	    if (*ptr == 0)
		++i;
	    break;
	case 'd':
	    break;		/* accepted, without an effect */
	case 'f':
	    ForceOpt = 1;
	    break;
	case 'H':
	    ShowHeader((*ptr) ? ptr : av[++i]);
	    exit(ExitCode);
	    break;
	case 'h':
	    DumpHeader = 1;
	    break;
	case 'V':
	    PrintVersion();
	    break;
	case 'v':
	    ViewData = 1;
	    break;
	default:
	    Usage();
	}
    }
    if (!Doneone)
	Usage();
    return(ExitCode);
}

void
Usage(void)
{
    fprintf(stderr, "Prints out overview info from the overview cache\n");
    fprintf(stderr, "  Usage: dreadover [-f] [-v] [-a] [group:artno[-artnoend]]\n");
    fprintf(stderr, "     -a       : List maxarts for all newsgroups\n");
    fprintf(stderr, "     -f       : Force retrieval if art no mismatch\n");
    fprintf(stderr, "     -h       : Print overview header details\n");
    fprintf(stderr, "     -v       : Also view the overview data\n");
    fprintf(stderr, "     group    : The newsgroup group name\n");
    fprintf(stderr, "     artno    : The starting article number\n");
    fprintf(stderr, "     artnoend : The ending article number\n");
    exit(1);
}

void
ShowHeader(char *path)
{
    int fd;
    OverHead oh;
    struct stat st;
    int maxarts;

	if ((fd = open(path, O_RDONLY)) < 0) {
	    fprintf(stderr, "Cannot open file: %s(%s)\n", path, strerror(errno));
	    ExitCode = 1;
	    return;
	}

	if (read(fd, &oh, sizeof(oh)) != sizeof(oh)) {
	    fprintf(stderr, "(read header fail)\n");
	    close(fd);
	    ExitCode = 1;
	    return;
	}

	if (oh.oh_Version > OH_VERSION) {
	    fprintf(stderr, "(wrong overview header version)\n");
	    close(fd);
	    ExitCode = 1;
	    return;
	}

	if (oh.oh_ByteOrder != OH_BYTEORDER) {
	    fprintf(stderr, "(wrong overview header byte order)\n");
	    close(fd);
	    ExitCode = 1;
	    return;
	}
	if (oh.oh_Version < 3)
	    oh.oh_DataEntries = OD_HARTS;

	fstat(fd, &st);
	maxarts = (st.st_size - oh.oh_HeadSize) / sizeof(OverArt);
	printf("\tmaxarts: %d\n", maxarts);
	printf("\thead version: %d\n", oh.oh_Version);
	printf("\thead gname: %s\n", oh.oh_Gname);
	printf("\tdata entries: %d\n", oh.oh_DataEntries);
	close(fd);
}

void
DReadOver(char *data)
{
    const char *gfname;
    char *ptr, *p;
    artno_t artNo = 0;
    artno_t artNoStart = 0;
    artno_t artNoEnd = 0;
    int fd1;
    int fd2;
    int tries;
    const char *zmode;
    gzFile zfd2;
    OverHead oh;
    struct stat st;
    int maxarts;
    int more;
    int iter;
    int own;
    char path[1024];

    if ((ptr = strrchr(data, ':')) != NULL) {
	*ptr++ = 0;
	artNo = strtoll(ptr, NULL, 10);
	artNoStart = artNo;
	artNoEnd = artNoStart;
	if ((p = strrchr(ptr, '-')) != NULL)
		artNoEnd = strtoll(p + 1, NULL, 10);
    }
    iter = GroupIter(data);

    /*
     * Cycle through the overview entries
     */
    /* no number past artNoEnd is computed: it can be LL_MAX (D-344) */
    for (artNo = artNoStart, more = (artNo <= artNoEnd); more;
		more = (artNo < artNoEnd) ? (++artNo, 1) : 0) {
	off_t pos;
	OverArt oa;

	/* Open the overview info file */

	gfname = GFName(data, GRPFTYPE_OVER, 0, 1, iter, &DOpts.ReaderGroupHashMethod);

	snprintf(path, sizeof(path), "%s/%s", PatExpand(GroupHomePat), gfname);
	printf("GROUPINFO:%s:%lld\t%s", data, artNo, gfname);

	if ((fd1 = open(path, O_RDONLY)) < 0) {
	    if (errno != ENOENT)	/* no article came yet */
		ExitCode = 1;
	    fprintf(stderr, "\t(array open fail)\n");
	    return;
	}

	if (read(fd1, &oh, sizeof(oh)) != sizeof(oh)) {
	    fprintf(stderr, "\t(read overview header fail)\n");
	    ExitCode = 1;
	    close(fd1);
	    return;
	}

	if (oh.oh_Version > OH_VERSION) {
		fprintf(stderr, "\t(wrong overview header version)\n");
		ExitCode = 1;
		close(fd1);
		return;
	}
	if (oh.oh_ByteOrder != OH_BYTEORDER) {
		fprintf(stderr, "\t(wrong overview byte order)\n");
		ExitCode = 1;
		close(fd1);
		return;
	}
	if (OtherGroup(&oh, data)) {
		fprintf(stderr, "\t(over file %s belongs to group %.*s, not %s)\n",
			path, (int)sizeof(oh.oh_Gname), oh.oh_Gname, data);
		close(fd1);
		return;
	}
	if (oh.oh_Version < 3)
	    oh.oh_DataEntries = OD_HARTS;

	fstat(fd1, &st);
	maxarts = (st.st_size - oh.oh_HeadSize) / sizeof(OverArt);
	printf("\tmaxarts=%d", maxarts);

	if (maxarts <= 0) {
		printf("\t(over file has no article slots)\n");
		ExitCode = 1;
		close(fd1);
		return;
	}

	pos = oh.oh_HeadSize + ((artNo & 0x7FFFFFFFFFFFFFFFLL) % maxarts) *
						sizeof(OverArt);
	printf("\tpos=%lld", (long long)pos);
	lseek(fd1, pos, 0);
	if (read(fd1, &oa, sizeof(oa)) != sizeof(oa)) {
		printf("\t(unable to read OverArt)");
		ExitCode = 1;
		close(fd1);
		return;
	}
	/* 0 is the record of k * 2^31 (31 bits), unless never written (D-344) */
	if (!OA_ARTVALID(&oa)) {
	    if (oa.oa_ArtNo == -1)
		printf("\t(Article cancelled)(%lld)\n", artNo);
	    else if (oa.oa_ArtNo == -2)
		printf("\t(Article expired)(%lld)\n", artNo);
	    else
		printf("\t(Article not found)(%lld)\n", artNo);
	    close(fd1);
	    continue;
	}

	if (!OA_ARTNOEQ(artNo, oa.oa_ArtNo)) {
	    printf("\tartNoMismatch(got=%d  wanted=%d)\n", oa.oa_ArtNo,
		OA_ARTNOSET(artNo));
	    if (!ForceOpt) {
		close(fd1);
		continue;
	    }
	}

	/* The size and line fields carry a number, not article counts. */
	if (oa.oa_SeekPos == -1 && oa.oa_Bytes == 0) {
	    if (oa.oa_ArtSize != (artNo >> 31) + INT_MIN && !ForceOpt) {
		printf("\t(Article not found)(%lld)\n", artNo);
		close(fd1);
		continue;
	    }
	    printf("\t(trackonly)\treceived=%u\thash=%x.%x\n",
		oa.oa_TimeRcvd, oa.oa_MsgHash.h1, oa.oa_MsgHash.h2);
	    close(fd1);
	    continue;
	}

	/*
	 * Not damaged if its data are not there: a record of readerxover
	 * trackonly has none, and those of another article (-f) are in
	 * another data file.
	 */
	own = (oa.oa_SeekPos != -1 && OA_ARTNOEQ(artNo, oa.oa_ArtNo));

        /*
	 * Open the overview data file
	 */

	gfname = GFName(data, GRPFTYPE_DATA, artNo & ~(oh.oh_DataEntries - 1), 1,
					iter, &DOpts.ReaderGroupHashMethod);
	printf("\t%s", gfname);
	/*
	 * Twice: dreaderd may restore the plain file for a late article, and
	 * remove the .gz, between the two open()s.
	 */
	fd2 = -1;
	zmode = "r";
	for (tries = 0; tries < 2 && fd2 < 0; ++tries) {
	    snprintf(path, sizeof(path), "%s/%s",
				    PatExpand(GroupHomePat), gfname);
	    zmode = "r";
	    if ((fd2 = open(path, O_RDONLY)) >= 0)
		break;
	    snprintf(path, sizeof(path), "%s/%s.gz",
				    PatExpand(GroupHomePat), gfname);
	    /*
	     * "G": gzip only, no transparent reading.  In that auto-detect
	     * mode zlib 1.3.2 reads a damaged first block as the end of an
	     * empty file (D-347); older zlibs ignore the letter.
	     */
	    zmode = "rG";
	    fd2 = open(path, O_RDONLY);
	}
	if (fd2 < 0 || (zfd2 = gzdopen(fd2, zmode)) == NULL) {
	    printf("\t(data open fail)\n");
	    ExitCode |= own;
	    if (fd2 >= 0)
		close(fd2);
	    close(fd1);
	    return;
	}

	printf("\tdataFilePos=%d\tsize=%d\treceived=%u\tbytes=%d\thash=%x.%x\n",
			oa.oa_SeekPos, oa.oa_Bytes, oa.oa_TimeRcvd,
			oa.oa_ArtSize, oa.oa_MsgHash.h1, oa.oa_MsgHash.h2);

	if (ViewData) {
	    static char *buf = NULL;
	    static int buflen = 0;
	    int n;
	    int r;

	    if (oa.oa_Bytes < 0) {
		fprintf(stderr, "Invalid overview data length: %d\n", oa.oa_Bytes);
		ExitCode = 1;
		close(fd1);
		gzclose(zfd2);
		return;
	    }
	    n = oa.oa_Bytes;
	    if (n > buflen) {
		char *newbuf = (char *)realloc(buf, n);
		if (newbuf == NULL) {
		    fprintf(stderr, "Unable to allocate %d bytes for overview data\n", n);
		    ExitCode = 1;
		    close(fd1);
		    gzclose(zfd2);
		    return;
		}
		buf = newbuf;
		buflen = n;
	    }
	    /*
	     * zlib sees the end of the file only when a read comes back
	     * short.  If the size is a multiple of the read buffer, zlib
	     * 1.3.2 looks for more behind the trailer of a whole .gz, and
	     * says Z_BUF_ERROR as for one that is cut off (see below).  The
	     * name can be gone by now: dreaderd may have restored the file.
	     */
	    if (fstat(fd2, &st) == 0 && st.st_size > 0) {
		int zbuf = 8192;

		while (st.st_size % zbuf == 0)
		    ++zbuf;
		gzbuffer(zfd2, zbuf);
	    }
	    if (gzseek(zfd2, oa.oa_SeekPos, SEEK_SET) < 0) {
		fprintf(stderr, "Unable to seek to overview data\n");
		ExitCode |= own;
		close(fd1);
		gzclose(zfd2);
		return;
	    }
	    r = 0;
	    while (n > 0 && (r = gzread(zfd2, buf, n)) > 0) {
		fwrite(buf, 1, r, stdout);
		n -= r;
	    }
	    /* a read error, or the data file ends inside the record */
	    {
		const char *zmsg;
		/*
		 * Also after the whole record: zlib 1.3.2 returns the data
		 * decoded before an error (a bad CRC32 or ISIZE in the
		 * trailer) and defers the error.
		 */
		int zerr = GzReadError(zfd2, &zmsg);
		int end = Z_OK;

		/*
		 * With only the NUL or nothing behind the record it is the
		 * last one, and what follows is the trailer of a .gz.  If
		 * that is cut off, zlib says Z_BUF_ERROR as soon as it has
		 * no more input: here, or already in the read above, and
		 * zlib 1.3.2 forgets that in the next read.
		 */
		if (zerr == Z_OK && n == 0) {
		    char rest[2];

		    gzerror(zfd2, &end);
		    if (gzread(zfd2, rest, 2) == 2)
			end = Z_OK;
		    else if ((zerr = GzReadError(zfd2, &zmsg)) == Z_OK &&
				end == Z_OK)
			gzerror(zfd2, &end);
		}
		if (zerr != Z_OK)
		    fprintf(stderr, "\nCannot read overview data: %s: %s\n",
					path, zmsg);
		else if (n > 0)
		    fprintf(stderr, "\nCannot read overview data: %s: "
					"%d bytes missing\n", path, n);
		else if (end != Z_OK)
		    fprintf(stderr, "\nCannot read overview data: %s: "
					"unexpected end of file\n", path);
		if (zerr != Z_OK || n > 0 || end != Z_OK)
		    ExitCode |= own;
	    }
	}
	close(fd1);
	gzclose(zfd2);
	if (artNo <= artNoEnd)
	    printf("--------------------------------------------------------------------\n");
    }
    printf("\n");
}
/*
 * Dump the contents of the overview info files for all newsgroups in
 * active file.
 */
void
OverDump(char *doGroup)
{
    char path[PATH_MAX];
    const char *gfname;
    char *groupname;
    int recLen;
    int recOff;
    int fd1;
    OverHead oh;
    struct stat st;
    int maxarts;
    int iter;
    KPDB *KDBActive = KPDBOpen(PatDbExpand(ReaderDActivePat), O_RDWR);

    if (KDBActive == NULL) {
	printf("Unable to open active file\n");
	exit(1);
    }
    for (recOff = KPDBScanFirst(KDBActive, 0, &recLen);
        recOff;
        recOff = KPDBScanNext(KDBActive, recOff, 0, &recLen)
    ) {
        int groupLen; 
        const char *rec;
        const char *group;
	artno_t begno;

        rec = KPDBReadRecordAt(KDBActive, recOff, 0, NULL);
        group = KPDBGetField(rec, recLen, NULL, &groupLen, NULL);

        if (!group)
	    continue;

	groupname = allocTmpCopy(group, groupLen);

	if (doGroup != NULL && strcmp(doGroup, groupname) != 0)
	    continue;

	begno = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "0"), NULL, 10);
	iter = strtol(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
	gfname = GFName(groupname, GRPFTYPE_OVER, 0, 1, iter,
						&DOpts.ReaderGroupHashMethod);

	snprintf(path, sizeof(path), "%s/%s", PatExpand(GroupHomePat), gfname);

	if ((fd1 = open(path, O_RDONLY)) < 0) {
	    if (errno != ENOENT)	/* no article came yet */
		ExitCode = 1;
	    fprintf(stderr, "%s (array open fail)\n", groupname);
	    continue;
	}

	if (read(fd1, &oh, sizeof(oh)) != sizeof(oh)) {
	    fprintf(stderr, "%s (read header fail)\n", groupname);
	    ExitCode = 1;
	    close(fd1);
	    continue;
	}

	if (oh.oh_Version > OH_VERSION) {
	    fprintf(stderr, "%s (wrong overview header version)\n", groupname);
	    ExitCode = 1;
	    close(fd1);
	    continue;
	}

	if (oh.oh_ByteOrder != OH_BYTEORDER) {
	    fprintf(stderr, "%s (wrong overview header byte order)\n", groupname);
	    ExitCode = 1;
	    close(fd1);
	    continue;
	}
	if (OtherGroup(&oh, groupname)) {
	    fprintf(stderr, "%s (over file %s belongs to group %.*s)\n", groupname,
			path, (int)sizeof(oh.oh_Gname), oh.oh_Gname);
	    close(fd1);
	    continue;
	}
	if (oh.oh_Version < 3)
	    oh.oh_DataEntries = OD_HARTS;

	fstat(fd1, &st);
	maxarts = (st.st_size - oh.oh_HeadSize) / sizeof(OverArt);
	if (doGroup == NULL) {
	    printf("%s:%d\n", groupname, maxarts);
	} else {
	    printf("%s:\n", groupname);
	    printf("\tNB: %lld\n", begno);
	    printf("\tmaxarts: %d\n", maxarts);
	    printf("\thead version: %d\n", oh.oh_Version);
	    printf("\thead gname: %s\n", oh.oh_Gname);
	    printf("\tdata entries: %d\n", oh.oh_DataEntries);
	}
	close(fd1);
    }
}

