
/*
 * DILOADFROMSPOOL.C	
 *
 *	Scan the specified spool directory or spool file, extract the
 *	Message-ID, offset, and article size, and create the appropriate
 *	entry in the dhistory file.  This command is typically used if 
 *	you have lost your history file entirely and need to regenerate it
 *	from the existing spool or to do a partial recovery from backup
 *	and regeneration the lost portion from the existing spool.
 *	
 *	diloadfromspool ... [-F dhistory] D.directory ... D.directory/B.file...
 *
 *	NOTE:  File specifications must be in the form of D.directory for
 *	a spool directory, or D.directory/B.file for a spool file in order
 *	for diloadfromspool to figure out the history file fields.  On a
 *	spool object with spooldirs N.xx/ may come before either.
 *
 *	The spool is data from disk, and after a crash some of it can be
 *	damaged.  An article that is not whole is left out, with the rest of
 *	its file, and reported on standard error (artFailed()), and the exit
 *	status stays 0.  When
 *	something could not be read or written at all, it is 1.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 */

#include "defs.h"

#if defined(__GLIBC__) && !defined(_XOPEN_SOURCE)
  char *strptime(const char *s, const char *format, struct tm *tm);
#endif

int VerboseOpt;
int QuietOpt;
int LoadDupCount;
int LoadCount;
int ForReal = 1;
int RequeueOpt = 0;
int UnExpireOpt = 0;
int FileIdx = 0;
int FileMax = 2048;
char **FileAry;
int hisfd = -1;
char msgId[1024];	/* the value of the header, white space before the id too */
char newsgroups[16384];
uint32 GmtStart = 0;
uint32 GmtEnd = (uint32)-1;	/* no end */
const char *HistName;		/* the history file the entries go to */
int LoadFailed = 0;		/* something could not be read: exit status 1 */
int DamageCount = 0;		/* damaged places reported by artFailed() */

void ScanSpoolObject(uint16 spoolobj);
void ScanSpool(uint16 spoolobj);
void ScanSpoolDirectory(char *dpath, int gmt, uint16 spoolobj);
void ScanSpoolFile(char *fpath, int gmt, int iter, uint16 spoolobj);
void ScanSpoolFileNew(int fd, int bytes, int gmt, int iter, char *dpath, uint16 spoolobj);
void ScanSpoolFileOld(const char *base, int bytes, int gmt, int iter, char *dpath, uint16 spoolobj);
void DoArticle(History *h, const char *id, char *nglist, char *dist,
		char *npath, int headOnly, char *artType, char *cSize);
int strSort(const void *s1, const void *s2);
static void addFile(char *name);
static int spoolName(const char *name, int *gmt, int *iter);
static uint16 spoolOfName(const char *name, int gmt, uint16 spoolobj);
static void readFailed(const char *path, uint16 spoolobj);
static void loadDirectory(char *dpath, int gmt, uint16 spoolobj);
static void artFailed(const char *fpath, uint16 spoolobj, int b, int rest, const char *what, const char *why);
static int spoolPeek(int fd, void *buf, int len, int off);
static int spoolArtStart(const char *p, int left);
static int articleThere(History *e, const char *id);
static const char *spoolArtBad(int fd, int bytes, int b, SpoolArtHdr *ah, int *next, char *tail, const char **why);

void
Usage(void)
{
    printf("This program scans the diablo spool and performs various tasks\n");
    printf("based on the articles found.\n\n");
    printf("diloadfromspool [-a] [-F dhistory-file] [-f] [-h hashtablesize]\n");
    printf("		    [-n] [-Q] [-q] [-S nn] [-tb TT] [-te TT]\n");
    printf("		    [-u] [-v] [spooldir/spoolfile]\n");
    printf("\t-a scan all the spool objects found in dspool.ctl\n");
    printf("\t-e unexpire all entries marked expired in dhistory\n");
    printf("\t-F specify the history file to update\n");
    printf("\t-f fast mode - lock history file\n");
    printf("\t-h specify the hash table size used when creating a new history\n");
    printf("\t-n prevents the program from adding new records to history\n");
    printf("\t-Q print articles in format suitable for drequeue\n");
    printf("\t-q quiet mode\n");
    printf("\t-S specify the spool object to scan\n");
    printf("\t-tb only scan spool directories since this time\n");
    printf("\t-te only scan spool directories until this time\n");
    printf("\t-u check for duplicates in history before adding\n");
    printf("\t-v verbose mode\n");
    printf("\n");
    printf("\t the TT value is specified as YYYYMMDDHHMM or D.NNNNNNNN\n");
    exit(1);
}

uint32
timeConv(char *tstr, int last)
{
    if (tstr == NULL || (strlen(tstr) != 12 && strlen(tstr) != 10)) {
	fprintf(stderr, "Invalid time specification for -t option\n");
	fprintf(stderr, "Must be yyyymmddhhmm or D.nnnnnnnn\n");
	Usage();
    }
    if (strlen(tstr) == 10) {
	uint32 t;
	if (sscanf(tstr, "D.%08x", &t) != 1) {
	    fprintf(stderr, "Invalid time specification for -t option\n");
	    fprintf(stderr, "Must be yyyymmddhhmm or D.nnnnnnnn\n");
	    Usage();
	}
	return(t);
    } else {
	struct tm tm, lt;
	time_t n, t = -1;
	long long s;		/* time_t can have 32 bits */
	int i;

	bzero(&tm, sizeof(tm));
	if (strptime(tstr, "%Y%m%d%H%M", &tm) == NULL) {
	    fprintf(stderr, "Invalid time specification for -t option\n");
	    fprintf(stderr, "Must be yyyymmddhhmm or D.nnnnnnnn\n");
	    Usage();
	}
	/*
	 * This is local time.  The clock can skip it, or show it twice: then
	 * -tb takes the first one and -te the last.  What mktime() does there
	 * depends on the system, and it can be 25 hours off (Samoa, 2012), so
	 * look through 26 hours before and after it.
	 */
	lt = tm;
	lt.tm_isdst = -1;	/* mktime() finds out */
	s = mktime(&lt);
	for (i = -26 * 60; s != -1 && i <= 26 * 60 && (last || t == -1); ++i) {
	    n = (time_t)(s + i * 60);
	    if (n == s + i * 60 && localtime_r(&n, &lt) != NULL &&
		lt.tm_year == tm.tm_year && lt.tm_mon == tm.tm_mon &&
		lt.tm_mday == tm.tm_mday && lt.tm_hour == tm.tm_hour &&
						lt.tm_min == tm.tm_min)
		t = n;
	}
	if (t < 0) {
	    fprintf(stderr, "There is no such local time: %s\n", tstr);
	    exit(1);
	}
	return((uint32)(t / 60));
    }
}

