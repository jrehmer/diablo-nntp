
/*
 * DEXPIRE.C	- diablo expire.
 *
 *	remove directories in time order until sufficient space is 
 *	available.
 *
 *	When sufficient space is available, scan remaining files and
 *	then scan history and set the expired flags as appropriate.
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 * Modification by Nickolai Zeldovich to store msgid hashes when
 * expiring articles to allow for better overview expiration.
 */

#include "defs.h"
#include <sys/param.h>
#if !USE_SYS_VFS
#include <sys/mount.h>
#endif

#if USE_SYSV_STATFS
#include <sys/statfs.h>
#define f_bavail f_bfree
#endif

/*
 * The solaris statvfs is rather limited, but we suffer with reduced
 * capability (and hence take a possible performance hit).
 */
#if USE_SUN_STATVFS
#include <sys/statvfs.h>	/* god knows if this hack will work */
#define f_bsize	f_frsize	/* god knows if this hack will work */
#define fsid_t u_long
#define statfs statvfs
#endif

#if USE_SYS_VFS			/* this is mainly for linux	*/
#include <sys/vfs.h>
#endif

/*
 * For each directory (D.*) that contains files (B.*), we point to the
 * Partiton that contains this directory (P.* or N.*)
 *
 * The old spool layout will have Partiton = /news/spool/news
 *
 * The spooldir format will have Partiton = /news/spool/news/N.nn
 *
 * The new format will have Partition = /news/spool/news/P.nn
 * or Partition = /news/spool/news/P.nn/N.nn
 *
 */
#define SPACE_UNKNOWN	(-1e18)	/* free space not known; UFS can report less than 0 */
#define ftos(d)		((d) == SPACE_UNKNOWN ? "unknown" : ftos(d))
typedef struct FileSystem {
    dev_t		dev;		/* The unique filesystem ID */
    double		fsfree;		/* Space free on filesystem, or SPACE_UNKNOWN */
    long		fsfreefiles;	/* Inodes free on filesystem, < 0: unknown */
    int			fswarned;	/* said that they are unknown */
    char		*path;		/* a directory on it, to ask again */
    struct FileSystem	*space;		/* the first one that it shares its free
					 * space with, or itself */
    int			credited;	/* space that another one freed was added */
    struct FileSystem	*next;
} FileSystem;

/*
 * Linked list of all P.* and N.* directories with a pointer to the
 * underlying filesystem.
 */

typedef struct Partition {
    char		*partname;	/* The full directory path */
    double		minfree; 	/* Free Space target  (MB) */
    long		minfreefiles; 	/* Free Inodes target */
    int			spaceok;	/* Is space ok */
    double		partsize;	/* Space used in partition  (MB) */
    time_t		age;		/* Age of oldest dir in part (secs) */
    double		maxsize; 	/* Max size allowed */
    long		keeptime; 	/* How long to keep articles */
    int			expmethod; 	/* Sync or dirsize expire method */
    struct FileSystem	*filesys;	/* Which filesys does this lie on */
    int			unsure;		/* an entry could not be classified */
    uint16		spoolnum;	/* the spool object it belongs to */
    struct Partition	*object;	/* itself, for an N.* the P.* it lies in: that
					 * one's partsize is of the whole object */
    int			nxx;		/* there are N.* directories in it */
    struct Partition	*next;
} Partition;

/*
 * Entry for D.* directories with a pointer to the containing partition.
 * The partition size of updated when spool entires are removed and its
 * spaceok flag is set when further spool entries within the partition do
 * not need to be cleaned up.
 */

typedef struct SpoolEnt {
    char		*dirname;	/* The relative path to directory */
    double		dirsize;	/* Space used in directory */
    struct Partition	*partn;		/* Which spool partition */
    uint8		removed;	/* Has it been removed */
} SpoolEnt;

struct FileSystem *FileSystems = NULL;
struct Partition *Partitions = NULL;
struct SpoolEnt **SpoolEntries;
int		entryIdx = 0;
int		entryMax = 64;
double		FreeSpaceTargetList[100];
uint16		*SinglePart = NULL;
time_t		TimeNow;

int VerboseOpt = 1;
int NotForReal = 1;
int SoftUpdates = -1;
int SyncInterval = 0;
int UseDirSize = 0;
int MaxPass = 0;
int UnexpireOpt = 0;
int DoCleanup = 1;
int TestOpt = 0;
int UpdateHistory = 0;		/* Do we run the history update */
static int HistoryReadFailed;	/* this pass */
char **UnsureParts = NULL;	/* spools with an unclassified entry ... */
int UnsureCount = 0;		/* ... in this run (all passes) */
uint16 *ScanFailSpool = NULL;	/* directories that could not be read in */
char **ScanFailPath = NULL;	/* this pass (spool, name as in the history */
int ScanFailCount = 0;		/* update): their records are left alone */
char SpoolEmpty[MAX_SPOOL_OBJECTS];	/* no D.* directory in this pass (2: and one
					 * could not be read) ... */
char SpoolEmptySaid[MAX_SPOOL_OBJECTS];	/* ... and said so in this run */
int ExitStatus = 0;
int HistoryUpdateOpt = -1;	/* Do we actually update the history entry 
				 *	0 = No
				 *	1 = Force
				 *	2 = Not entries
				 *	-1 = if changes
				 */
int WriteHashesToFileOpt = 0;
static int ExpListFd = -1;		/* -o: the list for dexpireover */
static hash_t ExpListBuf[512];
static int ExpListCount = 0;
const char *HistoryFile = NULL;
off_t HistoryEnd;
int HistoryFd = -1;

int CleanAllSpools(void);
int spoolEntSort(const void *s1, const void *s2);
void addFreeSpaceTarget(char *which);
int cleanupDirectories(void);
long removeDirectory(char *partname, char *dirname, int *count, int *ccount, double *size, double *disk, int *gone);
void scanDirectory(Partition *scanpart);
double findSize(char *pathname, char *dirname);
void printPartition(Partition *p);
long long updateHistory(void);
int findNode(const char *path, int createMe);
static int unsurePart(const char *partname, int add);
static int underUnsure(const char *partname);
static void scanFailed(const Partition *p);
static int inFailedDir(uint16 spoolnum, const char *path);
static int inEmptySpool(uint16 spoolnum);
void freeNodes(void);
void dumpNodeTable(void);
time_t getAge(char *dirname);
double freeSpaceOn(char *path, int logit, long *freefiles);
FileSystem *findFileSys(char *path);
static int sameFreeSpace(const char *known, const char *path);
void DumpSpoolEntries(void);

void
Usage(void)
{
	printf("This program performs an expire run on a diablo spool\n");
	printf("dexpire -a|n [-c0] [-f historyfile] [-h0|1] [-k] [-O nn] [-o] [-q] [-R s:n] [-S nn] [-s[n[:i]]] [-u] [-v] [-z] [-C diablo.config] [-d[n]] [-V]\n");
	printf("\t-a\tactually make changes (nothing is done without this option)\n");
	printf("\t-c0\tdon't perform file removal pass\n");
	printf("\t-f\tspecify the history file to use\n");
	printf("\t-h0\tdon't scan history file at all\n");
	printf("\t-h1\tforce scan of history file\n");
	printf("\t-k\tdon't update history entries\n");
	printf("\t-n\trun through process, but don't make any changes\n");
	printf("\t-O\tset number of dexpire iterations before exit\n");
	printf("\t-o\twrite ID hashes to a file\n");
	printf("\t-q\tbe relatively quiet\n");
	printf("\t-R\tset a freespacetarget for a spool (spoolnum:target)\n");
	printf("\t-S\tonly expire the specified spool number\n");
	printf("\t-s\tsync before disk free space checks (optional time:interval)\n");
	printf("\t-t\ttest expired status to spool status only\n");
	printf("\t-u\t'unexpire' all articles marked as expired in dhistory\n");
	printf("\t-v\tbe more verbose\n");
	printf("\t-z\texpire based on directory size, rather than disk space\n");
	printf("\t-C file\tspecify diablo.config to use\n");
	printf("\t-d[n]\tset debug [with optional level]\n");
	printf("\t-V\tprint version and exit\n");
	exit(0);
}