int
main(int ac, char **av)
{
    int flags = 0;
    int uflag = 0;
    int aflag = 0;
    int startIsTime = 0;
    uint16 spoolObj = (uint16)-1;
    char *historyFileName = NULL;

    LoadDiabloConfig(ac, av);

    FileAry = calloc(FileMax, sizeof(char *));
    if (FileAry == NULL) {
	perror("calloc");
	exit(1);
    }

    {
	int i;

	for (i = 1; i < ac; ++i) {
	    char *ptr = av[i];

	    if (*ptr != '-') {
		addFile(ptr);
		continue;
	    }
	    ptr += 2;
	    switch(ptr[-1]) {
	    case 'a':
		aflag = 1;
		break;
	    case 'C':
		if (*ptr == 0)
		    ++i;
		break;
	    case 'd':
		DebugOpt = (*ptr) ? strtol(ptr, NULL, 0) : strtol(av[++i], NULL, 0);
		break;
	    case 'e':
		UnExpireOpt = 1;
		break;
	    case 'F':
		historyFileName = (*ptr) ? ptr : av[++i];
		break;
	    case 'f':
		flags |= HGF_FAST | HGF_NOSEARCH;
		break;
	    case 'h':
		NewHSize = bsizetol((*ptr) ? ptr : av[++i]);
		if ((NewHSize ^ (NewHSize - 1)) != (NewHSize << 1) - 1) {
		    fprintf(stderr, "specified history size is not a power of 2\n");
		    exit(1);
		}
		break;
	    case 'n':
		ForReal = 0;
		break;
	    case 'Q':
		RequeueOpt = 1;
		break;
	    case 'q':
		QuietOpt = 1;
		break;
	    case 'S':
		{
		    const char *arg = (*ptr) ? ptr : av[++i];
		    char *end;
		    long n;

		    if (arg == NULL || !isdigit((unsigned char)*arg) ||
			(n = strtol(arg, &end, 10)) >= MAX_SPOOL_OBJECTS ||
			*end != 0) {
			fprintf(stderr, "-S needs the number of a spool object (0 to %d), not \"%s\"\n",
			    MAX_SPOOL_OBJECTS - 1, (arg != NULL) ? arg : "");
			exit(1);
		    }
		    spoolObj = n;
		}
		break;
	    case 't':
		    if (*ptr == 'b') {
			ptr++;
			ptr = *ptr ? ptr : av[++i];
			GmtStart = timeConv(ptr, 0);
			startIsTime = (*ptr != 'D');
		    } else if (*ptr == 'e') {
			ptr++;
			GmtEnd = timeConv(*ptr ? ptr : av[++i], 1);
		    } else {
			fprintf(stderr, "Invalid option: %s\n", &ptr[-2]);
			Usage();
		    }
		break;
	    case 'u':
		uflag = 1;
		break;
	    case 'V':
		PrintVersion();
		break;
	    case 'v':
		VerboseOpt = (*ptr) ? strtol(ptr, NULL, 0) : 1;
		break;
	    default:
		Usage();
	    }
	}
    }

    if (!UnExpireOpt && !aflag && FileIdx == 0 && spoolObj == (uint16)-1)
	Usage();
    if (flags & HGF_FAST || UnExpireOpt) {
	struct stat st;

	/* -e works on the existing history, by default the configured one */
	if (historyFileName == NULL && UnExpireOpt)
	    historyFileName = strdup(PatDbExpand(DHistoryPat));
	if (historyFileName == NULL) {
	    fprintf(stderr, "You cannot run fastmode without specifying a filename!\n");
	    exit(1);
	}
	if (!UnExpireOpt && stat(historyFileName, &st) == 0 && uflag == 0) {
	    fprintf(stderr, "-f history files may not previously exist unless you also specify -u\n");
	    fprintf(stderr, "WARNING! -f -u is NOT suggested!\n");
	    exit(1);
	}
	if (uflag)
	    flags &= ~HGF_NOSEARCH;
    }

    if (GmtStart > GmtEnd) {
	fprintf(stderr, "The time of -tb is after the time of -te\n");
	exit(1);
    }

    LoadSpoolCtl(0, 1);

    /*
     * A connection stores for one reallocint in the directory of the time at
     * which it began to, rounded down to a reallocint and to ten minutes.  So
     * what came since the time of -tb can be in older directories, too.
     */
    if (startIsTime) {
	MetaSpool *ms;
	int r = 0;

	for (ms = MetaSpools; ms != NULL; ms = ms->ms_Next)
	    r = (ms->ms_ReAllocInterval > r) ? ms->ms_ReAllocInterval : r;
	r = r / 30 + 9;		/* minutes, for two of them */
	GmtStart = (GmtStart > r) ? GmtStart - r : 0;
    }

    if (VerboseOpt) {
	if (GmtStart != 0 && GmtEnd != (uint32)-1)
	    printf("Scanning directories from D.%08x to D.%08x\n", GmtStart, GmtEnd);
	else if (GmtStart == 0 && GmtEnd != (uint32)-1)
	    printf("Scanning directories from earliest to D.%08x\n", GmtEnd);
	else if (GmtStart != 0)
	    printf("Scanning directories from D.%08x to latest\n", GmtStart);
    }
    if (UnExpireOpt) {
	hisfd = open(historyFileName, O_RDWR);
	if (hisfd == -1) {
	    fprintf(stderr, "Unable to open history (%s): %s\n",
					historyFileName, strerror(errno));
	    exit(1);
	}
    }

    if (spoolObj != (uint16)-1 &&
			GetSpoolPath(spoolObj, 0, ARTFILE_DIR) == NULL) {
	fprintf(stderr, "There is no spool object %d in dspool.ctl\n",
							(int)spoolObj);
	exit(1);
    }

    /*
     * The name D.xxxxxxxx does not say which spool object the directory
     * belongs to, and a history entry with the wrong one leads nowhere.
     * Without -S the object is looked up; the one of -S must have the
     * directory.  That is before the history is opened: nothing is written
     * when it is not so for one name.
     */
    {
	int i;

	for (i = 0; i < FileIdx; ++i) {
	    struct stat st;
	    int gmt;

	    if (stat(FileAry[i], &st) == 0 &&
			spoolName(FileAry[i], &gmt, NULL) &&
			spoolOfName(FileAry[i], gmt, spoolObj) == (uint16)-1) {
		char why[80] = "no spool object in dspool.ctl has this directory";

		if (spoolObj != (uint16)-1)
		    snprintf(why, sizeof(why), "spool object %02d in dspool.ctl does not have this directory", spoolObj);
		fprintf(stderr, "Unable to load %s: %s. Nothing was loaded. To load this time from a spool object, use -S <object> -tb D.%08x -te D.%08x\n",
			FileAry[i], why, gmt, gmt);
		exit(1);
	    }
	}
    }

    if (RequeueOpt) {
	ForReal = 0;
	QuietOpt = 1;
    } else {

	/* without -F the default dhistory path is used */

	HistName = (historyFileName != NULL) ? historyFileName :
					strdup(PatDbExpand(DHistoryPat));
	HistoryOpen(HistName, flags);
    }

    {
	int i;

	for (i = 0; i < FileIdx; ++i) {
	    struct stat st;
	    uint16 so = (uint16)-1;
	    int t;

	    if (VerboseOpt > 1)
		printf("Check: %s\n", FileAry[i]);

	    if (spoolName(FileAry[i], &t, NULL))
		so = spoolOfName(FileAry[i], t, spoolObj);
	    if (stat(FileAry[i], &st) == 0) {
		if (so == (uint16)-1 && spoolName(FileAry[i], &t, NULL)) {
		    /* moved here since it was looked up above */
		    fprintf(stderr, "Unable to load %s: no spool object has it\n",
								FileAry[i]);
		    LoadFailed = 1;
		} else if (S_ISDIR(st.st_mode)) {
		    int gmt;

		    if (spoolName(FileAry[i], &gmt, NULL)) {
			ScanSpoolDirectory(FileAry[i], gmt, so);
		    } else {
			fprintf(stderr, "Illegal path format for dir: %s\n",
								FileAry[i]);
			LoadFailed = 1;
		    }
		} else {
		    int gmt;
		    int iter;

		    if (spoolName(FileAry[i], &gmt, &iter)) {
			ScanSpoolFile(FileAry[i], gmt, iter, so);
		    } else {
			fprintf(stderr, "Illegal path format for file: %s\n",
								FileAry[i]);
			LoadFailed = 1;
		    }
		}
	    } else {
		fprintf(stderr, "Unable to stat: %s (%s)\n", FileAry[i], strerror(errno));
		LoadFailed = 1;
	    }
	}
    }
    if (aflag || spoolObj != (uint16)-1) {
	FileIdx = 0;		/* done with the names */
	ScanSpoolObject(spoolObj);
    }
    if (DamageCount)
	fprintf(stderr, "diload: %d damaged places in spool files (the lines with Failed), nothing was loaded from there\n",
							DamageCount);
    if (LoadFailed)
	fprintf(stderr, "diload: not everything could be read (see above): %s is not complete\n",
			RequeueOpt ? "the list" : "the history");
    printf("diload: %d/%d entries loaded (%d duplicate)\n", LoadCount,
					LoadCount + LoadDupCount, LoadDupCount);

    if (!RequeueOpt) 
    {
	if (HistoryClose() != RCOK) {
	    fprintf(stderr, "Unable to write the hash table of %s: %s. This history cannot be used\n",
						HistName, strerror(errno));
	    return(1);
	}
    } else if (fflush(stdout) != 0 || ferror(stdout)) {
	/* what was still in the buffer (see DoArticle()) */
	fprintf(stderr, "Unable to write the list: %s\n", strerror(errno));
	return(1);
    }
    return(LoadFailed);
    /* not reached */
}

/*
 * addFile() - append a name to FileAry
 */
static void
addFile(char *name)
{
    if (FileIdx == FileMax) {
	FileMax = FileMax * 2;
	FileAry = realloc(FileAry, FileMax * sizeof(char *));
    }
    if (FileAry == NULL || name == NULL) {
	perror("Unable to list the spool directories");
	exit(1);
    }
    FileAry[FileIdx++] = name;
}

/*
 * spoolName() - get the time from the name of a spool directory on the
 *		 command line: D.xxxxxxxx or, on a spool object with
 *		 spooldirs, N.xx/D.xxxxxxxx.  With iter the name is that of a
 *		 spool file in it (/B.xxxx).  Returns 0 for any other form.
 */
static int
spoolName(const char *name, int *gmt, int *iter)
{
    const char *p;
    int sd;

    if (sscanf(name, "N.%x", &sd) == 1 && (p = strchr(name, '/')) != NULL)
	name = p + 1;
    if (iter == NULL)
	return(sscanf(name, "D.%x", gmt) == 1);
    return(sscanf(name, "D.%x/B.%x", gmt, iter) == 2);
}

/*
 * spoolOfName() - the spool object of a spool directory, or of a file in it.
 *		   It is the one whose directory for the time gmt, where the
 *		   feeder looks for the articles (below N.xx with spooldirs),
 *		   is that same directory.  With spoolobj only this object
 *		   is looked at, else ((uint16)-1) all of them.  Returns
 *		   (uint16)-1 if there is none.
 */
static uint16
spoolOfName(const char *name, int gmt, uint16 spoolobj)
{
    char path[PATH_MAX];
    struct stat st;
    struct stat st2;
    char *p;
    int i;

    snprintf(path, sizeof(path), "%s", name);
    if (stat(path, &st) != 0)
	return((uint16)-1);
    if (!S_ISDIR(st.st_mode) && (p = strrchr(path, '/')) != NULL) {
	*p = 0;
	if (stat(path, &st) != 0)
	    return((uint16)-1);
    }
    /* not with GetNextSpool(): ScanSpoolObject() is in the middle of that */
    for (i = 0; i < MAX_SPOOL_OBJECTS; ++i) {
	History h = { 0 };

	if ((spoolobj != (uint16)-1 && spoolobj != i) ||
				GetSpoolPath(i, gmt, ARTFILE_DIR) == NULL)
	    continue;
	h.exp = 100 + i;
	h.gmt = gmt;
	ArticleFileName(path, sizeof(path), &h, ARTFILE_DIR);
	if (stat(path, &st2) == 0 && st2.st_dev == st.st_dev &&
						st2.st_ino == st.st_ino)
	    return(i);
    }
    return((uint16)-1);
}