int
main(int ac, char **av)
{
    int n;
    int allOk = 0;
    int count;

    LoadDiabloConfig(ac, av);

    for (n = 1; n < ac; ++n) {
	char *ptr = av[n];

	if (*ptr == '-') {
	    ptr += 2;
	    switch(ptr[-1]) {
	    case 'a':
		NotForReal = 0;
		break;
	    case 'c':
		DoCleanup = strtol(ptr, NULL, 0);;
		break;
	    case 'f':
		HistoryFile = *ptr ? ptr : av[++n];
		break;
	    case 'h':
		if (*ptr == '0')
		    HistoryUpdateOpt = 0;
		else
		    HistoryUpdateOpt = 1;
		break;
	    case 'k':
		HistoryUpdateOpt = 2;
		break;
	    case 'n':
		NotForReal = 1;
		break;
	    case 'O':
		if (*ptr)
		    MaxPass = strtol(ptr, NULL, 0);
		else
		    MaxPass = 1;
		break;
	    case 'o':
		WriteHashesToFileOpt = 1;
		break;
	    case 'q':
		VerboseOpt = 0;
		break;
	    case 'R':
		addFreeSpaceTarget(*ptr ? ptr : av[++n]);
		break;
	    case 'S':
		{
		    const char *arg = (*ptr) ? ptr : av[++n];
		    char *end;
		    long num;

		    /*
		     * The whole argument is the number: a part of it could
		     * name another spool object ("0x08" would be 0).
		     */
		    if (arg == NULL || !isdigit((unsigned char)*arg) ||
			(num = strtol(arg, &end, 10)) >= MAX_SPOOL_OBJECTS ||
			*end != 0) {
			fprintf(stderr, "-S needs the number of a spool object (0 to %d), not \"%s\"\n",
			    MAX_SPOOL_OBJECTS - 1, (arg != NULL) ? arg : "");
			exit(1);
		    }
		    SinglePart = (uint16 *)malloc(sizeof(uint16));
		    *SinglePart = (uint16)num;
		}
		break;
	    case 's':
		if (*ptr) {
		    char *p;
		    if ((p = strchr(ptr, ':')) != NULL) {
			SoftUpdates = strtol(ptr, NULL, 0);
			SyncInterval = strtol(p + 1, NULL, 0); 
		    } else {
			SoftUpdates = strtol(ptr, NULL, 0);
		    }
		} else {
		    SoftUpdates = 1;
		}
		break;
	    case 't':
		TestOpt = 1;
		VerboseOpt = 1;
		break;
	    case 'u':
		UnexpireOpt = 1;
		break;
	    case 'v':
		VerboseOpt = (*ptr) ? strtol(ptr, NULL, 0) : 1;
		break;
	    case 'z':
		if (*ptr)
		    UseDirSize = strtol(ptr, NULL, 0);
		else
		    UseDirSize = 1;
		break;
	    /* Common options */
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

    if (ac == 1) {
	Usage();
    }

    if (NotForReal)
	MaxPass = 1;
    if (NotForReal && HistoryUpdateOpt == 1)
	HistoryUpdateOpt = 2;
    count = 1;
    if (HistoryFile == NULL)
	HistoryFile = strdup(PatDbExpand(DHistoryPat));
    TimeNow = time(NULL);
    while (!allOk) {
	if (VerboseOpt)
	    printf("Spool scan pass %d\n", count);
	allOk = CleanAllSpools();
	if (allOk || (MaxPass > 0 && --MaxPass == 0))
	    break;
	count++;
	sleep(10);
    }
    return(ExitStatus);
}

int
CleanAllSpools(void)
{
    int n;
    int allOk = 1;

    UpdateHistory = (HistoryUpdateOpt > 0);
    FileSystems = NULL;
    Partitions = NULL;
    while (ScanFailCount > 0)
	free(ScanFailPath[--ScanFailCount]);
    memset(SpoolEmpty, 0, sizeof(SpoolEmpty));

    /*
     * Removal Scan
     */

    SpoolEntries = malloc(entryMax * sizeof(SpoolEnt *));
    entryIdx = 0;
     
    LoadSpoolCtl(0, 1);

    /*
     * Open and get a copy of the history file size before we scan the spools
     * because we shouldn't check history entries added beyond this point
     */
    if (HistoryUpdateOpt != 0 || UnexpireOpt) {
	struct stat sb;

	HistoryFd = open(HistoryFile, O_RDWR, 0644);
	if (HistoryFd == -1) {
	    fprintf(stderr, "Unable to open history(%s): %s\n",
						HistoryFile, strerror(errno));
	    exit(1);
	}
	if (fstat(HistoryFd, &sb) != 0) {
	    fprintf(stderr, "Unable to stat history(%s): %s\n",
						HistoryFile, strerror(errno));
	    exit(1);
	}
	HistoryEnd = sb.st_size;
	if (HistoryShareLock(HistoryFd, HistoryFile) < 0) {
	    fprintf(stderr, "Unable to lock history(%s): %s\n",
						HistoryFile, strerror(errno));
	    exit(1);
	}
    }

    /*
     * Get into spool directory
     */
    if (chdir(PatExpand(SpoolHomePat)) != 0) {
	fprintf(stderr, "Unable to chdir(%s)\n", PatExpand(SpoolHomePat));
	exit(1);
    }

    /*
     * Scan through each of the spool objects
     */
    if (!UnexpireOpt) {
	int i;
	uint16 spoolnum;
	char *path;
	double maxsize = 0.0;
	double minfree = 0.0;
	long minfreefiles = 0;
	long keeptime = 0;
	int expmethod = EXM_SYNC;
	int found;
	int failed;
	
	for (i = GetFirstSpool(&spoolnum, &path, &maxsize, &minfree, &minfreefiles, &keeptime, &expmethod); i;
		i = GetNextSpool(&spoolnum, &path, &maxsize, &minfree, &minfreefiles, &keeptime, &expmethod))  {
	    if (SinglePart && *SinglePart != spoolnum)
		continue;
	    {
		Partition *p = (Partition *)malloc(sizeof(Partition));;
	
		if (VerboseOpt)
		    printf("Spool Object: %02d\n", spoolnum);
		p->partname = (char *)malloc(strlen(path) + 3);
		/*
		 * An empty path is the spool home (we are in it): "./", not
		 * "/", and no look at path[-1].  LoadSpoolCtl() makes an empty
		 * path P.nn, so this is only a guard.
		 */
		if (*path == 0) {
		    strcpy(p->partname, "./");
		} else {
		    strcpy(p->partname, path);
		    if (path[strlen(path) - 1] != '/')
			strcat(p->partname, "/");
		}
		p->partsize = 0.0;
		p->age = 0;
		p->minfree = minfree;
		p->minfreefiles = minfreefiles;
		p->maxsize = maxsize;
		p->keeptime = keeptime;
		if (UseDirSize)
		    p->expmethod = EXM_DIRSIZE;
		else
		    p->expmethod = expmethod;
		p->spaceok = 0;
		p->unsure = unsurePart(p->partname, 0);
		p->spoolnum = spoolnum;
		p->object = p;
		p->nxx = 0;
		p->filesys = findFileSys(p->partname);
		p->next = Partitions;
		Partitions = p;
		if (FreeSpaceTargetList[spoolnum] > 0.0)
		    p->minfree = FreeSpaceTargetList[spoolnum];
		found = entryIdx;
		failed = ScanFailCount;
		scanDirectory(p);
		/*
		 * -S with -h1 names the spool and asks for the update: the
		 * way to go on when the admin has emptied it.
		 */
		if (entryIdx == found && !(SinglePart && HistoryUpdateOpt > 0))
		    SpoolEmpty[spoolnum] = (ScanFailCount > failed) ? 2 : 1;
	    }
	}
    }

    if (chdir(PatExpand(SpoolHomePat)) != 0) {
	fprintf(stderr, "Unable to chdir(%s)\n", PatExpand(SpoolHomePat));
	exit(1);
    }

    /*
     * Sort directory	'0' <= 'a' so we can safely sort numerically
     *			with strcmp.
     */


    if (entryIdx) {
	qsort(SpoolEntries, entryIdx, sizeof(SpoolEnt *), spoolEntSort);
	if (DoCleanup)
	    allOk = cleanupDirectories();
    }

    /*
     * History file update scan
     */

    if (chdir(PatExpand(SpoolHomePat)) != 0) {
	fprintf(stderr, "Unable to chdir(%s)\n", PatExpand(SpoolHomePat));
	exit(1);
    }

    if (UpdateHistory || UnexpireOpt) {
	long long n;
	printf("DExpire updating history file\n");
	HistoryReadFailed = 0;
	n = updateHistory();
	printf("DExpire history file update %s, %lld articles %smarked %sexpired\n",
					HistoryReadFailed ? "incomplete" : "complete",
					n,
					NotForReal ? "would be " : "",
					UnexpireOpt ? "un" : "");
    } else {
	printf("DExpire history file will not be updated\n");
    }

    /* a network file system can report a failed write only here */
    if ((HistoryUpdateOpt != 0 || UnexpireOpt) && close(HistoryFd) < 0) {
	fprintf(stderr, "history write failed: %s\n", strerror(errno));
	ExitStatus = 1;
    }

    /*
     * Cleanup all the allocated space
     */
    for (n = 0; n < entryIdx; ++n) {
	free(SpoolEntries[n]->dirname);
	free(SpoolEntries[n]);
    }
    free(SpoolEntries);

    while (Partitions) {
	Partition *next;

	next=Partitions->next;
	free(Partitions);
	Partitions=next;        
    }

    while (FileSystems) {
	FileSystem *next;

	next=FileSystems->next;
	free(FileSystems);
	FileSystems=next;        
    }
    return(allOk);
}

int
spoolEntSort(const void *s1, const void *s2)
{
    struct SpoolEnt *ent1 = *(struct SpoolEnt **)s1;
    struct SpoolEnt *ent2 = *(struct SpoolEnt **)s2;

    return(strcmp(ent1->dirname, ent2->dirname));
}

void
addFreeSpaceTarget(char *which)
{
    char *p;
    int part;

    p = strchr(which, ':');
    if (p == NULL) {
	fprintf(stderr, "-R parameter needs 'n=n'\n");
	exit(1);
    }
    *p = '\0';
    part = atoi(which);
    if (part < 0 || part >= 100) {
	fprintf(stderr, "Invalid spool number for -R (%s)\n", which);
	exit(1);
    }
    FreeSpaceTargetList[part] = strtod(++p, NULL);
    if (FreeSpaceTargetList[part] < 0.0) {
	fprintf(stderr, "Invalid free space target in -R (%d)\n", part);
	exit(1);
    }
}

/*
 * removeDirectory() - remove the files of a spool directory and the directory
 * (renamed from D.* to A.* first).  Returns the number of things removed.
 * The bytes in the files removed are added to *size, and what these files took
 * on the disk to *disk (both or neither are given).
 * *gone (if given) is set to 1 when the directory is out of the way: it was
 * renamed (the articles in it are unreachable then, whatever is left in it is
 * removed by the next run), and 0 when it is still there under its name, so
 * that its history entries must not be expired.
 */
long
removeDirectory(char *partname, char *dirname, int *count, int *ccount, double *size, double *disk, int *gone)
{
    DIR *dir;
    char pwd[PATH_MAX];
    char tdir[PATH_MAX];
    char *ptr;
    int c = 0;

    if (gone)
	*gone = 0;
    if (getcwd(pwd, sizeof(pwd)) == NULL) {
	fprintf(stderr, "Unable to determine current directory\n");
	return(c);
    }

    sprintf(tdir,"%s/%s", partname, dirname);
    if (chdir(tdir) != 0) {
	fprintf(stderr, "Unable to chdir(%s)\n", tdir);
	return(c);
    }

    if (VerboseOpt) {
	printf("    -%s%s ... ", partname, dirname);
	fflush(stdout);
    }

    if ((dir = opendir(".")) != NULL) {
	den_t *den;
	struct stat sb;

	while ((den = readdir(dir)) != NULL) {
	    if ((den->d_name[0] == 'B' && den->d_name[1]=='.') ||
		    (strlen(den->d_name) > 8 && den->d_name[8] =='.')
	    ) {
		int havesize = (size != NULL && stat(den->d_name, &sb) == 0);

		if (!NotForReal && remove(den->d_name) != 0) {
		    fprintf(stderr, "Unable to remove %s/%s: %s\n", tdir,
					den->d_name, strerror(errno));
		    continue;
		}
		if (havesize) {
		    *size += sb.st_size;
		    *disk += sb.st_blocks * 512.0;
		}
		if (count)
		    ++*count;
		c++;
	    } else if (WildCmp("*.core", den->d_name) == 0 ||
				WildCmp("core.*", den->d_name) == 0 ||
				strcmp(den->d_name, "core") == 0
	    ) {
		int havesize = (size != NULL && stat(den->d_name, &sb) == 0);

		if (!NotForReal && remove(den->d_name) != 0) {
		    fprintf(stderr, "Unable to remove %s/%s: %s\n", tdir,
					den->d_name, strerror(errno));
		    continue;
		}
		if (havesize) {
		    *size += sb.st_size;
		    *disk += sb.st_blocks * 512.0;
		}
		if (ccount)
		    ++*ccount;
		c++;
	    }
	}
	closedir(dir);
    }
    if (chdir("..") != 0) {
	fprintf(stderr, "Unable to chdir(..)\n");
	return(c);
    }
    strcpy(tdir, dirname);
    if ((ptr = strchr(tdir, 'D')))
	*ptr = 'A';
    if (!NotForReal && rename(dirname, tdir) < 0) {
	printf("unable to rename directory: %s\n", dirname);
    } else {
	if (gone)
	    *gone = 1;
	if (VerboseOpt)
	    printf("done.\n");
	errno = 0;
	if (!NotForReal && rmdir(tdir) < 0)
	    fprintf(stderr, "Unable to rmdir(\"%s\"): %s\n",
					tdir, strerror(errno));
	else
	    c++;
    }
    if (chdir(pwd) < 0) {
	fprintf(stderr, "Unable to chdir(\"%s\"): %s\n", pwd, strerror(errno));
	exit(1);
    }
    return(c);
}

/*
 * cleanupDirectories() - work through each partition and cleanup
 * space on it until enough space is free
 */
int
cleanupDirectories(void)
{
    int i;
    int dircount = 0;
    int count = 0;
    int ccount = 0;
    double tremsize = 0.0;
    int allclean = 1;

    if (entryIdx)
	printf("%d directories (%s - %s)\n", entryIdx, SpoolEntries[0]->dirname,
				SpoolEntries[entryIdx-1]->dirname);

    if (VerboseOpt)
	printf("Cleaning up directories\n");
    /*
     * Remove files a directory at a time.  The spool directories are
     * named A.* or D.*.  We remove a directory by renaming it from D.
     * to A., removing the files, then removing the directory.  The
     * rename is required to prevent Diablo from recreating files in
     * the directory (and thus potentially corrupting articles by 
     * reusing history keys).
     */

    for (i = 0; i < entryIdx; ++i) {
	int spaceok = 1;
	int filesok = 1;
	int sizeok = 1;
	int ageok = 1;
	Partition *part;
	FileSystem *fs;
	double spacefree;
	long freefiles;
	double remsize = 0.0;
	double remdisk = 0.0;
	long c;
	int j;

	part = SpoolEntries[i]->partn;
	if (part->spaceok || part->unsure || underUnsure(part->partname))
	    continue;

	/*
	 * Something was removed on a file system that shares its free space
	 * with this one.  Ask this one again before more goes: with a large
	 * block size it can have more free now than the sum says.  The sum
	 * stays when that is more, as ZFS shows freed space late, or when
	 * the file system does not answer.  As after a removal below, this is
	 * not done for dirsize and maxsize.
	 */
	if (part->filesys->credited && !NotForReal &&
			part->expmethod != EXM_DIRSIZE && !part->maxsize &&
			(part->minfree || part->minfreefiles)) {
	    spacefree = freeSpaceOn(part->partname, 0, &freefiles);
	    if (part->filesys->fsfree != SPACE_UNKNOWN &&
			part->filesys->fsfree < spacefree)
		part->filesys->fsfree = spacefree;
	    if (part->filesys->fsfreefiles >= 0 &&
			part->filesys->fsfreefiles < freefiles)
		part->filesys->fsfreefiles = freefiles;
	    part->filesys->credited = 0;
	}
	spacefree = part->filesys->fsfree;
	freefiles = part->filesys->fsfreefiles;
#if 0
	/*
	 * XXX We don't need to do this because it has already been done
	 * as part of the directory scan and we do it after removing
	 * each directory
	 */
	if (part->expmethod == EXM_SYNC && part->minfree) {
	    spacefree = freeSpaceOn(part->partname, 1, &freefiles);
	}
#endif
	if (VerboseOpt) {
	    printf("Checking %s on %s\n", SpoolEntries[i]->dirname,
							part->partname);
	    if (part->maxsize)
		printf("\tsize=%s/%s\n", ftos(part->object->partsize),
						ftos(part->maxsize));
	    if (part->keeptime)
		printf("\tkeeptime=%u/%lu secs\n", (int)part->age, part->keeptime);
	    if (part->minfree)
		printf("\tfreespace=%s/%s\n", ftos(spacefree),
						ftos(part->minfree));
	    if (part->minfreefiles)
		printf("\tfreefiles=%ld/%ld\n", freefiles, part->minfreefiles);
	    printf("\texpire method %s",
			(part->expmethod == EXM_SYNC) ? "sync" : "dirsize");

	}
	/*
	 * A failed statfs() leaves the free space unknown: that is not
	 * "full", and must not make dexpire remove directories down to the
	 * newest one.  The limits on size and age still apply.  So does a
	 * file system without a fixed number of inodes (btrfs): its free
	 * files are unknown, while its free space is known.
	 */
	if ((part->minfree && spacefree == SPACE_UNKNOWN) ||
				(part->minfreefiles && freefiles < 0)) {
	    if (!part->filesys->fswarned) {
		if (spacefree == SPACE_UNKNOWN)
		    fprintf(stderr, "dexpire: free space of %s is unknown: not expiring for minfree there\n", part->partname);
		else
		    fprintf(stderr, "dexpire: %s reports no inode count: not expiring for minfreefiles there\n", part->partname);
		part->filesys->fswarned = 1;
	    }
	}
	if (part->minfree && spacefree != SPACE_UNKNOWN && spacefree < part->minfree)
	    spaceok = 0;
	if (part->minfreefiles && freefiles >= 0 && freefiles < part->minfreefiles)
	    filesok = 0;
	/*
	 * maxsize is the limit of the whole spool object, so with spooldirs
	 * the size of all its N.xx directories together counts.  The free
	 * space and files above are those of the file system of this N.xx.
	 */
	if (part->maxsize && part->object->partsize > part->maxsize)
	    sizeok = 0;
	if (part->keeptime && part->age > part->keeptime)
	    ageok = 0;
	if (spaceok && sizeok && ageok && filesok) {
	    part->spaceok = 1;
	    if (VerboseOpt)
		printf("\t\t: ok\n");
	    continue;
	}
	if (VerboseOpt) {
	    printf("\t\t: need attention ");
	    if (!spaceok)
		printf("(freespace < minfree) ");
	    if (!filesok)
		printf("(files < minfiles) ");
	    if (!sizeok)
		printf("(size > maxsize) ");
	    if (!ageok)
		printf("(age > keeptime) ");
	    printf("\n");
	}
	if (DebugOpt > 1)
	    printPartition(part);

	/*
	 * Never remove a spool object's newest directory: diablo is (or
	 * may soon be) writing into it, and removing it under a running
	 * diablo loses articles.  With a large minfree, and file systems
	 * that report freed space late (ZFS), expiring could otherwise go
	 * down to the newest directory.
	 */
	{
	    for (j = i + 1; j < entryIdx; ++j) {
		if (SpoolEntries[j]->partn == part)
		    break;
	    }
	    if (j == entryIdx) {
		printf("Keeping %s%s: the newest directory of this spool, still in use (the limits above can't be met by expiring)\n",
		    part->partname, SpoolEntries[i]->dirname);
		part->spaceok = 1;	/* nothing more to remove here */
		continue;
	    }
	}

	/*
	 * XXX We should probably include the size of the dir in remsize
	 */
	{
	    int gone = 0;

	    c = removeDirectory(part->partname, SpoolEntries[i]->dirname,
					&count, &ccount, &remsize, &remdisk, &gone);
	    tremsize += remsize;
	    if (gone) {
		++dircount;
		allclean = 0;
		SpoolEntries[i]->removed = 1;
		if (HistoryUpdateOpt != 0)
		    UpdateHistory = 1;
	    } else {
		/*
		 * Still there: its history entries stay as they are, and this
		 * is no progress (allclean stays as it is), or the spool would
		 * be scanned again and again for a directory that cannot go.
		 */
		fprintf(stderr, "dexpire: %s%s was not removed; its history entries are kept\n",
					part->partname, SpoolEntries[i]->dirname);
	    }
	}
	if (part->filesys->fsfree != SPACE_UNKNOWN)
	    part->filesys->fsfree += remsize;
	if (part->filesys->fsfreefiles >= 0)
	    part->filesys->fsfreefiles += c;
	if (part->expmethod == EXM_DIRSIZE || part->maxsize) {
	    double size = remsize;

	    /*
	     * The scan counts the directory itself too, remsize only the
	     * files removed.  With N.xx directories a removed one takes all
	     * that the scan counted for it out of the total: what stayed in
	     * it could cost one more directory in another N.xx.  Without
	     * them the count is what it has always been.
	     */
	    if (part->object->nxx && SpoolEntries[i]->removed)
		size = SpoolEntries[i]->dirsize;
	    SpoolEntries[i]->dirsize = remsize;
	    part->partsize -= size;
	    if (part->object != part)
		part->object->partsize -= size;
	} else if (!NotForReal && (part->minfree || part->minfreefiles)) {
	    part->filesys->fsfree = freeSpaceOn(part->partname, 1,
					&part->filesys->fsfreefiles);
	    /*
	     * ZFS shows the space of a removed file as free some seconds
	     * later.  Count it as free until then, or all directories but
	     * the newest go.  The next pass asks the file system again.
	     */
	    if (part->filesys->fsfree != SPACE_UNKNOWN &&
			part->filesys->fsfree < spacefree + remdisk)
		part->filesys->fsfree = spacefree + remdisk;
	}
	/*
	 * What was removed is free for the file systems that share their free
	 * space with this one, too.  Should it be another disk after all (see
	 * sameFreeSpace()), the next pass must see it: one follows also when
	 * only files are gone, as a full ZFS dataset can refuse the rename of
	 * their directory.  That ends, as no new files come into an old one.
	 */
	for (fs = FileSystems; fs != NULL && c > 0; fs = fs->next) {
	    if (fs == part->filesys || fs->space != part->filesys->space)
		continue;
	    if (fs->fsfree != SPACE_UNKNOWN)
		fs->fsfree += remdisk;
	    if (fs->fsfreefiles >= 0)
		fs->fsfreefiles += c;
	    fs->credited = 1;
	    allclean = 0;
	}
	/*
	 * j is the next directory of this spool (found above).  The next
	 * entry of the sorted list may belong to another spool.
	 */
	part->age = TimeNow - getAge(SpoolEntries[j]->dirname);
	if (VerboseOpt) {
	    if (part->expmethod == EXM_DIRSIZE || part->maxsize)
		printf("     Removed %s (used: %s free: %s age: %s)\n",
					ftos(remsize),
					ftos(part->object->partsize),
					ftos(part->filesys->fsfree),
					dtlenstr(part->age));
	    else if (part->minfree)
		printf("     Removed %s (free: %s age: %s)\n",
					ftos(remsize),
					ftos(part->filesys->fsfree),
					dtlenstr(part->age));
	    else if (part->minfreefiles)
		printf("     Removed %ld (freefiles: %ld age: %s)\n",
					c,
					part->filesys->fsfreefiles,
					dtlenstr(part->age));
	    else 
		printf("     Removed %s (age: %s)\n",
					ftos(remsize),
					dtlenstr(part->age));
	}
    }
    printf("%d files %s (%d directories) removed", count,
						ftos(tremsize), dircount);
    if (ccount)
	printf(", and %d core files removed!", ccount);
    printf("\n");
    fflush(stdout);
    return(allclean);
}

void
printPartition(Partition *p)
{
    printf("partname: %s\n", p->partname);
    printf("size: %s\n", ftos(p->partsize));
    printf("minfree: %s\n", ftos(p->minfree));
    printf("spaceok: %d\n", p->spaceok);
    printf("maxsize: %s\n", ftos(p->maxsize));
    printf("keeptime: %s\n", dtlenstr(p->keeptime));
    printf("age: %s\n", dtlenstr(p->age));
    printf("free: %s\n", ftos(p->filesys->fsfree));
    printf("freefiles: %ld\n", p->filesys->fsfreefiles);
}

/*
 * scanDirectory(): Scan a Diablo spool directory and act according to
 *    the type of partition/directory/file found:
 *
 *	P.01 		= A spool partition (dexpire.ctl Sn option)
 *	N.00 		= A spool partition (DiabloSpoolDirs)
 *	D.00f49e76	= A spool directory (gets renamed to A.*)
 *	A.00f49e76	= A spool directory that can be removed
 *	B.051b		= A spool file
 *
 * All spool directories on partitions that need clearing are stored
 * in the array "SpoolEntries[]"
 */
void
scanDirectory(Partition *scanpart)
{
    DIR *dir;
    den_t *den;
 
    /*
     * Check to see if this directory/partition actually needs
     * to be cleaned up. If we aren't updating history, we don't
     * bother checking the partition.
     *
     */

    if (DebugOpt > 1)
	printf("Scanning directory: %s\n", scanpart->partname);

    /*
     * A directory that cannot be read is not an empty one: the history
     * update keeps only the records of the directories it has seen, and
     * would mark every article stored below it expired.  One that is
     * gone (ENOENT, ENOTDIR) is empty: its articles are gone too.
     */
    if ((dir = opendir(scanpart->partname)) == NULL) {
	if (errno == ENOENT || errno == ENOTDIR) {
	    fprintf(stderr, "Unable to scan directory: %s (%s)\n",
				scanpart->partname, strerror(errno));
	    return;
	}
	fprintf(stderr, "Unable to scan directory: %s (%s): its history records are not updated in this run\n",
				scanpart->partname, strerror(errno));
	scanFailed(scanpart);
	return;
    }
    {
	/* readdir() returns NULL at the end and on an error: errno tells */
	while ((errno = 0, den = readdir(dir)) != NULL) {
	    if (den->d_name[1] != '.' || (strcmp(den->d_name, "..") == 0))
		continue;
	    switch (den->d_name[0]) {
	    case 'N':
		{
		Partition *p = malloc(sizeof(Partition));
		
		    p->partname = (char *)malloc(strlen(scanpart->partname) +
						strlen(den->d_name) + 2);
		    sprintf(p->partname, "%s%s/", scanpart->partname,
						den->d_name);
		    p->partsize = 0;
		    p->age = 0;
		    p->spaceok = 0;
		    p->unsure = unsurePart(p->partname, 0);
		    p->spoolnum = scanpart->spoolnum;
		    p->object = scanpart->object;
		    p->nxx = 0;
		    scanpart->nxx = 1;
		    p->keeptime = scanpart->keeptime;
		    p->maxsize = scanpart->maxsize;
		    p->minfree = scanpart->minfree;
		    p->minfreefiles = scanpart->minfreefiles;
		    p->filesys = findFileSys(p->partname);
		    p->expmethod = scanpart->expmethod;
		    p->next = scanpart->next;
		    scanpart->next = p;
		    scanDirectory(p);
		    scanpart->partsize += p->partsize;
		    if (p->age > scanpart->age)
			scanpart->age = p->age;
		    break;
		}
	    case 'B':
		fprintf(stderr, "Skipping unexpected spool file %s%s\n",
					scanpart->partname, den->d_name);
		break;
	    case 'A':
		removeDirectory(scanpart->partname, den->d_name, NULL, NULL, NULL, NULL, NULL);
		break;
	    case 'D':
		/*
		 * A spool directory is D.<8 hex digits> (lib/spool.c).
		 * Any other D.* name has no time: getAge() gave 0 for it,
		 * the spool then looked decades old and keeptime removed
		 * real directories that were not due, the newest included.
		 */
		if (strlen(den->d_name) != 10 ||
			strspn(den->d_name + 2, "0123456789abcdef") != 8) {
		    fprintf(stderr, "Skipping unexpected spool entry %s%s\n",
					scanpart->partname, den->d_name);
		    break;
		}
		/*
		 * And it is a directory.  A file with such a name would
		 * count as a directory of the spool, and as the newest one
		 * when it sorts last: the newest real directory then lost
		 * its protection.  stat() follows a symbolic link, as the
		 * chdir() of the size scan and of the removal do.
		 *
		 * An entry that went away meanwhile (ENOENT) is skipped.  One
		 * that cannot be stat()ed otherwise may be a real directory:
		 * left out of the list, the history update would take its
		 * articles as gone and expire them.  It stays in the list,
		 * and nothing of this spool is removed in this run, as we
		 * cannot tell which of its directories is the newest.
		 */
		{
		    char dpath[PATH_MAX];
		    struct stat dst;

		    snprintf(dpath, sizeof(dpath), "%s%s", scanpart->partname,
								den->d_name);
		    if (stat(dpath, &dst) != 0) {
			if (errno == ENOENT)
			    break;
			fprintf(stderr, "dexpire: cannot tell what spool entry %s is (%s): nothing removed from %s in this run\n",
					dpath, strerror(errno), scanpart->partname);
			scanpart->unsure = unsurePart(scanpart->partname, 1);
		    } else if (!S_ISDIR(dst.st_mode)) {
			fprintf(stderr, "Skipping spool entry %s: not a directory\n", dpath);
			break;
		    }
		}
		if (entryIdx == entryMax) {
		    entryMax = entryMax * 2;
		    SpoolEntries = realloc(SpoolEntries, entryMax * sizeof(SpoolEnt *));
		    if (!SpoolEntries) {
			fprintf(stderr, "unable to realloc in scan for queue dirs\n");
			exit(1);
		    }
		}
		SpoolEntries[entryIdx] = malloc(sizeof(SpoolEnt));
		if (!SpoolEntries[entryIdx]) {
		    fprintf(stderr, "unable to malloc in scan for queue dirs\n");
		    exit(1);
		}

		SpoolEntries[entryIdx]->partn = scanpart;
		SpoolEntries[entryIdx]->removed = 0;
		SpoolEntries[entryIdx]->dirsize = 0.0;
		SpoolEntries[entryIdx]->dirname = strdup(den->d_name);

		if (scanpart->expmethod == EXM_DIRSIZE || scanpart->maxsize) {
		    SpoolEntries[entryIdx]->dirsize =
				findSize(scanpart->partname, den->d_name);
		    scanpart->partsize += SpoolEntries[entryIdx]->dirsize;
		}
		{
		    time_t t;
		    t = getAge(den->d_name);
		    if ((TimeNow - t) > scanpart->age)
			scanpart->age = TimeNow - t;
		}
		if (DebugOpt > 2)
		    printf("ADD DIR %s%s dirsize=%s age=%u partsize=%s\n",
				scanpart->partname,
				den->d_name,
				ftos(SpoolEntries[entryIdx]->dirsize),
				(int)scanpart->age,
				ftos(scanpart->partsize));
		++entryIdx;
		break;
	    case 'P':
		/* Skip spool object names */
		break;
	    default:
		printf("Skipping unknown file/dir: %s%s\n",
					scanpart->partname, den->d_name);
	    }
	}
	if (errno != 0 && errno != ENOENT && errno != ENOTDIR) {
	    /*
	     * The list is not complete: the newest directory is not known.
	     * Nothing more is removed from it or from the directories below
	     * it (cleanupDirectories), and their records are left alone.
	     */
	    fprintf(stderr, "dexpire: error reading spool directory %s (%s): nothing more removed from it and its history records not updated in this run\n",
				scanpart->partname, strerror(errno));
	    scanpart->unsure = unsurePart(scanpart->partname, 1);
	    scanFailed(scanpart);
	}
    }
    closedir(dir);
}

/*
 * underUnsure() - whether partname lies below a directory that could not be
 * classified or read in full in this run (an N.xx listed before a readdir()
 * error of its spool directory): its records are left alone, so nothing may
 * be removed from it either.  Partition names end in '/'.
 */
static int
underUnsure(const char *partname)
{
    int i;

    for (i = 0; i < UnsureCount; ++i) {
	size_t l = strlen(UnsureParts[i]);

	if (strncmp(partname, UnsureParts[i], l) == 0 && partname[l] != 0)
	    return(1);
    }
    return(0);
}

/*
 * scanFailed() - the directory of partition p could not be read (in full):
 * the history update must leave the records of the articles below it alone.
 * They are found by spool number and by the name the history update gives
 * the directory (the part below the spool home, or the absolute path).
 */
static void
scanFailed(const Partition *p)
{
    const char *shome = PatExpand(SpoolHomePat);
    size_t shl = strlen(shome);
    size_t pl = strlen(p->partname);
    const char *name = p->partname;
    uint16 *ns;
    char **np;

    while (shl > 0 && shome[shl - 1] == '/')
	--shl;
    if (pl > shl && strncmp(name, shome, shl) == 0 && name[shl] == '/')
	name += shl + 1;
    ns = realloc(ScanFailSpool, (ScanFailCount + 1) * sizeof(uint16));
    if (ns != NULL)
	ScanFailSpool = ns;
    np = realloc(ScanFailPath, (ScanFailCount + 1) * sizeof(char *));
    if (np != NULL)
	ScanFailPath = np;
    if (ns == NULL || np == NULL ||
			(ScanFailPath[ScanFailCount] = strdup(name)) == NULL) {
	fprintf(stderr, "unable to malloc in scan for queue dirs\n");
	exit(1);
    }
    ScanFailSpool[ScanFailCount++] = p->spoolnum;
}

/*
 * inFailedDir() - whether path (as ArticleFileName(ARTFILE_DIR_REL) gives
 * it) of spool spoolnum lies below a directory that could not be read
 */
static int
inFailedDir(uint16 spoolnum, const char *path)
{
    int i;

    for (i = 0; i < ScanFailCount; ++i) {
	if (ScanFailSpool[i] == spoolnum &&
		strncmp(path, ScanFailPath[i], strlen(ScanFailPath[i])) == 0)
	    return(1);
    }
    return(0);
}

/*
 * inEmptySpool() - whether spool spoolnum, which has a record in the history,
 * has no D.* directory at all.  dexpire always leaves the newest one, so it
 * has not done that: the disk may not be mounted.  Said once in a run, and
 * the exit status is 1.  When a directory of the spool could not be read, it
 * is not known to be empty: the records stay all the same, and the message
 * says what is known.
 */
static int
inEmptySpool(uint16 spoolnum)
{
    Partition *p;

    if (spoolnum >= MAX_SPOOL_OBJECTS || !SpoolEmpty[spoolnum])
	return(0);
    if (!SpoolEmptySaid[spoolnum]) {
	for (p = Partitions; p != NULL; p = p->next) {
	    if (p->spoolnum == spoolnum && p->object == p)
		break;
	}
	if (SpoolEmpty[spoolnum] == 2)
	    fprintf(stderr, "dexpire: spool %d (%s): a directory of this spool could not be read, and no spool directory was found in the rest.  The history has articles for this spool.  dexpire did not change them.\n",
		spoolnum, (p != NULL) ? p->partname : "");
	else
	    fprintf(stderr, "dexpire: spool %d (%s) is empty.  The history has articles for this spool.  dexpire did not change them.  Check that its disk is mounted.  If you emptied the spool yourself, run: dexpire -a -h1 -S %d\n",
		spoolnum, (p != NULL) ? p->partname : "", spoolnum);
	SpoolEmptySaid[spoolnum] = 1;
	ExitStatus = 1;
    }
    return(1);
}

/*
 * unsurePart() - whether a D.* entry of the spool directory partname could
 * not be classified in this run; with add it now has one.  The partitions
 * are made again for every pass, and a later pass whose stat() works must
 * not remove what the first one left alone: the run said "nothing".
 */
static int
unsurePart(const char *partname, int add)
{
    int i;

    for (i = 0; i < UnsureCount; ++i) {
	if (strcmp(UnsureParts[i], partname) == 0)
	    return(1);
    }
    if (add) {
	char **n = realloc(UnsureParts, (UnsureCount + 1) * sizeof(char *));

	if (n == NULL || (n[UnsureCount] = strdup(partname)) == NULL) {
	    fprintf(stderr, "unable to malloc in scan for queue dirs\n");
	    exit(1);
	}
	UnsureParts = n;
	++UnsureCount;
    }
    return(add);
}

/*
 * Find the size of a spool directory (in MB)
 */
double
findSize(char *pathname, char *dirname)
{
    char p[PATH_MAX];
    char f[PATH_MAX];
    DIR *dir;
    den_t *den;
    double size = 0;
    struct stat sb;
    int n;

    n = snprintf(p, sizeof(p), "%s%s", pathname, dirname);
    if (n < 0 || (size_t)n >= sizeof(p)) {
	fprintf(stderr, "Skipping overlong directory pathname: %s%s\n", pathname, dirname);
	return(0);
    }
    if ((dir = opendir(p)) == NULL) {
	fprintf(stderr, "Unable to find size of directory: %s (%s)\n",
					p, strerror(errno));
	return(0);
    }
    while ((den = readdir(dir)) != NULL) {
	if (strcmp(den->d_name, "..") == 0)
	    continue;
	n = snprintf(f, sizeof(f), "%s/%s", p, den->d_name);
	if (n < 0 || (size_t)n >= sizeof(f)) {
	    fprintf(stderr, "Skipping overlong file pathname: %s/%s\n", p, den->d_name);
	    continue;
	}
	if (stat(f, &sb) == 0)
	    size += sb.st_size;
    }
    closedir(dir);
    return(size);
}

/*
 * A running dhisexpire marks the history dead and renames a new file over
 * HistoryFile.  HistoryFd then names the old inode (the .bak), so a
 * setExpired write would land there, not in the live history.  Detect that
 * the path no longer names the open inode.
 */
static int
historySwapped(void)
{
    struct stat a;
    struct stat b;

    if (fstat(HistoryFd, &a) != 0 || stat(HistoryFile, &b) != 0)
	return(1);	/* cannot tell: do not write to a possibly-stale file */
    return(a.st_dev != b.st_dev || a.st_ino != b.st_ino);
}

/*
 * flushExpList() - write the hashes of ExpListBuf to the list of -o.  When
 *		    that fails, say so and go on without the list: dexpire
 *		    ends with status 1.  Half a hash at the end is cut off:
 *		    dexpireover would read all hashes added later wrongly
 *		    (D-795).  Under a lock on the list: a dexpire for other
 *		    spools (-S) may add to it at the same time.
 */
static void
flushExpList(void)
{
    int bytes = ExpListCount * (int)sizeof(hash_t);
    int locked;
    struct stat st;

    ExpListCount = 0;
    if (ExpListFd < 0 || bytes == 0)
	return;
    locked = (xflock(ExpListFd, XLOCK_EX) == 0);
    if (locked && WriteAll(ExpListFd, ExpListBuf, bytes) == 0) {
	xflock(ExpListFd, XLOCK_UN);
	return;
    }
    fprintf(stderr, "Error writing %s: %s: articles expired by this run are missing in it\n",
	PatDbExpand(DExpireOverListPat), strerror(errno));
    ExitStatus = 1;
    if (locked && fstat(ExpListFd, &st) == 0 && st.st_size % (off_t)sizeof(hash_t) != 0 &&
	ftruncate(ExpListFd, st.st_size - st.st_size % (off_t)sizeof(hash_t)) < 0)
	fprintf(stderr, "Error truncating %s: %s\n",
	    PatDbExpand(DExpireOverListPat), strerror(errno));
    close(ExpListFd);			/* and the lock */
    ExpListFd = -1;
}

static void
replacedExit(void)
{
    flushExpList();
    fprintf(stderr,
	"history %s was replaced (by dhisexpire) during the scan; run dexpire again%s\n",
	HistoryFile, (NotForReal || TestOpt || UnexpireOpt || HistoryUpdateOpt == 2) ? "" :
	", with -c0 -h1 added, to expire the removed articles in the new history");
    exit(1);
}

/*
 * Set or clear the expired flag of the record at pos from the flags on
 * disk now, under its hash chain lock as lib/history.c updates records.
 * h is the copy read before the spool scan.
 */
static int
setExpired(const HistHead *hh, off_t pos, const History *h, int expired)
{
    off_t chainlock = hh->headSize + (off_t)((h->hv.h1 ^ h->hv.h2) &
	(hh->hashSize - 1)) * HistSlotSize(hh->version);
    History cur;
    unsigned char raw[sizeof(History)];
    ssize_t n;
    int error = 0;

    if (hflock(HistoryFd, chainlock, XLOCK_EX) < 0)
	return(-1);
    n = pread(HistoryFd, raw, hh->henSize, pos);
    if (n == hh->henSize)
	HistoryDecode(&cur, raw, hh->version);
    /* a record moved since the spool scan (dcancel -s) is left alone */
    if (n == hh->henSize && cur.hv.h1 == h->hv.h1 && cur.hv.h2 == h->hv.h2 &&
	cur.iter == h->iter && cur.boffset == h->boffset) {
	if (expired)
	    cur.exp |= EXPF_EXPIRED;
	else
	    cur.exp &= ~EXPF_EXPIRED;
	n = pwrite(HistoryFd, &cur.exp, sizeof(cur.exp),
	    pos + HistExpOffset(hh->version));
	if (n != sizeof(cur.exp))
	    error = (n < 0) ? errno : EIO;
    } else if (n != hh->henSize) {
	error = (n < 0) ? errno : EIO;
    }
    if (hflock(HistoryFd, chainlock, XLOCK_UN) < 0 && error == 0)
	error = errno;
    errno = error;
    return(error ? -1 : 0);
}

long long
updateHistory(void)
{
    long long countExp = 0;
    long long numEnt = 0;
    off_t countEnt = 0;
    off_t countTestSpool = 0;
    off_t countTestHistory = 0;
    off_t countTestExpired = 0;
    off_t countTestValid = 0;
    int lastPerc = 0;
    char path[PATH_MAX];
    int i;
    char spoolHome[PATH_MAX];
    int spoolHomeLen;
    off_t npos = -1;
    off_t bpos = -1;
    History entry, *h = &entry;

    /*
     * Write expired article msgid hashes to a file if requested.  Not
     * with -n: dexpireover -o would expire the overview of articles that
     * are still in the history.
     */

    if (WriteHashesToFileOpt == 1 && !NotForReal) {
	const char *filename = PatDbExpand(DExpireOverListPat);

	ExpListFd = open(filename, O_WRONLY|O_APPEND|O_CREAT, 0640);
	if (ExpListFd < 0) {		/* expire anyway, without the list */
	    fprintf(stderr, "Error opening %s: %s\n", filename,
						      strerror(errno));
	    ExitStatus = 1;
	}
    }

    /*
     * scan all directories in the spool.   Expire history records by
     * directory.  We can't expire history records by file anymore 
     * because 'reader mode' expire may create new files with 'old' gmt
     * times.
     */

    if (VerboseOpt) {
	printf("Scanning history with %d directory entries ....\n", entryIdx);
	fflush(stdout);
    }

    /*
     * Only the directories of this pass: a directory listed by an earlier
     * pass and removed in this one must not keep its records unexpired.
     */
    freeNodes();

    snprintf(spoolHome, sizeof(spoolHome), "%s", PatExpand(SpoolHomePat));
    spoolHomeLen = strlen(spoolHome);
    /*
     * "/news/spool/" is the same spool home: the spool paths have no slash.
     * path_spool "/" becomes "", as in lib/spool.c (GetSpoolPath()).
     */
    while (spoolHomeLen > 0 && spoolHome[spoolHomeLen - 1] == '/')
	spoolHome[--spoolHomeLen] = 0;

    for (i = 0; i < entryIdx; ++i) {
	int partnameLen;

	if (SpoolEntries[i]->removed)
	    continue;

	partnameLen = strlen(SpoolEntries[i]->partn->partname);

	/* If partname has a "/news/spool/news/" prefix, strip it off */
	if (partnameLen > spoolHomeLen &&
	    strncmp(SpoolEntries[i]->partn->partname, spoolHome,
		    spoolHomeLen) == 0 &&
	    SpoolEntries[i]->partn->partname[spoolHomeLen] == '/'
	    ) {
	    snprintf(path, sizeof(path), "%s%s",
		     SpoolEntries[i]->partn->partname + spoolHomeLen + 1,
		     SpoolEntries[i]->dirname);
	} else {
	    /* No "/news/spool/news/" prefix; go for absolute path */
	    snprintf(path, sizeof(path), "%s%s",
					SpoolEntries[i]->partn->partname,
					SpoolEntries[i]->dirname);
	}

	if (DebugOpt > 1)
	    printf("NODEPATH: %s\n", path);
	(void)findNode(path, 1);
    }

    /*
     * Scan history file and update the expiration
     *
     * The history file was opened before the spool scan to make sure
     * we get the right history file at this point and that we know
     * where the end of the file is before the spool entry hash is built
     */

    {
	int n;
	HistHead hh;
	unsigned char hist[65536 * 28];

	/*
	 * Not while dhisexpire copies the history: a record marked after
	 * its copy would be live in the new one (D-269).
	 */
	if (!NotForReal && !TestOpt && (UnexpireOpt || HistoryUpdateOpt != 2)) {
	    if (HistoryUpdateLock(HistoryFd, HistoryFile) < 0) {
		fprintf(stderr, "Unable to lock history(%s): %s\n",
						HistoryFile, strerror(errno));
		exit(1);
	    }
	    if (historySwapped())
		replacedExit();
	}
	if ((n = read(HistoryFd, &hh, sizeof(hh))) != sizeof(hh)) {
	    if (n == -1)
		fprintf(stderr, "Unable to read history header from %s (%s)\n",
						HistoryFile, strerror(errno));
	    else 
		fprintf(stderr, "Read %d bytes from history %s, expected %d\n",
					n, HistoryFile, (int)sizeof(hh));

	    exit(1);
	}
	if (hh.hmagic == HDEADMAGIC) {
	    fprintf(stderr, "history %s is marked dead, as dhisexpire without -a leaves it: see dhisexpire -u\n", HistoryFile);
	    exit(1);
	}
	if (!HistHeadMagicOK(&hh)) {
	    fprintf(stderr, "corrupted history file or old version of history file: %x : %x\n", hh.hmagic, HLIVEMAGIC(&hh));
	    exit(1);
	}
	if (hh.version > HVERSION || hh.henSize != HistRecSize(hh.version)) {
	    fprintf(stderr, "wrong dhistory file version (%d), expected %d\n",
		hh.version,
		HVERSION
	    );
	    exit(1);
	}
	if (hh.hashSize == 0 || (hh.hashSize & (hh.hashSize - 1)) != 0) {
	    fprintf(stderr, "corrupted history file: hash size %u\n",
		(unsigned)hh.hashSize);
	    exit(1);
	}

	npos = lseek(HistoryFd, hh.headSize + (off_t)hh.hashSize * HistSlotSize(hh.version), 0);
	if (npos < 0 || npos > HistoryEnd) {
	    fprintf(stderr, "invalid history table size\n");
	    exit(1);
	}
	numEnt = (HistoryEnd - npos) / hh.henSize;
	if (VerboseOpt) {
	    printf("History contains %lld entries ....\n", numEnt);
	    fflush(stdout);
	}

	while ((n = HistoryReadRecords(HistoryFd, hist, sizeof(hist), hh.henSize)) > 0) {
	    int i;

	    /*
	     * Stop as soon as the open history is no longer the live file:
	     * every setExpired write below would go to the dead .bak.  The
	     * next dexpire run opens the new file and repairs the flags.
	     */
	    if (historySwapped())
		replacedExit();

	    bpos = npos;
	    npos += n;
	    n /= hh.henSize;

	    for (i = 0; i < n; ++i) {
		/*
		 * Don't scan beyond the stored history position
		 */
		if (bpos + (off_t)i * hh.henSize >= HistoryEnd)
		    break;

		countEnt++;
		if (VerboseOpt && numEnt > 0 &&
				countEnt * 100 / numEnt >= lastPerc + 10) {
		    lastPerc = countEnt * 100 / numEnt;
		    printf("\t%-10lld of %-10lld (%d%%) complete  %lld  %lld   \n",
					(long long)countEnt, numEnt, lastPerc,
					(long long)bpos, countExp);
		    fflush(stdout);
		}

		HistoryDecode(h, hist + i * hh.henSize, hh.version);
		path[0] = 0;

		if (TestOpt) {
		    int res;

		    ArticleFileName(path, sizeof(path), h, ARTFILE_DIR_REL);
		    res = findNode(path, 0);

		    if (res == 0) {
			if (H_EXPIRED(h->exp)) {
			    countTestSpool++;
			    printf("%08x.%08x expired @%lld (index=%lld) but on spool (%s)\n",
				h->hv.h1, h->hv.h2,
				(long long)(bpos + (off_t)i * hh.henSize),
				(long long)countEnt, path);
			    findNode(path, 0);
			} else {
			    countTestValid++;
			}
		    } else {
			if (H_EXPIRED(h->exp)) {
			    countTestExpired++;
			} else {
			    countTestHistory++;
			    printf("%08x.%08x not expired @%lld (index=%llu) and not on spool (%s)\n",
				h->hv.h1, h->hv.h2,
				(long long)(bpos + (off_t)i * hh.henSize),
				(long long)countEnt, path);
			}
		    }
		    continue;
		}

		/*
		 * skip if the article has already expired or if it
		 * is a new article that we may not have scanned, or
		 * if it is an expansion slot.
		 */

		if (SinglePart != NULL && *SinglePart != H_SPOOL(h->exp))
		    continue;
		if (!UnexpireOpt && H_EXPIRED(h->exp))
		    continue;
		if (UnexpireOpt && !H_EXPIRED(h->exp))
		    continue;
		if (h->hv.h1 == 0 && h->hv.h2 == 0)
		    continue;

		if (!UnexpireOpt) {
		    ArticleFileName(path, sizeof(path), h, ARTFILE_DIR_REL);
		    if (ScanFailCount > 0 &&
				inFailedDir(H_SPOOL(h->exp), path))
			continue;
		    /*
		     * diablo writes 100 + the spool number for an article it
		     * stores.  A record without that, size and offset is one
		     * of an article it never stored (dontstore, refused): no
		     * file is missing for it, so it expires as before (after
		     * -u, for one).
		     */
		    if ((H_NOFLAGS(h->exp) != 0 || h->bsize != 0 ||
				h->boffset != 0) && inEmptySpool(H_SPOOL(h->exp)))
			continue;
		}

		if (UnexpireOpt || findNode(path, 0) < 0) {
		    if (!UnexpireOpt && VerboseOpt > 1) {
			printf("Unable to find path %s (%08x.%08x), %s history record\n",
			    path,
			    h->hv.h1, h->hv.h2,
			    ((HistoryUpdateOpt != 2) ? "expiring" : "would expire")
			);
		    }
		    if (UnexpireOpt || HistoryUpdateOpt != 2) {
			if (!NotForReal && setExpired(&hh,
			    bpos + (off_t)i * hh.henSize, h, !UnexpireOpt) < 0) {
			    fprintf(stderr, "history write failed: %s\n",
							strerror(errno));
			    ExitStatus = 1;
			}

			if (ExpListFd >= 0) {
			    ExpListBuf[ExpListCount++] = h->hv;
			    if (ExpListCount == (int)arysize(ExpListBuf))
				flushExpList();
			}
		    }
		    ++countExp;
		}
	    }
	}
	if (n < 0) {
	    HistoryReadFailed = 1;
	    ExitStatus = 1;
	    fprintf(stderr, "dexpire: error reading history %s: %s: the records from offset %lld on were not checked\n",
		HistoryFile, strerror(errno), (long long)npos);
	}
	hflock(HistoryFd, HUPDLOCK, XLOCK_UN);
    }

    flushExpList();
    if (ExpListFd >= 0 && close(ExpListFd) < 0) {
	fprintf(stderr, "Error writing %s: %s: articles expired by this run can be missing in it\n",
	    PatDbExpand(DExpireOverListPat), strerror(errno));
	ExitStatus = 1;
    }
    ExpListFd = -1;

    if (TestOpt) {
	printf("Total entries scanned      : %12lld\n",
				(long long)countEnt);
	printf("Total !expired + on spool  : %12lld\n",
				(long long)countTestValid);
	printf("Total expired + ! on spool : %12lld\n",
				(long long)countTestExpired);
	printf("Total expired + on spool   : %12lld\n",
				(long long)countTestSpool);
	printf("Total !expired + ! on spool: %12lld\n",
				(long long)countTestHistory);
    }
    return(countExp);
}

typedef struct ENode {
    struct ENode *no_Next;
    char	*no_Path;
} ENode;

#define EHSIZE	16384
#define EHMASK	(EHSIZE - 1)

ENode	*NodeAry[EHSIZE];

/*
 * Find a path in the node array
 * returns:	0 for found
 *		1 for created
 *		-1 for not found
 */
int
findNode(const char *path, int createMe)
{
    unsigned int hv = 0xA4FC3244;
    int i;
    ENode **pnode;
    ENode *node;
    unsigned int index;

    for (i = 0; path[i]; ++i)
	hv = (hv << 5) ^ path[i] ^ (hv >> 23);

    index = (hv ^ (hv >> 16)) & EHMASK;
    for (pnode = &NodeAry[index]; 
	(node = *pnode) != NULL; 
	pnode = &node->no_Next
    ) {
	if (strcmp(path, node->no_Path) == 0)
	    return(0);
    }
    if (createMe) {
	node = malloc(sizeof(ENode) + strlen(path) + 1);
	if (!node) {
	  fprintf(stderr, "unable to malloc in findNode\n");
	  exit(1);
	}
	node->no_Next = NULL;
	node->no_Path = (char *)(node + 1);
	*pnode = node;
	strcpy(node->no_Path, path);
	return(1);
    }
    return(-1);
}

void
freeNodes(void)
{
    int i;

    for (i = 0; i < EHSIZE; ++i) {
	ENode *node;

	while ((node = NodeAry[i]) != NULL) {
	    NodeAry[i] = node->no_Next;
	    free(node);
	}
    }
}

void
dumpNodeTable(void)
{
    int i;

    for (i = 0; i < EHSIZE; ++i) {
	ENode *node;

	node = NodeAry[i];
	while (node != NULL) {
	    printf("NODEent: %d : %s\n", i, node->no_Path);
	    node = node->no_Next;
	}
    }
}

/*
 * sameFreeSpace() - whether two file systems (st_dev differs) report the same
 * free space and the same number of free files.  They are then taken to share
 * them, as the datasets of a ZFS pool do: what is removed on the one is free
 * on the other too, and is counted for both.  Each one still goes by the
 * number that it has reported itself.  The known one is asked before and
 * after the new one, as diablo may be writing meanwhile.
 *
 * The free space may differ by less than one block, as each file system
 * rounds it to its own block size.  Where the number of free files is not
 * known (btrfs), only the free space is left to compare: it must be the same
 * to the byte, and not 0, which every full disk reports.
 *
 * It is a guess, and can be wrong:
 *
 * - A dataset with a quota or a reservation can report another number than
 *   the rest of its pool.  It is then counted for itself, as if it was a disk
 *   of its own, and more may be removed than needed.
 *
 * - Two disks can have the same numbers by chance.  Two datasets of ZFS that
 *   have used up their quotas have: no space and no files are free on them.
 *   A full pool reports just that for all its datasets, and there each one
 *   would give up what the whole pool is short of.  So these are taken for
 *   one as well.  When they are not, too little is removed in this pass.
 *   Each pass asks again and adds only what it has removed itself, and there
 *   is another pass after each one that has removed something from them (see
 *   allclean in cleanupDirectories()).  With -O the run can end before that:
 *   the rest is then left to the next run.  -n makes one pass only, and can
 *   tell too few.
 */
static int
sameFreeSpace(const char *known, const char *path)
{
    const char *ask[3];
    double avail[3];
    double block[3];
    long files[3];
    int i;

    ask[0] = ask[2] = known;
    ask[1] = path;
    for (i = 0; i < 3; ++i) {
	struct statfs stmp;

#if USE_SYSV_STATFS
	if (statfs(ask[i], &stmp, sizeof(stmp), 0) != 0)
#else
	if (statfs(ask[i], &stmp) != 0)
#endif
	    return(0);
	avail[i] = stmp.f_bavail * 1.0 * stmp.f_bsize;
	block[i] = stmp.f_bsize;
	/* less than 0: unknown, as in freeSpaceOn() */
	files[i] = (stmp.f_files != 0) ? (long)stmp.f_ffree : -1;
    }
    for (i = 0; i < 3; i += 2) {
	double diff = avail[i] - avail[1];

	if (files[i] < 0 && files[1] < 0) {
	    if (diff == 0.0 && avail[1] > 0.0)
		return(1);
	} else if (files[i] == files[1]) {
	    if (diff < 0.0)
		diff = -diff;
	    if (diff < block[i] || diff < block[1])
		return(1);
	}
    }
    return(0);
}

FileSystem *
findFileSys(char *path)
{
    FileSystem *f;
    FileSystem *pf;
    struct stat sb;

    if (stat(path, &sb) == -1) {
	fprintf(stderr, "Unable to stat %s\n", path);
	exit(1);
    }

    for (f = FileSystems, pf = NULL; f != NULL; pf = f, f = f->next)
	if (sb.st_dev == f->dev)
	    return(f);

    f = (FileSystem *)malloc(sizeof(FileSystem));
    if (pf == NULL)
	FileSystems = f;
    else
	pf->next = f;

    f->dev = sb.st_dev;
    f->fsfree = freeSpaceOn(path, 0, &f->fsfreefiles);
    f->next = 0;
    f->fswarned = 0;
    f->path = path;
    f->space = f;
    f->credited = 0;
    if (DebugOpt > 1)
	printf("ADD FS: %s\n", path);
    for (pf = FileSystems; pf != f; pf = pf->next) {
	if (pf->space == pf && sameFreeSpace(pf->path, path)) {
	    f->space = pf;
	    if (DebugOpt > 1)
		printf("    shares the free space of %s\n", pf->path);
	    break;
	}
    }
    return(f);
}

/*
 * Return a time value (in secs) of a directory name in hex
 * specified as D.xxxxxxxxx, where 'xxxxxxxxx' is (time / 60) in hex
 */
time_t
getAge(char *dirname)
{
    unsigned long long t = 0;

    sscanf(dirname, "D.%llx", &t);
    if (t)
	t = t * 60;
    return(t);
}

/*
 * freeSpaceOn() - return the space free (bytes) in a directory/partition, or
 * SPACE_UNKNOWN when it cannot be found out (*freefiles is then -1).  *freefiles
 * is also -1 when the file system reports no inode count (f_files 0).
 *
 */

double
freeSpaceOn(char *path, int syncit, long *freefiles)
{
    struct statfs stmp;
    double avail;
    static int synccount = 1;

    /* unknown (< 0) until statfs has answered */
    if (freefiles != NULL)
	*freefiles = -1;
    if (DebugOpt)
	printf("Check space on %s\n", path);

    /*
     * This code does not significantly slow dexpire down, but it does give
     * the system sync a chance to update the bitmaps so statfs returns a
     * more accurate value.  Certain filesystems such as FreeBSD and BSDI
     * w/ softupdates are so decoupled and so fast that dexpire might remove 
     * 80% of the spool before statfs() realizes that sufficient free space 
     * remains.
     */
    if (syncit && SoftUpdates > 0 && synccount++ >= SyncInterval) {
	sync();
	sync();
	sleep(SoftUpdates);
	sync();
	synccount = 0;
    }

#if USE_SYSV_STATFS
    if (statfs(path, &stmp, sizeof(stmp), 0) != 0) {
#else
    if (statfs(path, &stmp) != 0) {
#endif
	fprintf(stderr, "dexpire: unable to statfs %s (%s)\n", path,
						strerror(errno));
	return(SPACE_UNKNOWN);	/* callers must not read it as "full" */
    }
    avail = stmp.f_bavail * 1.0 * stmp.f_bsize;
    /*
     * A file system that has no fixed number of inodes (btrfs) reports
     * f_files and f_ffree as 0: the free files are unknown, not none.
     */
    if (freefiles != NULL && stmp.f_files != 0)
	*freefiles = stmp.f_ffree;
    if (DebugOpt)
	printf("Tested fs avail: %s (%ld inodes)\n", ftos(avail), (long)stmp.f_ffree);
    return(avail);
}

void
DumpSpoolEntries(void)
{
    char path[PATH_MAX];
    int i;
    char spoolHome[PATH_MAX];
    int spoolHomeLen;

    snprintf(spoolHome, sizeof(spoolHome), "%s", PatExpand(SpoolHomePat));
    spoolHomeLen = strlen(spoolHome);
    /*
     * "/news/spool/" is the same spool home: the spool paths have no slash.
     * path_spool "/" becomes "", as in lib/spool.c (GetSpoolPath()).
     */
    while (spoolHomeLen > 0 && spoolHome[spoolHomeLen - 1] == '/')
	spoolHome[--spoolHomeLen] = 0;
    printf("List of directories on spool:\n");
    for (i = 0; i < entryIdx; ++i) {
	int partnameLen;

	if (SpoolEntries[i]->removed)
	    continue;

	partnameLen = strlen(SpoolEntries[i]->partn->partname);

	/* If partname has a "/news/spool/news/" prefix, strip it off */
	if (partnameLen > spoolHomeLen &&
	    strncmp(SpoolEntries[i]->partn->partname, spoolHome,
		    spoolHomeLen) == 0 &&
	    SpoolEntries[i]->partn->partname[spoolHomeLen] == '/'
	    ) {
	    snprintf(path, sizeof(path), "%s%s",
		     SpoolEntries[i]->partn->partname + spoolHomeLen + 1,
		     SpoolEntries[i]->dirname);
	} else {
	    /* No "/news/spool/news/" prefix; go for absolute path */
	    snprintf(path, sizeof(path), "%s%s",
					SpoolEntries[i]->partn->partname,
					SpoolEntries[i]->dirname);
	}

	printf("path= %s  dirname=%s  partition=%s  removed=%d  found=%d\n",
		path,
                SpoolEntries[i]->dirname,
                SpoolEntries[i]->partn->partname,
                SpoolEntries[i]->removed,
		findNode(path, 0));
    }
}