/*
 * readError() - why could something not be read?  EINVAL is a file that ended
 *		 before (spoolPeek(), SpoolRead()).
 */
static const char *
readError(void)
{
    return((errno == EINVAL) ? "the file got shorter" : strerror(errno));
}

/*
 * readFailed() - report a directory or file of the spool that cannot be
 *		  read, with errno.  The rest is still loaded, but the exit
 *		  status is 1.  One that is gone since it was listed is no
 *		  failure: dexpire may run at the same time.
 */
static void
readFailed(const char *path, uint16 spoolobj)
{
    if (errno == ENOENT) {
	fprintf(stderr, "Not read: %s (spool %02d): it was removed meanwhile\n",
							path, spoolobj);
	return;
    }
    fprintf(stderr, "Unable to read %s (spool %02d): %s\n", path, spoolobj,
							readError());
    LoadFailed = 1;
}

/*
 * artFailed() - report a damaged article at offset b of a spool file: it is
 *		 not loaded and, with rest, neither is what follows it in the
 *		 file.  This is one line on standard error, as the output of
 *		 -Q is for drequeue.
 */
static void
artFailed(const char *fpath, uint16 spoolobj, int b, int rest, const char *what, const char *why)
{
    fprintf(stderr, "\tFailed %s offset %d of %s (spool %02d)%s: %s%s%s\n",
	rest ? "from" : "at", b, fpath, spoolobj,
	rest ? ", the rest of the file is not loaded" : "",
	what, why ? ": " : "", why ? why : "");
    ++DamageCount;
}

void
ScanSpoolObject(uint16 spoolobj)
{
    char *path;
    uint16 spoolnum;
    int i;

    for (i = GetFirstSpool(&spoolnum, &path, NULL, NULL, NULL, NULL, NULL); i;
		i = GetNextSpool(&spoolnum, &path, NULL, NULL, NULL, NULL, NULL))  {
	if (spoolobj == (uint16)-1 || spoolobj == spoolnum) {

	    if (path == NULL || !*path)
		continue;
	    if (chdir(PatExpand(SpoolHomePat)) == -1 || chdir(path) == -1) {
		readFailed(path, spoolnum);
		LoadFailed = 1;		/* dexpire never removes this one */
		continue;
	    }

	    ScanSpool(spoolnum);

	    /*
	     * Sort directories
	     */
	    if (FileIdx > 1)
		qsort(FileAry, FileIdx, sizeof(char *), strSort);

	    /*
	     * Process directories
	     */
	    {
		int i;

		for (i = 0; i < FileIdx; ++i) {
		    int gmt;
		    char *p;
	
		    p = strstr(FileAry[i], "D.");
		    if (p && sscanf(p, "D.%x", &gmt) == 1) {
			loadDirectory(FileAry[i], gmt, spoolnum);
		    }
		}
	    }
	    FileIdx = 0;
	}
    }
}

/*
 * loadDirectory() - load a directory found below a spool object, if the
 *		     feeder looks there for the articles of this object.  It
 *		     can be one of another object (a spool object with
 *		     spooldirs in path_spool, where spool 00 is too), which is
 *		     then loaded with that one, or of none: spooldirs was
 *		     changed after its articles were stored, for example.
 */
static void
loadDirectory(char *dpath, int gmt, uint16 spoolobj)
{
    struct stat st;

    if (spoolOfName(dpath, gmt, spoolobj) == spoolobj) {
	ScanSpoolDirectory(dpath, gmt, spoolobj);
    } else if (stat(dpath, &st) != 0) {
	readFailed(dpath, spoolobj);
    } else if (spoolOfName(dpath, gmt, (uint16)-1) == (uint16)-1) {
	fprintf(stderr, "Unable to load %s (spool %02d): no spool object in dspool.ctl has this directory, the feeder would not find its articles\n",
							dpath, spoolobj);
	LoadFailed = 1;
    }
}

void
ScanSpool(uint16 spoolobj)
{
    DIR *dir;
    char cwd[PATH_MAX];

    if (VerboseOpt)
	printf("Scanning spool %02d\n", spoolobj);

    if (getcwd(cwd, sizeof(cwd)) == NULL)
	strcpy(cwd, ".");

    if ((dir = opendir(".")) != NULL) {
	den_t *den;

	while ((errno = 0, den = readdir(dir)) != NULL) {
	    int gmt;
	    int sd;

	    if (sscanf(den->d_name, "D.%x", &gmt) == 1) {
		if (gmt < GmtStart || gmt > GmtEnd)
		    continue;
		addFile(strdup(den->d_name));
	    } else if (sscanf(den->d_name, "N.%x", &sd) == 1) {
		int i = FileIdx;

		if (chdir(den->d_name) < 0) {
		    readFailed(den->d_name, spoolobj);
		    continue;
		}
		ScanSpool(spoolobj);
		if (fchdir(dirfd(dir)) < 0) {
		    fprintf(stderr, "Unable to chdir(%s): %s\n", cwd, strerror(errno));
		    exit(1);
		}
		/*
		 * The directories found in there are read from here, so
		 * their names are N.xx/D.xxxxxxxx.
		 */
		for (; i < FileIdx; ++i) {
		    size_t l = strlen(den->d_name) + strlen(FileAry[i]) + 2;
		    char *name = malloc(l);

		    if (name == NULL) {
			perror("Unable to list the spool directories");
			exit(1);
		    }
		    snprintf(name, l, "%s/%s", den->d_name, FileAry[i]);
		    free(FileAry[i]);
		    FileAry[i] = name;
		}
	    }
	}
	if (errno)
	    readFailed(cwd, spoolobj);
	closedir(dir);
    } else {
	readFailed(cwd, spoolobj);
    }
}

void
ScanSpoolDirectory(char *dpath, int gmt, uint16 spoolobj)
{
    DIR *dir;

    if (gmt < GmtStart || gmt > GmtEnd)
	return;

    if (VerboseOpt)
	printf(" Scanning directory: %s\n", dpath);

    if ((dir = opendir(dpath)) != NULL) {
	den_t *den;
	char path[PATH_MAX];

	while ((errno = 0, den = readdir(dir)) != NULL) {
	    int iter;

	    if (gmt && sscanf(den->d_name, "B.%x", &iter) == 1) {
		snprintf(path, sizeof(path), "%s/%s", dpath, den->d_name);
		ScanSpoolFile(path, gmt, iter, spoolobj);
	    }
	}
	if (errno)
	    readFailed(dpath, spoolobj);
	closedir(dir);
    } else {
	readFailed(dpath, spoolobj);
    }
}

void
ScanSpoolFile(char *fpath, int gmt, int iter, uint16 spoolobj)
{
    int fd;
    char start[sizeof(SpoolArtHdr)];
    int bytes;
    int i;
    int n;
    int off = 0;
    struct stat st;

    if (VerboseOpt)
	printf("  Scanning file: %s\n", fpath);

    errno = 0;
    if ((fd = open(fpath, O_RDONLY)) < 0) {
	readFailed(fpath, spoolobj);
	return;
    }
    if (fstat(fd, &st) < 0) {
	readFailed(fpath, spoolobj);
	close(fd);
	return;
    }
    /* a new file is empty until its first article is written */
    if (st.st_size == 0) {
	close(fd);
	return;
    }
    if (st.st_size > 0x7FFFFFFF) {	/* diablo stops at SPOOL_MAX_FILE_SIZE */
	errno = EFBIG;
	readFailed(fpath, spoolobj);
	close(fd);
	return;
    }
    bytes = st.st_size;

    /*
     * The file is read, not mapped: the feeder can be appending to it, and
     * on ZFS on Linux a mapping there can leave zeros in the page cache
     * over the next article (openzfs/zfs #14548).  Only what an article
     * needs is read: what is behind it need not be readable.
     */
    do {
	if ((n = spoolPeek(fd, start, sizeof(start), off)) < 0) {
	    readFailed(fpath, spoolobj);
	    close(fd);
	    return;
	}
	for (i = 0; i < n && start[i] > ' ' && start[i] < 0x7f && start[i] != ':'; ++i)
	    ;
	off += i;
    } while (i == (int)sizeof(start));

    if (!QuietOpt)
	printf("    %s: ", fpath);

    /*
     * An article of the old format has nothing before it and starts with
     * the name of its first header line.  Any other file is one of the
     * present format, also when its beginning is damaged (zeros after a
     * crash): text behind that must not be loaded as an old article.
     */
    if (off == 0 || i == n || start[i] != ':') {
	ScanSpoolFileNew(fd, bytes, gmt, iter, fpath, spoolobj);
    } else {
	char *base = SpoolRead(fd, 0, bytes);

	if (base == NULL)
	    readFailed(fpath, spoolobj);
	else
	    ScanSpoolFileOld(base, bytes, gmt, iter, fpath, spoolobj);
	free(base);
    }

    if (!QuietOpt)
	printf("\n");
    close(fd);
}

/*
 * spoolPeek() - read len bytes of a spool file at off.  Returns how many it got,
 *		 fewer (EINVAL) only when the file ends before, or -1 (errno).
 */
static int
spoolPeek(int fd, void *buf, int len, int off)
{
    int have = 0;

    while (have < len) {
	ssize_t n = pread(fd, (char *)buf + have, len - have, (off_t)off + have);

	if (n < 0 && errno == EINTR)
	    continue;
	if (n < 0)
	    return(-1);
	if (n == 0) {
	    errno = EINVAL;
	    break;
	}
	have += n;
    }
    return(have);
}

/*
 * spoolArtStart() - does the file end at p (left is 0), or an article header
 *		     start there?  (Of one at the last byte of the file only
 *		     the first byte can be seen.)
 */
static int
spoolArtStart(const char *p, int left)
{
    return(left == 0 || ((uint8)p[0] == STORE_MAGIC1 &&
		(left == 1 || (uint8)p[1] == STORE_MAGIC2)));
}

/*
 * The end of an article: its last bytes, as many as an article header has, the
 * NUL as the last one, and the two bytes after them, if the file has them.
 */
#define TAILNEXT	((int)sizeof(SpoolArtHdr))
#define TAILSIZE	(TAILNEXT + 2)

/*
 * spoolArtBad() - is there no whole article of the present format at offset b
 *		   of a spool file?  A whole one has a header as diablo
 *		   writes it, whose lengths fit each other and the file, and a
 *		   NUL at its end.  Returns NULL if there is one, with its
 *		   header in *ah, the offset after its NUL in *next and its
 *		   end in tail[TAILSIZE], else what is wrong (*why: read error).
 */
static const char *
spoolArtBad(int fd, int bytes, int b, SpoolArtHdr *ah, int *next, char *tail, const char **why)
{
    static const uint8 start[4] = {
	STORE_MAGIC1, STORE_MAGIC2, STOREAPI_REVISION, sizeof(SpoolArtHdr)
    };
    const char *err = NULL;	/* why what follows cannot be read */
    uint32 left = bytes - b;
    int gz;
    int i;
    int n = (left < sizeof(*ah)) ? left : sizeof(*ah);

    bzero(ah, sizeof(*ah));
    if (spoolPeek(fd, ah, n, b) != n) {
	*why = readError();
	return("cannot read the article header");
    }
    if (!spoolArtStart((const char *)ah, left))
	return("no article header here");
    if (left < sizeof(*ah))
	return("the file ends inside the article header");
    gz = (ah->StoreType & STORETYPE_GZIP) != 0;
    if (ah->Version != STOREAPI_REVISION || ah->HeadLen != sizeof(*ah) ||
	ah->ArtLen == 0 || ah->ArtLen >= SPOOL_MAX_FILE_SIZE ||
	ah->ArtHdrLen > ah->ArtLen ||
	(gz ? ah->StoreLen <= ah->HeadLen :
	      ah->StoreLen != ah->HeadLen + ah->ArtLen + 1))
	return("damaged article header");
    /* StoreLen counts the NUL, but not for a compressed article */
    if (ah->StoreLen > left || (gz && ah->StoreLen == left))
	return("the file ends before the article does");
    *next = b + ah->StoreLen + gz;
    left = bytes - *next;
    n = TAILNEXT + ((left < 2) ? left : 2);
    if (spoolPeek(fd, tail, n, *next - TAILNEXT) != n) {
	if (spoolPeek(fd, tail, TAILNEXT, *next - TAILNEXT) != TAILNEXT) {
	    *why = readError();
	    return("cannot read the end of the article");
	}
	/*
	 * What follows was taken back, so the file ends here, or it cannot be
	 * read: then only the end of this article tells whether it is whole.
	 * What follows is reported in its own turn.
	 */
	if ((i = spoolPeek(fd, tail + TAILNEXT, n - TAILNEXT, *next)) != n - TAILNEXT) {
	    if (i < 0)
		err = readError();
	    if (i < 1)		/* what is missing, as if it were there */
		tail[TAILNEXT] = start[0];
	    tail[TAILNEXT + 1] = start[1];
	}
    }
    if (tail[TAILNEXT - 1] != 0)
	return("no NUL after the article");
    /*
     * The next article starts here, or the file ends.  If not, the article
     * can still be whole: diablo writes over an article that it has taken
     * back, and what is left of a longer one stays behind the new one until
     * the file is closed.  But when an article was cut off and others were
     * appended, its length leads into one of these, and the NUL can be a
     * zero in that one's header.  The first zero there comes behind the
     * magic, the version, the header length and the type, so these stand
     * just before the NUL then.  All of them are compared, as the first
     * ones can also be text.  The data of a compressed article tell by
     * themselves.
     */
    if (gz || (err == NULL && spoolArtStart(tail + TAILNEXT, left)))
	return(NULL);
    for (i = 0; i + (int)sizeof(start) < TAILNEXT - 1; ++i) {
	int type = (uint8)tail[i + sizeof(start)] & ~STORETYPE_GZIP;

	if (memcmp(tail + i, start, sizeof(start)) == 0 &&
		(type == STORETYPE_TEXT || type == STORETYPE_WIRE))
	    break;
    }
    if (i + (int)sizeof(start) == TAILNEXT - 1 && tail[TAILNEXT - 2] == '\n')
	return(NULL);
    *why = err;
    return(err ? "cannot tell whether the article is whole" : "the article is cut off");
}

void
ScanSpoolFileNew(int fd, int bytes, int gmt, int iter, char *dpath, uint16 spoolobj)
{
    int count = 0;
    int b = 0;
    int arthdrlen;
    char *artbase = NULL;
    char *artpos;
    SpoolArtHdr ah;
    char cSize[64];
    int headOnly;

    while (b < bytes) {
	const char *id;
	const char *what;	/* what is wrong with the article */
	const char *why = NULL;
	int gz;
	int haveBytes = 0;
	int len;
	int next;		/* where the next article starts */
	char tail[TAILSIZE] = { 0 };

	/*
	 * Behind a damaged article nothing tells for sure where the next one
	 * starts: a header can also be text.  So the rest of the file is
	 * left out.  It gets no entry here, and with a new history the
	 * feeder takes its articles again when a peer offers them.
	 */
	if ((what = spoolArtBad(fd, bytes, b, &ah, &next, tail, &why)) != NULL) {
	    LoadFailed |= (why != NULL);
	    artFailed(dpath, spoolobj, b, 1, what, why);
	    break;
	}
	arthdrlen = ah.ArtHdrLen;
	gz = (ah.StoreType & STORETYPE_GZIP) != 0;
	/*
	 * Only the header lines are needed, but a compressed article shows
	 * only as a whole that it is not damaged.  It is uncompressed from
	 * memory: from a file zlib reads on behind the article.
	 */
	len = gz ? ah.StoreLen - ah.HeadLen : ah.ArtHdrLen;
	artbase = (char *)malloc((size_t)len + 1);
	if (artbase == NULL || spoolPeek(fd, artbase, len, b + ah.HeadLen) != len) {
	    LoadFailed = 1;
	    artFailed(dpath, spoolobj, b, 0, "cannot read the article", readError());
	    free(artbase);
	    b = next;
	    continue;
	}
	if (gz) {
	    char *zart = artbase;
	    z_stream z = { 0 };
	    int zerr = Z_MEM_ERROR;

	    artbase = (char *)calloc(1, (size_t)ah.ArtLen + 2);
	    z.next_in = (Bytef *)zart;
	    z.avail_in = len;
	    z.next_out = (Bytef *)artbase;
	    z.avail_out = ah.ArtLen;
	    /* + 16: a gzip member, zlib checks the CRC32 and the length at its end */
	    if (artbase != NULL && (zerr = inflateInit2(&z, MAX_WBITS + 16)) == Z_OK)
		zerr = inflate(&z, Z_FINISH);
	    if (zerr != Z_STREAM_END || z.avail_out != 0) {
		what = "cannot uncompress the article";
		why = (zerr == Z_MEM_ERROR) ? "out of memory" :
			(z.msg != NULL) ? z.msg :
			(z.avail_in != 0 && z.avail_out == 0) ?
			"the article is longer than its header says" : "it ends early";
		if (zerr == Z_MEM_ERROR)
		    LoadFailed = 1;	/* it may not be damaged */
		arthdrlen = 0;
	    }
	    inflateEnd(&z);
	    free(zart);
	} else if (tail[TAILNEXT - 2] == 0) {
	    /*
	     * An article ends with a newline.  With a NUL there the file has
	     * its length, but the last of the data never got to the disk.
	     */
	    what = "the end of the article is missing";
	}
	artpos = artbase;
	msgId[0] = 0;
	newsgroups[0] = 0;
	while (arthdrlen > 6) {
	    int l;

	    /*
	     * The empty line ends the header, also when ArtHdrLen is too
	     * large: a line of the body can look like a Message-ID.  (CR LF
	     * is empty only in wire format, in a text spool it is a CR.)
	     */
	    if (artpos[0] == '\n' || ((ah.StoreType & STORETYPE_WIRE) &&
				artpos[0] == '\r' && artpos[1] == '\n'))
		break;

	    /*
	     * Scan line
	     */

	    for (l = 0; l < arthdrlen; l++) {
		if (artpos[l] == '\n') {
		    l++;
		    if (l < arthdrlen && artpos[l] != ' ' && artpos[l] != '\t')
			break;
		    l--;
		}
	    }

	    if (l > 11 && strncasecmp(artpos, "Message-ID:", 11) == 0) {
		diablo_strlcpynl(msgId, artpos + 11, l - 11, sizeof(msgId));
	    } else if (l > 11 && strncasecmp(artpos, "Newsgroups:", 11) == 0) {
		diablo_strlcpynl2(newsgroups, ',', artpos + 11, l - 11, sizeof(newsgroups));
	    } else if (l > 6 && strncasecmp(artpos, "Bytes:", 6) == 0) {
		haveBytes = 1;
	    }
	    arthdrlen -= l;
	    artpos += l;
	}
	id = MsgId(msgId, NULL);
	if (what == NULL && strcmp(id, "<>") == 0)
	    what = "no valid Message-ID in the article";
	if (what == NULL) {
	    History h = { 0 };
	    /* the bytes behind the header lines, and without the "." line */
	    int behind = ah.ArtLen - ah.ArtHdrLen;
	    int end = behind - ((ah.StoreType & STORETYPE_WIRE) ? 3 : 0);

	    h.hv = msgidhash(id);
	    h.iter = iter;
	    h.gmt = gmt;
	    h.exp = 100 + spoolobj;
	    h.boffset = b;
	    h.bsize = ah.StoreLen - 1;
	    /*
	     * An article from a header-only feed always has a Bytes: line,
	     * as diablo refuses it without one, and seldom a body (a control
	     * message can have one).  Without a body only the empty line is
	     * there: LF, or CR LF in wire format.  Versions before 7.0 took
	     * the other one too.  LF LF is a body of one empty line.  (Of
	     * a plain article these bytes are in tail, not in artbase.)
	     */
	    headOnly = haveBytes && (end < 2 || (end == 2 &&
		(gz ? artbase[ah.ArtHdrLen] : tail[TAILNEXT - 1 - behind]) == '\r'));
	    if (headOnly)
		h.exp |= EXPF_HEADONLY;
	    cSize[0] = 0;
	    if (ah.StoreType & STORETYPE_GZIP) {
		h.bsize = ah.ArtLen + ah.HeadLen;
		sprintf(cSize, "%d", ah.StoreLen);
	    }
	    DoArticle(&h, id, newsgroups, " ", " ", headOnly, "0", cSize);
	    count++;
	} else {
	    /* its header is right, and so is its end if one follows */
	    int rest = !spoolArtStart(tail + TAILNEXT, bytes - next);

	    artFailed(dpath, spoolobj, b, rest, what, why);
	    if (rest)
		next = bytes;
	}
	b = next;
	free(artbase);
    }
    if (!QuietOpt)
	printf("%d entries", count);
}

void
ScanSpoolFileOld(const char *base, int bytes, int gmt, int iter, char *dpath, uint16 spoolobj)
{
    int b = 0;
    int count = 0;

    /*
     * scan file
     */

    if (!QuietOpt)	/* with -Q drequeue would not see the line after it */
	printf(" (old format) ");
    while (b < bytes) {
	const char *id;
	int i = b;
	int inHeader = 1;
	int linesLeft = -1;
	int numLines = 0;

	/*
	 * Zeros where an article should start are one damaged place, not an
	 * empty article each.
	 */
	while (i < bytes && base[i] == 0)
	    ++i;
	if (i > b) {
	    artFailed(dpath, spoolobj, b, 0, "no article here", NULL);
	    b = i;
	    continue;
	}

	msgId[0] = 0;
	newsgroups[0] = 0;

	/*
	 * scan article
	 */

	while (i < bytes && linesLeft && base[i] != 0) {
	    int l;

	    /*
	     * Scan line
	     */

	    for (l = i; l < bytes; l++) {
		if (base[l] == '\n') {
		    l++;
		    if (l == i + 1 || !inHeader)
			break;
		    if (l < bytes && base[l] != ' ' && base[l] != '\t')
			break;
		    l--;
		}
	    }

	    if (inHeader) {
		if (l - i == 1) {
		    inHeader = 0;
		} else if (l - i > 6 && strncasecmp(base + i, "Lines:", 6) == 0) {
		    char num[32];	/* strtol() needs an end, the buffer has none */
		    int k = i + 6;

		    while (k < l && isspace((unsigned char)base[k]))
			++k;
		    diablo_strlcpynl(num, base + k, l - k, sizeof(num));
		    linesLeft = strtol(num, NULL, 0);
		} else if (l - i > 11 && strncasecmp(base + i, "Message-ID:", 11) == 0) {
		    diablo_strlcpynl(msgId, base + i + 11, l - i - 11, sizeof(msgId));
		} else if (l - i > 11 && strncasecmp(base + i, "Newsgroups:", 11) == 0) {
		    diablo_strlcpynl2(newsgroups, ',', base + i + 11, l - i - 11, sizeof(newsgroups));
		}
	    } else {
		--linesLeft;
		++numLines;
	    }
	    i = l;
	}
	id = MsgId(msgId, NULL);
	if (i < bytes && base[i] == 0 && strcmp(id, "<>") != 0) {
	    History h = { 0 };

	    h.hv = msgidhash(id);
	    h.iter = iter;
	    h.gmt = gmt;
	    h.exp = 100 + spoolobj;
	    h.boffset = b;
	    h.bsize = i - b;
	    if (numLines == 0)
		h.exp |= EXPF_HEADONLY;
	    DoArticle(&h, id, newsgroups, " ", " ", 0, " ", " ");
	    count++;
	    ++i;
	} else {
	    const char *what = "no valid Message-ID in the article";

	    if (i >= bytes)
		what = "the file ends before the article does";
	    else if (base[i] != 0)
		what = "no NUL after the article";
	    /*
	    write(1, base + b, i - b);
	    write(1, "*", 1);
	    printf("(%d)\n", base[i]);
	    */

	    while (i < bytes && base[i] != 0)
		++i;
	    if (i < bytes)
		++i;
	    artFailed(dpath, spoolobj, b, 0, what, NULL);
	}
	b = i;
    }
    if (!QuietOpt)
	printf("%d entries", count);
}

/*
 * articleThere() - is the article of the history entry e, with the
 *		    Message-ID id, still at its place?  It is not there when
 *		    it came from two peers at the same time and this is the
 *		    entry of the copy that the feeder has taken back: the
 *		    next article is written over that one, or it is cut off.
 *		    Also 1 when the place cannot be read now.
 */
static int
articleThere(History *e, const char *id)
{
    char path[PATH_MAX];
    SpoolArtHdr ah;
    char *art = NULL;
    int there = 0;
    int fd;
    int r;

    ArticleFileName(path, sizeof(path), e, ARTFILE_FILE);
    if ((fd = open(path, O_RDONLY)) < 0)
	return(errno != ENOENT);
    if ((r = SpoolReadBuf(fd, e->boffset, (char *)&ah, sizeof(ah))) < 0) {
	there = (errno != EINVAL);
    } else if (ah.Magic1 != STORE_MAGIC1 && ah.Magic2 != STORE_MAGIC2) {
	/* stored before there was a spool header: gzip data or text */
	ah.StoreType = (ah.Magic1 == 0x1f && ah.Magic2 == 0x8b) ?
					STORETYPE_GZIP : STORETYPE_TEXT;
	ah.HeadLen = 0;
	ah.ArtHdrLen = ah.ArtLen = ah.StoreLen = e->bsize;
    }
    if (r == 0 && (ah.HeadLen == sizeof(ah) || ah.HeadLen == 0) &&
		ah.ArtHdrLen <= ah.ArtLen &&
		(int64_t)ah.ArtLen + ah.HeadLen == e->bsize) {
	off_t off = (off_t)e->boffset + ah.HeadLen;

	r = -1;
	art = calloc(1, (size_t)ah.ArtLen + 2);
	if (art != NULL && (ah.StoreType & STORETYPE_GZIP) != 0)
	    r = SpoolGunzip(fd, off, &ah, art, NULL);
	else if (art != NULL)
	    r = SpoolReadBuf(fd, off, art, (size_t)ah.ArtLen + 1);
	there = (r == -1 && errno != EINVAL);
	/* as ArticleOpen() in diablo: no NUL at either end, one behind it */
	if (r == 0 && ah.ArtHdrLen > 0 && art[0] != 0 &&
			art[ah.ArtLen - 1] != 0 && art[ah.ArtLen] == 0) {
	    char *p = art;
	    char *end = art + ah.ArtHdrLen;
	    char *next;

	    /*
	     * Its header lines, up to the empty line: without a spool
	     * header ArtHdrLen takes in the body.  As in LoadArticle() in
	     * diablo the ID begins at the first '<' of the line, and a
	     * line can have a NUL.
	     */
	    *end = 0;
	    for (; p < end && *p != '\n' && (!(ah.StoreType & STORETYPE_WIRE) ||
				p[0] != '\r' || p[1] != '\n'); p = next) {
		next = p;
		do {
		    next = memchr(next, '\n', end - next);
		    next = (next == NULL) ? end : next + 1;
		} while (*next == ' ' || *next == '\t');
		if (strncasecmp(p, "Message-ID:", 11) == 0 &&
			(p = memchr(p + 11, '<', next - p - 11)) != NULL)
		    there |= (strncmp(p, id, strlen(id)) == 0);
	    }
	}
    }
    free(art);
    close(fd);
    return(there);
}

void
DoArticle(History *h, const char *id, char *nglist, char *dist,
		char *npath, int headOnly, char *artType, char *cSize)
{
    int r = 0;
    if (RequeueOpt) {
	char path[PATH_MAX];
	ArticleFileName(path, (int)sizeof(path), h, ARTFILE_FILE_REL);
	NormalizeNewsgroups(nglist);	/* no tab in it: that ends a field */
	if (printf("SOUT\t%s\t%lld,%ld\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
	    path, (long long)h->boffset, (long)h->bsize, id, nglist, dist,
	    npath, headOnly, artType, cSize
	) < 0) {
	    fprintf(stderr, "Unable to write the list: %s. Stopped, it is not complete\n", strerror(errno));
	    exit(1);
	}
	++LoadCount;
    } else {
	History htmp;

	if ((r = HistoryLookupByHash(h->hv, &htmp)) == 0 &&
		!UnExpireOpt && !H_EXPIRED(htmp.exp) &&
		(htmp.gmt / 10 != h->gmt / 10 || htmp.iter != h->iter ||
		 H_SPOOL(htmp.exp) != H_SPOOL(h->exp) ||
		 htmp.boffset != h->boffset || htmp.bsize != h->bsize) &&
		!articleThere(&htmp, id)) {
	    /* its article is not there any more */
	    r = ForReal ? HistoryStore(h, &htmp, 0) : 1;
	    if (r < 0) {
		fprintf(stderr, "Unable to update the history entry for %s: %s\n",
						id, strerror(errno));
		exit(1);
	    }
	    if (r == 0) {	/* changed since the lookup: look again */
		DoArticle(h, id, nglist, dist, npath, headOnly, artType, cSize);
		return;
	    }
	    ++LoadCount;
	} else if (r == 0) {
	    if (UnExpireOpt) {
		HistIndex pos;

		/* wait for a dhisexpire here, not with an old copy of the record */
		if (ForReal && HistoryLockUpdates() < 0) {
		    fprintf(stderr, "Unable to lock the history: %s\n", strerror(errno));
		    exit(1);
		}
		pos = HistoryPosLookupByHash(h->hv, &htmp);
		htmp.exp &= ~EXPF_EXPIRED;
		if (pos != (HistIndex)-1 && ForReal && htmp.iter == h->iter &&
					htmp.boffset == h->boffset &&
					HistoryStoreExp(&htmp, pos) < 0) {
		    fprintf(stderr, "Unable to update the history entry for %s: %s\n",
						id, strerror(errno));
		    exit(1);
		}
		HistoryUnlockUpdates();
	    }
	    ++LoadDupCount;
	} else {
	    int added = RCOK;

	    if (ForReal && !UnExpireOpt)
		added = HistoryAdd(id, h);
	    if (added == RCALREADY) {
		/* a running diablo has added it since the lookup */
		r = 0;
		++LoadDupCount;
	    } else if (added != RCOK) {
		/*
		 * A full disk, for example.  With -f the hash table is not
		 * written either, so nothing can be found in this file.
		 */
		fprintf(stderr, "Unable to add the history entry for %s to %s: %s. Stopped, this history is not complete\n",
					id, HistName, strerror(errno));
		exit(1);
	    } else {
		++LoadCount;
	    }
	}
    }
    if (VerboseOpt > 1 || (VerboseOpt && r != 0))
	printf("\tMessage %d,%d %s %s\n", h->boffset, h->bsize,
				((r == 0) ? "dup" : "add"), id);
}

int     
strSort(const void *s1, const void *s2)
{ 
    char *str1 = *(char **)s1;
    char *str2 = *(char **)s2;

    str1 = strstr(str1, "D.");
    str2 = strstr(str2, "D.");
    return(strcmp(str1, str2));
}  

