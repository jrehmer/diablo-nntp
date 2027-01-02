
/*
 * LIB/EXPIRE.C
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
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
#include <sys/statvfs.h>        /* god knows if this hack will work */
#define f_bsize f_frsize        /* god knows if this hack will work */
#define fsid_t u_long
#define statfs statvfs
#endif

#if USE_SYS_VFS                 /* this is mainly for linux     */
#include <sys/vfs.h>
#endif

Prototype MetaSpool *MetaSpools;
Prototype void ArticleFileName(char *path, int pathSize, History *h, int opt);
Prototype int SpoolCompressed(uint16 spool);
Prototype char *GetSpoolPath(uint16 spool, int gmt, int opt);
Prototype uint16 GetSpool(const char *msgid, const char *nglist, int size, int arttype, char *label, int *t, int *complvl, uint32 *dirtime);
Prototype void AllocateSpools(time_t t);
Prototype void LoadSpoolCtl(time_t gmt, int force);
Prototype time_t SpoolMTime;	/* mtime of the dspool.ctl that is loaded */
Prototype int GetFirstSpool(uint16 *spoolnum, char **path, double *maxsize, double *minfree, long *minfreefiles, long *keeptime, int *expmethod);
Prototype int GetNextSpool(uint16 *spoolnum, char **path, double *maxsize, double *minfree, long *minfreefiles, long *keeptime, int *expmethod);

SpoolObject *SpoolObjects = NULL;
SpoolObject *CurrentSpoolObject = NULL;
SpoolObject *SpoolObjectMap[MAX_SPOOL_OBJECTS];
MetaSpool *MetaSpools = NULL;
GroupExpire *ExBase = NULL;
MemPool *SPMemPool = NULL;
MemPool *GRMemPool = NULL;

int createSpoolDir(SpoolObject *so, uint32 gmt);
uint16 findSpoolGrp(const char *msgid, GroupList *groups, int size, int ngcount, int arttype, char *label, int *t, int *complvl, uint32 *dirtime);
int findLabel(LabelList *ll, char *label);
void loadSpoolCtl(FILE *fi);
double spaceFreeOn(char *part);
int spoolSizeGb(char *part);
void dumpSpoolConfig(void);
static const char *spoolCtlPath(void);
static size_t spoolHomeLen(const char *shome);
static void stripSlash(char *path);
static void checkValue(const char *cmd, char *arg, const char *const *units, int line);

/*
 * The units that a size and a time in dspool.ctl may have.  bsizektod() and
 * btimetol() go by the first letter only.  The first unit of each list is
 * that of a number alone.
 */
static const char *const SizeUnits[] = {
    "k", "kb", "kib", "kbyte", "kbytes", "kilobyte", "kilobytes",
    "m", "mb", "mib", "mbyte", "mbytes", "megabyte", "megabytes", "meg", "megs",
    "g", "gb", "gib", "gbyte", "gbytes", "gigabyte", "gigabytes", "gig", "gigs",
    "t", "tb", "tib", "tbyte", "tbytes", "terabyte", "terabytes", NULL
};
static const char *const TimeUnits[] = {
    "s", "sec", "secs", "second", "seconds", "m", "min", "mins", "minute", "minutes",
    "h", "hr", "hrs", "hour", "hours", "d", "day", "days", NULL
};
static const char BlankInValue[] = "a value has no blanks in it, and a comment begins with #";

/*
 * spoolCtlPath() - the path of dspool.ctl, in a buffer of its own: logit()
 *		    uses that of PatLibExpand() for the name of the log file,
 *		    before it writes the message.
 */
static const char *
spoolCtlPath(void)
{
    static char path[PATH_MAX];

    return(PatSubst(path, sizeof(path), DSpoolCtlPat, PatExpand(LibHomePat)));
}

/*
 * A spool path may be spelled with a trailing slash (path_spool "/news/spool/"
 * or "path P.01/" in dspool.ctl).  dexpire compares the directory names it
 * builds from a spool's path with those ArticleFileName() builds for the
 * history records, so both must come out the same for either spelling:
 * spool paths are kept without trailing slashes, and the spool home is
 * compared without them (path_spool "/" compares as "": every absolute path
 * is below it).
 */
static size_t
spoolHomeLen(const char *shome)
{
    size_t l = strlen(shome);

    while (l > 0 && shome[l - 1] == '/')
	--l;
    return(l);
}

static void
stripSlash(char *path)
{
    size_t l = strlen(path);

    while (l > 1 && path[l - 1] == '/')
	path[--l] = 0;
}

/*
 * ArticleFileName() - get the absolute path for an article file/dir from
 *			the history entry.
 */

void
ArticleFileName(char *path, int pathSize, History *h, int opt)
{
    char *spool;
    const char *sep;

    spool = GetSpoolPath(H_SPOOL(h->exp), h->gmt, opt);

    if (spool == NULL) {
	strcpy(path, "/dev/null");
	return;
    }
    /* no "//" for a spool path "/": dexpire names it "/D.x" */
    sep = (spool[0] && spool[strlen(spool) - 1] != '/') ? "/" : "";
    switch (opt) {
	case ARTFILE_DIR:
	case ARTFILE_DIR_REL:
		snprintf(path, pathSize, "%s%sD.%08x",
					spool,
					sep,
					h->gmt - h->gmt % 10);
		break;
	case ARTFILE_FILE:
	case ARTFILE_FILE_REL:
		if (h->boffset || h->bsize) {
		    snprintf(path, pathSize, "%s%sD.%08x/B.%04x",
					spool,
					sep,
					h->gmt - h->gmt % 10,
					h->iter);
		} else {
		    snprintf(path, pathSize, "%s%sD.%08x/%08x.%08x.%04x",
					spool,
					sep,
					h->gmt - h->gmt % 10,
					h->hv.h1,
					h->hv.h2,
					h->iter);
    		}
		break;
	default:
		break;
    }
    if (DebugOpt > 4)
	printf("ArticleFileName=%s\n", path);
}

/*
 * Check whether a particular spool is compressed
 *
 * Returns: lvl = compressed spool
 *	    0 = normal spool
 */
int
SpoolCompressed(uint16 spool)
{
    if (spool >= MAX_SPOOL_OBJECTS)
	return(0);
    if (SpoolObjectMap[spool] != NULL &&
				SpoolObjectMap[spool]->so_CompressLvl != -1)
	return(SpoolObjectMap[spool]->so_CompressLvl);
    else
	return(0);
}

/*
 * Get the path to a particular spool
 *
 * Could be:
 *	NULL         : /dev/null
 *	empty string : SpoolHomePat
 *	start with / : absolute path
 *	else	     : absolute path from spool object
 */
char *
GetSpoolPath(uint16 spool, int gmt, int opt)
{
    static char path[PATH_MAX];
    int n;

    if (spool >= MAX_SPOOL_OBJECTS)
	return(NULL);
    if (SpoolObjectMap[spool] != NULL) {
	if (*SpoolObjectMap[spool]->so_Path == '/' ||
			opt == ARTFILE_DIR_REL || opt == ARTFILE_FILE_REL) {
	    n = snprintf(path, sizeof(path), "%s", SpoolObjectMap[spool]->so_Path);
	    if (n < 0 || (size_t)n >= sizeof(path))
		goto path_too_long;
	    if (opt == ARTFILE_DIR_REL || opt == ARTFILE_FILE_REL) {
		const char *shome = PatExpand(SpoolHomePat);
		size_t l = spoolHomeLen(shome);

		/* the spool home, with or without a trailing slash */
		if (strncmp(path, shome, l) == 0 &&
				path[l + strspn(path + l, "/")] == 0)
		    path[0] = 0;
	    }
	} else if (*SpoolObjectMap[spool]->so_Path) {
	    const char *shome = PatExpand(SpoolHomePat);

	    /* the home without trailing slashes: path_spool "/" gives "/P.01" */
	    n = snprintf(path, sizeof(path), "%.*s/%s",
				(int)spoolHomeLen(shome), shome,
				SpoolObjectMap[spool]->so_Path);
	    if (n < 0 || (size_t)n >= sizeof(path))
		goto path_too_long;
	} else {
	    n = snprintf(path, sizeof(path), "%s", PatExpand(SpoolHomePat));
	    if (n < 0 || (size_t)n >= sizeof(path))
		goto path_too_long;
	}
	if (SpoolObjectMap[spool]->so_SpoolDirs > 0) {
	    int l = strlen(path);
	    /* no "//" after a spool path "/": dexpire names it "/N.00/" */
	    n = snprintf(path + l, sizeof(path) - l, "%sN.%02x",
			(l == 0 || path[l - 1] == '/') ? "" : "/",
			(gmt / 10) % SpoolObjectMap[spool]->so_SpoolDirs);
	    if (n < 0 || (size_t)n >= sizeof(path) - l)
		goto path_too_long;
	}
    } else {
	/* not configured (removed from dspool.ctl): ArticleFileName() maps
	 * NULL to /dev/null, "" would give a path relative to the cwd */
	return(NULL);
    }
    return(path);

path_too_long:
    logit(LOG_CRIT, "Spool %u pathname exceeds PATH_MAX; refusing a truncated path",
		(unsigned)spool);
    exit(1);
}

/*
 * GetSpool() return the spool number for an article given the
 * group list and article size
 *
 * Return:  spoolnumber
 *	-1 = no match
 *	-2 = matched, but reject article
 *	-3 = matched, but don't store on disk
 *
 * *dirtime (if not NULL) gets the directory time AllocateSpools() gave
 * the matched metaspool with its allocated spool; it is only set when a
 * spool number is returned.
 */
uint16
GetSpool(const char *msgid, const char *nglist, int size, int arttype, char *label, int *t, int *complvl, uint32 *dirtime)
{
    GroupList *grouplist = NULL;
    GroupList *gl;
    char *gst;
    char *p;
    uint16 spool = (uint16)-1;
    int ngcount = 0;

    /*
     * Split the newsgroups into a structure of group names
     * NOTE: The group names in the struct are in reverse order
     */

    gst = zallocStr(&GRMemPool, nglist);
    for (p = strtok(gst, "*?, \t\n\r"); p; p = strtok(NULL, "*?, \t\n\r")) {
	ngcount++;
	gl = zalloc(&GRMemPool, sizeof(GroupList));
	gl->group = p;
	gl->next = grouplist;
	grouplist = gl;
    }
    if (grouplist)
	spool = findSpoolGrp(msgid, grouplist, size, ngcount, arttype, label, t, complvl, dirtime);
    if (DebugOpt > 2)
	printf("SPOOL: %02x\n", spool);
    freePool(&GRMemPool);
    return(spool);
}

/*
 * Create the spool article directory on a spool object
 *
 * Returns:
 * 	-1	error
 * 	0	success
 */
int
createSpoolDir(SpoolObject *so, uint32 gmt)
{
    char path[PATH_MAX];
    History h;
    struct stat st;
	
    h.gmt = gmt;
    h.exp = so->so_SpoolNum + 100;
    ArticleFileName(path, sizeof(path), &h, ARTFILE_DIR);
    if (stat(path, &st) != 0 || !S_ISDIR(st.st_mode)) {
	if (DebugOpt > 1)
	    printf("Creating spool article dir: %s\n", path);
	if (mkdir(path, 0755) == -1 && errno != EEXIST) {
	    logit(LOG_CRIT, "%s: Unable to create article dir %s: %s",   
					spoolCtlPath(), path,
					strerror(errno));
	    return(-1);
	}
    }
    so->so_DirTime = gmt;
    return(0);
}

/*
 * Allocate a spool object for each metaspool and create the
 * directory on that spool where the article files will be stored.
 *
 * This is run from the master diablo process, with the allocation
 * carrying over from the fork().
 *
 * A directory that cannot be made (a full or read-only disk) is logged, and
 * the metaspool keeps its allocation: ArticleFile() tries again to make the
 * directory for each article, so only an article for that spool object fails.
 */
void
AllocateSpools(time_t t)
{
    uint32 gmt = t / 60;
    MetaSpool *ms;
    int i;
    int w, n, totw, even;
    double space;
    double maxspace;

    for (ms = MetaSpools; ms; ms = ms->ms_Next) {
	uint32 dirTime;

	/*
	 * Don't look for spool objects if we don't need them.  A dontstore
	 * metaspool may have none: there is nothing to allocate (and the
	 * strategies below would divide by zero or index -1).
	 */
	if (ms->ms_RejectArts || ms->ms_NumSpoolObjects == 0)
	    continue;
	if (ms->ms_ReAllocInterval / 60 == 0)
	    dirTime = gmt;
	else
	    dirTime = gmt - gmt % (ms->ms_ReAllocInterval / 60);
	switch (ms->ms_AllocationStrategy) {
	    case SPOOL_ALLOC_NONE:
		ms->ms_AllocationStrategy = SPOOL_ALLOC_SEQ;
		/* fall through - none means sequential */
	    case SPOOL_ALLOC_SEQ:
		/*
		 * Allocate spools in a sequential fashion
		 */
		if (ms->ms_NextAllocation == -1  &&  ms->ms_NumSpoolObjects > 0)
		    ms->ms_NextAllocation = random() % ms->ms_NumSpoolObjects;
		ms->ms_AllocatedSpool = ms->ms_SpoolObjects[ms->ms_NextAllocation];
		if (++ms->ms_NextAllocation >= ms->ms_NumSpoolObjects)
		    ms->ms_NextAllocation = 0;
		break;
	    case SPOOL_ALLOC_SPACE:
		/*
		 *  Pick a spool object that has the most space free
		 */
		ms->ms_AllocatedSpool = ms->ms_SpoolObjects[0];
		maxspace = 0.0;
		if (ms->ms_NumSpoolObjects > 1) {
		    for (i = 0; i < ms->ms_NumSpoolObjects; i++) {
			SpoolObject *so = ms->ms_SpoolObjects[i];
			if (!so)
			    continue;
			if ((space = spaceFreeOn(GetSpoolPath(
					so->so_SpoolNum, 0, ARTFILE_DIR))) >
							maxspace) {
			    ms->ms_AllocatedSpool = so;
			    maxspace = space;
			}
		    }
		}
		break;
	    case SPOOL_ALLOC_SINGLE:
		/*
		 * Allocate the same spool until a timelimit is up
		 */
		ms->ms_NextAllocation = (t / ms->ms_ReAllocInterval) %
							ms->ms_NumSpoolObjects;
		ms->ms_AllocatedSpool = ms->ms_SpoolObjects[ms->ms_NextAllocation];
		break;
	    case SPOOL_ALLOC_WEIGHTED:
		/*
		 *  Pick a random spool object using weights
		 */
		totw = 0;
		for (i = 0; i < ms->ms_NumSpoolObjects; i++) {
		    SpoolObject *so = ms->ms_SpoolObjects[i];
		    if (so)
			totw += so->so_Weight;
		}
		/*
		 * All weights 0 (a small partition, or weight 0 on every
		 * spool): spread evenly rather than divide by zero.
		 */
		even = 0;
		if (totw <= 0) {
		    even = 1;
		    for (i = 0; i < ms->ms_NumSpoolObjects; i++) {
			if (ms->ms_SpoolObjects[i])
			    totw++;
		    }
		}
		if (totw <= 0)
		    break;
		w = random() % totw;

		n = 0;
		ms->ms_AllocatedSpool = ms->ms_SpoolObjects[0];
		for (i = 0; i < ms->ms_NumSpoolObjects; i++) {
		    SpoolObject *so = ms->ms_SpoolObjects[i];
		    if (!so)
			continue;
		    if (w >= n && w < n + (even ? 1 : so->so_Weight)) {
			ms->ms_AllocatedSpool = so;
			break;
		    }
		    n += (even ? 1 : so->so_Weight);
		}
		break;
	}

	if (ms->ms_AllocatedSpool == NULL)
	    continue;

	/*
	 * The directory time belongs to the metaspool's allocation: another
	 * metaspool may have a different reallocint and so a different time
	 * for the same spool object.  so_DirTime only remembers which
	 * directory was created last on the object.
	 *
	 * Do not let metaspools with different reallocint values share one
	 * spool object: the object has one so_DirTime, and dexpire
	 * (cleanupDirectories()) protects only the highest-named directory of
	 * each spool object.  With a shared 10m and 24h metaspool the slow
	 * one's current directory is never the highest-named one, not only
	 * right after an upgrade (then a spool can, for up to one reallocint,
	 * be written into a directory that is not its highest-named one).
	 *
	 * A time of 0 is no valid directory (the clock is within about one
	 * reallocint of 1970): the feeder refuses to store under it (see
	 * LoadArticle()).  Say which metaspool does it, but not for t == 0,
	 * which dfeedtest uses for diagnostics.
	 */
	ms->ms_AllocatedDirTime = dirTime;
	if (dirTime == 0 && t != 0 && !ms->ms_ZeroDirTimeLogged) {
	    ms->ms_ZeroDirTimeLogged = 1;	/* once, not at every connection */
	    logit(LOG_ERR, "metaspool %s: the clock gives directory time 0,"
			" articles for it will not be stored", ms->ms_Name);
	} else if (dirTime != 0) {
	    ms->ms_ZeroDirTimeLogged = 0;
	}
	if (dirTime != 0 && (ms->ms_AllocatedSpool->so_DirTime == 0 ||
				dirTime != ms->ms_AllocatedSpool->so_DirTime))
	    (void)createSpoolDir(ms->ms_AllocatedSpool, dirTime);
    }
}

/*
 * Find the first metaspool object that matches any newsgroup
 * in the list of groups provided.
 *
 * Return:  spoolnumber
 *	-1 = no match
 *	-2 = matched, but reject article
 *	-3 = matched, but don't store on disk
 */
uint16
findSpoolGrp(const char *msgid, GroupList *groups, int size, int ngcount, int arttype, char *label, int *t, int *complvl, uint32 *dirtime)
{
    GroupExpire *ex;

    for (ex = ExBase; ex; ex = ex->ex_Next) {
	if (WildGroupFind(ex->ex_Wild, groups)) {
	    if (msgid != NULL && ex->ex_MetaSpool->ms_HashFeed &&
			!HM_CheckForMatch(ex->ex_MetaSpool->ms_HashFeed, (mid_t)msgid))
		continue;
	    if (size && ex->ex_MetaSpool->ms_MaxSize && size >
					ex->ex_MetaSpool->ms_MaxSize)
		continue;
	    if (ngcount && ex->ex_MetaSpool->ms_MaxCross && ngcount >
					ex->ex_MetaSpool->ms_MaxCross)
		continue;
	    if (ex->ex_MetaSpool->ms_Label != NULL &&
			findLabel(ex->ex_MetaSpool->ms_Label, label) == 0)
		continue;
	    if (arttype && ArtTypeMatch(arttype,
					ex->ex_MetaSpool->ms_ArtTypes) == 0)
		continue;
	    if (t)
		*t = ex->ex_MetaSpool->ms_ReAllocInterval;
	    if (ex->ex_MetaSpool->ms_RejectArts)
		return((uint16)-2);
	    if (ex->ex_MetaSpool->ms_DontStore)
		return((uint16)-3);
	    if (complvl)
		*complvl = ex->ex_MetaSpool->ms_AllocatedSpool->so_CompressLvl;
	    if (dirtime)
		*dirtime = ex->ex_MetaSpool->ms_AllocatedDirTime;
	    return(ex->ex_MetaSpool->ms_AllocatedSpool->so_SpoolNum);
	}
    }
    return((uint16)-1);
}

void
addSpool(SpoolObject *so)
{
    struct stat st;
    char *path;
    int i;

    if (so->so_SpoolNum > 0) {
	SpoolObjectMap[so->so_SpoolNum] = so;
	so->so_Next = NULL;
    }

    if (!so->so_Path[0])
	snprintf(so->so_Path, sizeof(so->so_Path), "P.%02d",
				so->so_SpoolNum);
    if (so->so_Weight < 0) {
	/*
	 * The path of a spool is relative to path_spool unless it starts with
	 * a '/'.  statfs() looks at the working directory of the program, which
	 * is not the spool directory in a program that reads dspool.ctl before
	 * it changes to it (dexpire does).
	 */
	char full[PATH_MAX];
	int n;

	if (so->so_Path[0] == '/')
	    n = snprintf(full, sizeof(full), "%s", so->so_Path);
	else if (so->so_Path[0])
	    n = snprintf(full, sizeof(full), "%s/%s", PatExpand(SpoolHomePat),
							so->so_Path);
	else
	    n = snprintf(full, sizeof(full), "%s", PatExpand(SpoolHomePat));
	if (n < 0 || (size_t)n >= sizeof(full))
	    so->so_Weight = 1;
	else
	    so->so_Weight = spoolSizeGb(full);
    }

    if (so->so_SpoolDirs) {
	for (i = 0; i < so->so_SpoolDirs; i++) {
	    path = GetSpoolPath(so->so_SpoolNum, 10 * i, ARTFILE_DIR);
	    if (stat(path, &st) != 0) {
		logit(LOG_INFO, "Creating spooldir N.%02x for %s", i, path);
		/* no error if another process has just made it (D-578) */
		if (mkdir(path, 0755) == -1 &&
				(errno != EEXIST || stat(path, &st) != 0)) {
		    logit(LOG_CRIT, "%s: Unable to create spooldir N.%02x on %s: %s",
				spoolCtlPath(), i, path, strerror(errno));
		    exit(1);
		}
	    }
	}
    } else {
	path = GetSpoolPath(so->so_SpoolNum, 0, ARTFILE_DIR);
	if (stat(path, &st) != 0) {
	    logit(LOG_CRIT, "%s: Missing spool partition %s",
				spoolCtlPath(), path);
	    exit(1);
	}
    }

    /* spool 00 is special */
    if (so->so_SpoolNum == 0)
	return;

    if (SpoolObjects == NULL) {
	SpoolObjects = so;
    } else {
	SpoolObject *tso;
	for (tso = SpoolObjects; tso->so_Next != NULL; tso = tso->so_Next);
	tso->so_Next = so;
    }
}

void
addMeta(MetaSpool *ms)
{
    if (!ms->ms_DontStore && !ms->ms_RejectArts &&
						ms->ms_NumSpoolObjects == 0) {
	logit(LOG_ERR, "%s: No spools defined for metaspool '%s'",
				spoolCtlPath(), ms->ms_Name);
	zfree(&SPMemPool, ms, sizeof(MetaSpool));
	exit(1);
    }
    ms->ms_Next = NULL;
    if (MetaSpools == NULL) {
	MetaSpools = ms;
    } else {
	MetaSpool *tms;
	for (tms = MetaSpools; tms->ms_Next != NULL; tms = tms->ms_Next);
	tms->ms_Next = ms;
    }
}

void
addExpire(GroupExpire *ex)
{
    if (ex->ex_MetaSpool == NULL) {
	logit(LOG_ERR, "%s: No metaspool defined for expire '%s'",
				spoolCtlPath(), ex->ex_Wild);
	zfree(&SPMemPool, ex, sizeof(GroupExpire));
	exit(1);
    }
    ex->ex_Next = NULL;
    if (ExBase == NULL) {
	ExBase = ex;
    } else {
	GroupExpire *tex;
	for (tex = ExBase; tex->ex_Next != NULL; tex = tex->ex_Next);
	tex->ex_Next = ex;
    }
}

MetaSpool *
findMeta(char *meta)
{
    MetaSpool *tms;
    for (tms = MetaSpools; tms != NULL; tms = tms->ms_Next) {
	if (strcmp(meta, tms->ms_Name) == 0)
	     return(tms);
    }
    return(NULL);
}

int
findLabel(LabelList *ll, char *label)
{
    while (ll != NULL) {
	if (strcmp(ll->label, label) == 0)
	    return(1);
	ll = ll->next;
    }
    return(0);
}

static int
knownUnit(const char *word, size_t len, const char *const *units)
{
    for (; *units != NULL; ++units) {
	if (strlen(*units) == len && strncasecmp(word, *units, len) == 0)
	    return(1);
    }
    return(0);
}

/*
 * valueError() - what is wrong with arg, the value of a size or a time option
 *		  in dspool.ctl, or NULL.  It is a whole number, alone or with
 *		  one of units directly after it; a time may have several of
 *		  these (1d12h).  next is the word behind arg, or NULL.
 */
static const char *
valueError(const char *arg, const char *next, const char *const *units)
{
    int isTime = (units == TimeUnits);
    const char *form = isTime ?
	"a time is a whole number, in seconds or with d, h or m directly after it, as in 36h" :
	"a size is a whole number, in KB or with k, m, g or t directly after it, as in 2560g";
    const char *p = arg;
    long secs = 0;
    size_t len;
    long n;

    /* only a comment counts as 0, as it always did, but not "#30d" */
    if (*arg == '#' && arg[strcspn(arg, "0123456789")] == '\0')
	return(NULL);
    if (*arg == '-' && isdigit((unsigned char)arg[1]))
	return("it is less than 0; for no limit, write 0");
    if (arg[strcspn(arg, "0123456789")] == '\0')	/* none, unlimited */
	return("there is no number in it; for no limit, write 0");
    /*
     * strtol() would skip white space that strtok() leaves in arg (form
     * feed, vertical tab) and take a sign behind it.  Later in the value,
     * p is always at a digit.
     */
    if (!isdigit((unsigned char)*arg))
	return(form);
    for (;;) {
	char *e;

	errno = 0;
	n = strtol(p, &e, 0);
	if (errno == ERANGE)
	    return("the number is too large");
	if (isdigit((unsigned char)*e))
	    return("a number with a 0 in front is octal, without 8 and 9: leave out the 0");
	len = strcspn(e, "0123456789#");
	if (len > 0 ? !knownUnit(e, len, units) : p != arg)
	    return(form);
	if (isTime) {
	    int c = tolower((unsigned char)*e);
	    long scale = c == 'd' ? 86400 : c == 'h' ? 3600 : c == 'm' ? 60 : 1;

	    /* btimetol() adds the parts up in a long, without a check */
	    if (n > (LONG_MAX - secs) / scale)
		return("the number is too large");
	    secs += n * scale;
	}
	p = e + len;
	if (*p == '\0' || *p == '#')
	    break;
	if (!isTime)
	    return(form);
    }
    if (*p == '#' || next == NULL || *next == '#' || *next == '/')
	return(NULL);
    /*
     * A further word that is no comment.  Only arg counts, so "100 g" is
     * 100 KB, "1d 12h" a day and "100 000" 100 KB.  "100 KB" is right, and
     * so is any word behind a 0.
     */
    if (isdigit((unsigned char)*next))
	return(BlankInValue);
    if (len == 0 && n != 0 && !(knownUnit(next, strlen(next), units) &&
			tolower((unsigned char)*next) == units[0][0]))
	return(BlankInValue);
    return(NULL);
}

/*
 * checkValue() - stop when arg, the value of the option cmd, is no size or
 *		  time: read as less than it says, it makes dexpire delete
 *		  articles.  The reason goes to stderr too: dexpire and the
 *		  other tools log to syslog by default, where who runs them
 *		  does not see it.  A comment directly after a good value is
 *		  cut off.
 */
static void
checkValue(const char *cmd, char *arg, const char *const *units, int line)
{
    const char *next = strtok(NULL, " \t\n\r");
    const char *err = valueError(arg, next, units);
    char why[1024];

    if (err == NULL) {
	arg[strcspn(arg, "#")] = '\0';
	return;
    }
    snprintf(why, sizeof(why), "%s: Bad %s '%s%s%s' in line %d: %s",
		spoolCtlPath(), cmd, arg, err == BlankInValue ? " " : "",
		err == BlankInValue ? next : "", line, err);
    fprintf(stderr, "%s\n", why);
    logit(LOG_ERR, "%s", why);
    exit(1);
}

uint32 SpoolGmtMin = (uint32)-1;
time_t SpoolMTime = 0;
static time_t SpoolBadMTime = 0;	/* a dspool.ctl a reload refused */
static time_t SpoolBadNext = 0;		/* minute of its next try */
static int SpoolBadWait = 0;		/* minutes between its tries */

#define	EXSTAT_NONE	0x00
#define	EXSTAT_SPOOL	0x01
#define	EXSTAT_META	0x02
#define	EXSTAT_EXPIRE	0x04
#define	EXSTAT_OVERVIEW	0x08

void
loadSpoolCtl(FILE *fi)
{
    char buf[MAXGNAME+256];
    int status = EXSTAT_NONE;
    int line = 0;
    int i;
    int tooLong;
    SpoolObject *spoolObj = NULL;
    MetaSpool *metaSpool = NULL;
    GroupExpire *expire = NULL;

    freePool(&SPMemPool);
    SpoolObjects = NULL;
    MetaSpools = NULL;
    ExBase = NULL;
    for (i = 0; i < MAX_SPOOL_OBJECTS; i++)
	SpoolObjectMap[i] = NULL;
    /*
     * The default spool is just the legacy spool directory patern
     * It can be modified later
     */
    {
	spoolObj = zalloc(&SPMemPool, sizeof(SpoolObject));
	spoolObj->so_SpoolNum = 0;
	spoolObj->so_CompressLvl = -1;
	spoolObj->so_Weight = -1;
	spoolObj->so_Next = NULL;
	strcpy(spoolObj->so_Path, PatExpand(SpoolHomePat));
	stripSlash(spoolObj->so_Path);
	SpoolObjects = spoolObj;
	SpoolObjectMap[0] = spoolObj;
	spoolObj = NULL;
    }
    if (DebugOpt > 1)
	printf("Loading dspool.ctl\n");
    while (fi && ConfigGets(buf, sizeof(buf), fi, &tooLong) != NULL) {
	char *cmd = buf;
	char *arg;

	line++;
	while (isspace((unsigned char)*cmd))
	    cmd++;
	if (*cmd == '/' || *cmd == '#')
	    continue;
	/* too long is fine if the part that did not fit is a comment */
	if (tooLong && strchr(cmd, '#') == NULL) {
	    logit(LOG_ERR, "%s: line %d too long (at most %d characters)",
			spoolCtlPath(), line, (int)sizeof(buf) - 1);
	    exit(1);
	}
	if (!*cmd)
	    continue;

	cmd = strtok(cmd, " \t\n\r");
	arg = strtok(NULL, " \t\n\r");
	if (strcmp(cmd, "end") == 0) {
	    switch (status) {
		case EXSTAT_SPOOL:
		     addSpool(spoolObj);
		     spoolObj = NULL;
		     break;
		case EXSTAT_META:
		     addMeta(metaSpool);
		     metaSpool = NULL;
		     break;
		case EXSTAT_EXPIRE:
		     addExpire(expire);
		     expire = NULL;
		     break;
		default:
		     logit(LOG_ERR, "%s: Extra 'end' in line %d",
					spoolCtlPath(), line);
		     exit(1);
	    }
	    status = EXSTAT_NONE;
	    continue;
	}
	if (arg == NULL || !*arg)
	    continue;

	if (!status && strcmp(cmd, "spool") == 0) {
	    int spoolnum;
	    spoolnum = strtol(arg, NULL, 10);
	    if (spoolnum == 0) {
		spoolObj = SpoolObjects;
	    } else {
		spoolObj = zalloc(&SPMemPool, sizeof(SpoolObject));
		spoolObj->so_SpoolNum = spoolnum;
	    }
	    if (spoolObj->so_SpoolNum > 99) {
		logit(LOG_ERR, "%s: Invalid spool object number %d in line %d",
					spoolCtlPath(),
					spoolObj->so_SpoolNum, line);
		exit(1);
	    }
	    status = EXSTAT_SPOOL;
	    spoolObj->so_CompressLvl = -1;
	    spoolObj->so_Weight = -1;
	    continue;
	}
	if (!status && strcmp(cmd, "metaspool") == 0) {
	    metaSpool = zalloc(&SPMemPool, sizeof(MetaSpool));
	    snprintf(metaSpool->ms_Name, sizeof(metaSpool->ms_Name), "%s", arg);
	    status = EXSTAT_META;
	    metaSpool->ms_ArtTypes = NULL;
	    metaSpool->ms_Label = NULL;
	    metaSpool->ms_ReAllocInterval = 600;
	    metaSpool->ms_NextAllocation = -1;
	    continue;
	}
	if (!status && strcmp(cmd, "expire") == 0) {
	    if (arg == NULL) {
		logit(LOG_ERR, "%s: Missing metaspool for expire in line %d",
					spoolCtlPath(), line);
		exit(1);
	    }
	    cmd = strtok(NULL, " \t\n\r");
	    if (cmd == NULL) {
		logit(LOG_ERR, "%s: Missing metaspool for expire in line %d",
					spoolCtlPath(), line);
		exit(1);
	    }
	    expire = zalloc(&SPMemPool, sizeof(GroupExpire));
	    snprintf(expire->ex_Wild, sizeof(expire->ex_Wild), "%s", arg);
	    if ((expire->ex_MetaSpool = findMeta(cmd)) == NULL) {
		logit(LOG_ERR, "%s: Unknown metaspool '%s' in line %d",
					spoolCtlPath(), cmd, line);
		exit(1);
	    }
	    status = EXSTAT_NONE;
	    addExpire(expire);
	    expire = NULL;
	    continue;
	}

	if (status == EXSTAT_NONE) {
	    logit(LOG_ERR, "%s: Unknown definition '%s' in line %d",
				spoolCtlPath(), cmd, line);
	    exit(1);
	}

	if (status == EXSTAT_SPOOL) {
	    if (strcmp(cmd, "minfree") == 0) {
		checkValue(cmd, arg, SizeUnits, line);
		spoolObj->so_MinFree = bsizektod(arg);
		continue;
	    } else if (strcmp(cmd, "minfreefiles") == 0) {
		spoolObj->so_MinFreeFiles = atol(arg);
		continue;
	    } else if (strcmp(cmd, "maxsize") == 0) {
		checkValue(cmd, arg, SizeUnits, line);
		spoolObj->so_MaxSize = bsizektod(arg);
		continue;
	    } else if (strcmp(cmd, "keeptime") == 0) {
		checkValue(cmd, arg, TimeUnits, line);
		spoolObj->so_KeepTime = btimetol(arg);
		continue;
	    } else if (strcmp(cmd, "expiremethod") == 0) {
		if (strcmp(arg, "sync") == 0)
		    spoolObj->so_ExpireMethod = 0;
		else if (strcmp(arg, "dirsize") == 0)
		    spoolObj->so_ExpireMethod = 1;
		else  {
		    logit(LOG_ERR, "%s: Unknown expiremethod '%s' in line %d",
				spoolCtlPath(), arg, line);
		    exit(1);
		}                   
		continue;
	    } else if (strcmp(cmd, "path") == 0) {
		const char *shome = PatExpand(SpoolHomePat);
		size_t shl = spoolHomeLen(shome);
		size_t sep;

		if (strncmp(arg, "%s/", 3) == 0) {
		    arg += 3;
		    strncpy(spoolObj->so_Path, arg, sizeof(spoolObj->so_Path) -1);
		    spoolObj->so_Path[sizeof(spoolObj->so_Path) - 1] = '\0';
		} else if (strncmp(arg, shome, shl) == 0 &&
				(sep = strspn(arg + shl, "/")) > 0 &&
				arg[shl + sep] != 0) {
		    /* below the spool home: relative to it */
		    strncpy(spoolObj->so_Path, arg + shl + sep,
						sizeof(spoolObj->so_Path) - 1);
		    spoolObj->so_Path[sizeof(spoolObj->so_Path) - 1] = '\0';
		} else {
		    strncpy(spoolObj->so_Path, arg, sizeof(spoolObj->so_Path) - 1);
		    spoolObj->so_Path[sizeof(spoolObj->so_Path) - 1] = '\0';
		}
		stripSlash(spoolObj->so_Path);
		continue;
	    } else if (strcmp(cmd, "spooldirs") == 0) {
		spoolObj->so_SpoolDirs = strtol(arg, NULL, 0);
		continue;
	    } else if (strcmp(cmd, "compresslvl") == 0) {
		spoolObj->so_CompressLvl = strtol(arg, NULL, 0);
		continue;
	    } else if (strcmp(cmd, "weight") == 0) {
		spoolObj->so_Weight = strtol(arg, NULL, 0);
		continue;
	    } else {
		logit(LOG_ERR, "%s: Unknown spool option '%s' in line %d",
					spoolCtlPath(), cmd, line);
		exit(1);	/* a typo must not leave the default (D-120) */
	    }
	}
	if (status == EXSTAT_META) {
	    if (strcmp(cmd, "maxsize") == 0) {
		checkValue(cmd, arg, SizeUnits, line);
		metaSpool->ms_MaxSize = bsizektod(arg);
		continue;
	    } else if (strcmp(cmd, "maxcross") == 0) {
		/* a number of newsgroups, not a size in KB */
		metaSpool->ms_MaxCross = (int)strtol(arg, NULL, 10);
		continue;
	    } else if (strcmp(cmd, "keeptime") == 0) {
		metaSpool->ms_KeepTime = btimetol(arg);
		continue;
	    } else if (strcmp(cmd, "reallocint") == 0) {
		metaSpool->ms_ReAllocInterval = btimetol(arg);
		if (metaSpool->ms_ReAllocInterval < 60)
		    metaSpool->ms_ReAllocInterval = 60;
		continue;
	    } else if (strcmp(cmd, "arttypes") == 0) {
		char *p = arg;
		ArtTypeList *atp = NULL;
		ArtTypeList *tatp;
		while ((p = strsep(&arg, " \t:,")) != NULL) {
		    tatp = zalloc(&SPMemPool, sizeof(ArtTypeList));
		    tatp->negate = 0;
		    if (*p == '!') {
			tatp->negate = 1;
			p++;
		    }
		    tatp->arttype = ArtTypeConv(p);
		    tatp->next = NULL;
		    if (atp != NULL)
			atp->next = tatp;
		    atp = tatp;
		    if (metaSpool->ms_ArtTypes == NULL)
			metaSpool->ms_ArtTypes = atp;
		}
		continue;
	    } else if (strcmp(cmd, "hashfeed") == 0) {
	        metaSpool->ms_HashFeed = DiabHashFeedParse(&SPMemPool, arg);
	        if (metaSpool->ms_HashFeed == NULL || DiabHashFeedBad(metaSpool->ms_HashFeed)) {
			logit(LOG_CRIT, "%s: bad hashfeed %s in line %d: the metaspool takes no article\n",
				spoolCtlPath(), arg, line);
		}
		continue;
	    } else if (strcmp(cmd, "rejectarts") == 0) {
		if (tolower((unsigned char)*arg) == 'y')
		    metaSpool->ms_RejectArts = 1;
		continue;
	    } else if (strcmp(cmd, "dontstore") == 0) {
		if (tolower((unsigned char)*arg) == 'y')
		    metaSpool->ms_DontStore = 1;
		continue;
	    } else if (strcmp(cmd, "label") == 0) {
		LabelList *l;

		l = zalloc(&SPMemPool, sizeof(LabelList));
		l->label = zalloc(&SPMemPool, strlen(arg) + 1);
		l->next = metaSpool->ms_Label;
		metaSpool->ms_Label = l;
		strcpy(metaSpool->ms_Label->label, arg);
		continue;
	    } else if (strcmp(cmd, "allocstrat") == 0) {
		if (strcasecmp(arg, "sequential") == 0)
		    metaSpool->ms_AllocationStrategy = SPOOL_ALLOC_SEQ;
		else if (strcasecmp(arg, "space") == 0)
		    metaSpool->ms_AllocationStrategy = SPOOL_ALLOC_SPACE;
		else if (strcasecmp(arg, "single") == 0)
		    metaSpool->ms_AllocationStrategy = SPOOL_ALLOC_SINGLE;
		else if (strcasecmp(arg, "weighted") == 0)
		    metaSpool->ms_AllocationStrategy = SPOOL_ALLOC_WEIGHTED;
		else
		    logit(LOG_ERR, "%s: Unknown alloc strategy in line %d\n",
				spoolCtlPath(), line);
		continue;
	    } else if (strcmp(cmd, "spool") == 0) {
		SpoolObject *ts;
		uint16 sn = strtol(arg, NULL, 10);
		if (metaSpool->ms_NumSpoolObjects >= MAX_SPOOL_OBJECTS) {
		    logit(LOG_ERR, "%s: More than %d spool lines in metaspool '%s' in line %d",
				spoolCtlPath(), MAX_SPOOL_OBJECTS,
				metaSpool->ms_Name, line);
		    exit(1);
		}
		for (ts = SpoolObjects; ts != NULL; ts = ts->so_Next) {
		    if (ts->so_SpoolNum == sn) {
			metaSpool->ms_SpoolObjects[metaSpool->ms_NumSpoolObjects++] = ts;
			break;
		    }
		}
		if (ts == NULL) {
		    logit(LOG_ERR, "%s: Unknown spool '%d' in line %d",
                                spoolCtlPath(), sn, line);
		    exit(1);

		}
		continue;
	    } else if (strcmp(cmd, "addgroup") == 0) {
		cmd = strtok(cmd, " \t\n\r");
		if (cmd == NULL) {
		    logit(LOG_ERR, "%s: Missing group for addgroup in line %d",
					spoolCtlPath(), line);
		    exit(1);
		}
		expire = zalloc(&SPMemPool, sizeof(GroupExpire));
		snprintf(expire->ex_Wild, sizeof(expire->ex_Wild), "%s", arg);
		expire->ex_MetaSpool = metaSpool;
		addExpire(expire);
		expire = NULL;
		continue;
	    } else {
		logit(LOG_ERR, "%s: Unknown metaspool option '%s' in line %d",
					spoolCtlPath(), cmd, line);
		exit(1);	/* a typo must not leave the default (D-120) */
	    }
	}
    }
    /*
     * An empty file, or one cut off before its end (D-537).  Without an
     * expire line every article is refused as NoSpool for good.
     */
    if (ferror(fi) || status != EXSTAT_NONE || ExBase == NULL) {
	logit(LOG_ERR, "dspool.ctl: %s (%d lines read)",
	    ferror(fi) ? "read error" :
	    status != EXSTAT_NONE ? "the last definition has no 'end'" :
				    "no expire line, no article could be stored",
	    line);
	exit(1);
    }
}

/*
 * Load spool.ctl
 *
 * NOTE: exit program if any errors
 */
/*
 * spoolCtlValid() - parse fi in a child process first: loadSpoolCtl() and
 *		     what it calls stop the program with exit(1) on any error,
 *		     which would end a running diablo on a reload.  Returns 1
 *		     when the child got through the whole file, else 0, also
 *		     when no child could be made or its status is not known.
 *		     fi is back at its start after a 1.
 */
static int
spoolCtlValid(FILE *fi)
{
    pid_t pid;
    int status = 0;

    fflush(NULL);
    if ((pid = fork()) == 0) {
	loadSpoolCtl(fi);
	_exit(0);
    }
    if (pid < 0) {
	logit(LOG_ERR, "dspool.ctl: cannot be checked: fork: %s", strerror(errno));
	return(0);
    }
    while (waitpid(pid, &status, 0) < 0) {
	if (errno == EINTR)
	    continue;
	/* not expected: diablo starts with the default SIGCHLD handling */
	logit(LOG_ERR, "dspool.ctl: cannot be checked: waitpid: %s", strerror(errno));
	return(0);
    }
    fseek(fi, 0L, SEEK_SET);
    return(WIFEXITED(status) && WEXITSTATUS(status) == 0);
}

void
LoadSpoolCtl(time_t gmt, int force)
{
    /*
     * check for dspool.ctl file modified once a minute
     */

    gmt = gmt / 60;
    if (force || gmt != SpoolGmtMin) {
	struct stat st = { 0 };

	SpoolGmtMin = gmt;

	/*
	 * dspool.ctl
	 */

	{
	    FILE *fi;

	    fi = fopen(spoolCtlPath(), "r");

	    if (fi == NULL && !force && SpoolObjects != NULL) {
		/* a reload: keep running with what we have (D-175) */
		logit(LOG_ERR, "%s: cannot open (%s), keeping the old spool configuration",
					spoolCtlPath(), strerror(errno));
		return;
	    }
	    if (fi == NULL) {
		logit(LOG_EMERG, "%s file not found",
					spoolCtlPath());
		exit(1);
	    }

	    if (force || fi == NULL || 
		(fstat(fileno(fi), &st) == 0 && st.st_mtime != SpoolMTime &&
		 (st.st_mtime != SpoolBadMTime || gmt >= SpoolBadNext))
	    ) {
		if (force)
		    fstat(fileno(fi), &st);
		/*
		 * A reload of a running program (diablo checks every
		 * minute) must not stop it on a mistake in the new file:
		 * keep the old configuration until the file is fixed
		 * (D-175).  At start an error still stops the program.
		 * The same file is tried again, after 1, 2, 4 ... and
		 * then every 60 minutes: an error can pass without a
		 * change to the file (a spool partition not mounted yet).
		 */
		if (!force && SpoolObjects != NULL && !spoolCtlValid(fi)) {
		    if (st.st_mtime != SpoolBadMTime) {
			SpoolBadMTime = st.st_mtime;
			SpoolBadWait = 1;
		    } else if (SpoolBadWait < 60) {
			SpoolBadWait = (SpoolBadWait * 2 < 60) ? SpoolBadWait * 2 : 60;
		    }
		    SpoolBadNext = gmt + SpoolBadWait;
		    logit(LOG_ERR, "%s: not reloaded because of the error above, keeping the old spool configuration (next try in %d min)",
				spoolCtlPath(), SpoolBadWait);
		} else {
		    SpoolMTime = st.st_mtime; /* may be 0 if file failed to open */
		    SpoolBadMTime = 0;
		    loadSpoolCtl(fi);
		}
	    }
	    if (fi)
		fclose(fi);
	    if (DebugOpt > 3)
		dumpSpoolConfig();
	}
    }
}

/*
 * Return some values for the first spool object
 */
int
GetFirstSpool(uint16 *spoolnum, char **path, double *maxsize, double *minfree, long *minfreefiles, long *keeptime, int *expmethod)
{
    CurrentSpoolObject = SpoolObjects;
    if (CurrentSpoolObject == NULL)
	return(0);
    if (spoolnum)
	*spoolnum = CurrentSpoolObject->so_SpoolNum;
    if (path)
	*path = CurrentSpoolObject->so_Path;
    if (maxsize)
	*maxsize = CurrentSpoolObject->so_MaxSize;
    if (minfree)
	*minfree = CurrentSpoolObject->so_MinFree;
    if (minfreefiles)
	*minfreefiles = CurrentSpoolObject->so_MinFreeFiles;
    if (keeptime)
	*keeptime = CurrentSpoolObject->so_KeepTime;
    if (expmethod)
	*expmethod = CurrentSpoolObject->so_ExpireMethod;
    return(1);
}

/*
 * Return some values for the first spool object
 */
int
GetNextSpool(uint16 *spoolnum, char **path, double *maxsize, double *minfree, long *minfreefiles, long *keeptime, int *expmethod)
{
    CurrentSpoolObject = CurrentSpoolObject->so_Next;
    if (CurrentSpoolObject == NULL)
	return(0);
    if (spoolnum)
	*spoolnum = CurrentSpoolObject->so_SpoolNum;
    if (path)
	*path = CurrentSpoolObject->so_Path;
    if (maxsize)
	*maxsize = CurrentSpoolObject->so_MaxSize;
    if (minfree)
	*minfree = CurrentSpoolObject->so_MinFree;
    if (minfreefiles)
	*minfreefiles = CurrentSpoolObject->so_MinFreeFiles;
    if (keeptime)
	*keeptime = CurrentSpoolObject->so_KeepTime;
    if (expmethod)
	*expmethod = CurrentSpoolObject->so_ExpireMethod;
    return(1);
}

double
spaceFreeOn(char *part)
{
    struct statfs stmp;

#if USE_SYSV_STATFS
    if (statfs(part, &stmp, sizeof(stmp), 0) != 0) {
#else
    if (statfs(part, &stmp) != 0) {
#endif
        logit(LOG_ERR, "unable to statfs %s (%s)", part, strerror(errno));   
        return(0.0);
    }
    return(stmp.f_bavail * 1.0 * stmp.f_bsize);
}

int
spoolSizeGb(char *part)
{
    struct statfs stmp;
    long tmp;

#if USE_SYSV_STATFS
    if (statfs(part, &stmp, sizeof(stmp), 0) != 0) {
#else
    if (statfs(part, &stmp) != 0) {
#endif
        logit(LOG_ERR, "unable to statfs %s (%s)", part, strerror(errno));   
        return 1;
    }
    tmp = (1024*1024*1024) / stmp.f_bsize;
    return stmp.f_blocks / tmp;
}

void
dumpSpoolConfig(void)
{
    SpoolObject *so = NULL;
    MetaSpool *ms = NULL;
    GroupExpire *ex = NULL;
    int i;
    
    for (i = 0; i < MAX_SPOOL_OBJECTS; i++) {
	if (!SpoolObjectMap[i])
	    continue;
	printf("-----------------------------------------------------\n");
	printf("SPOOL num      : %02x\n", SpoolObjectMap[i]->so_SpoolNum);
	printf("SPOOL path     : %s\n", SpoolObjectMap[i]->so_Path);
	printf("SPOOL spooldirs: %d\n", SpoolObjectMap[i]->so_SpoolDirs);
	printf("SPOOL minfree  : %s\n", ftos(SpoolObjectMap[i]->so_MinFree));
	printf("SPOOL minfreef : %s\n", ftos(SpoolObjectMap[i]->so_MinFreeFiles));
	printf("SPOOL maxsize  : %s\n", ftos(SpoolObjectMap[i]->so_MaxSize));
	printf("SPOOL expmethod: %d\n", SpoolObjectMap[i]->so_ExpireMethod);
	printf("SPOOL keeptime : %ld\n", SpoolObjectMap[i]->so_KeepTime);
	printf("SPOOL dirtime  : %d\n", SpoolObjectMap[i]->so_DirTime);
    }
    for (ex = ExBase; ex; ex = ex->ex_Next) {
	printf("====================================================\n");
	printf("wild: %s\n", ex->ex_Wild);
	ms = ex->ex_MetaSpool;
	    printf("  meta name: %s\n", ms->ms_Name);
	    printf("  meta maxsize: %s\n", ftos(ms->ms_MaxSize));
	    printf("  meta keeptime: %ld\n", ms->ms_KeepTime);
	    printf("  meta maxcross: %d\n", ms->ms_MaxCross);
	    printf("  meta numspool: %d\n", ms->ms_NumSpoolObjects);
	    printf("  meta dontstore: %d\n", ms->ms_DontStore);
	    printf("  meta rejectarts: %d\n", ms->ms_RejectArts);
	    printf("  meta arttypes: ");
	    {
		ArtTypeList *at = ms->ms_ArtTypes;
		for (; at != NULL; at = at->next)
		    printf("%s%08x ", at->negate ? "!" : "", at->arttype);
		printf("\n");
	    }
	    if (ms->ms_AllocatedSpool)
		printf("  meta allocspool: %02x\n", ms->ms_AllocatedSpool->so_SpoolNum);
	    else
		printf("  meta allocspool: NONE\n");
	    for (i = 0; i < ms->ms_NumSpoolObjects; i++) {
		so = ms->ms_SpoolObjects[i];
		printf("  meta spool: %d\n", i);
		printf("    spool num      : %02x\n", so->so_SpoolNum);
		printf("    spool path     : %s\n", so->so_Path);
		printf("    spool spooldirs: %d\n", so->so_SpoolDirs);
		printf("    spool minfree  : %s\n", ftos(so->so_MinFree));
		printf("    spool minfreef : %s\n", ftos(so->so_MinFreeFiles));
		printf("    spool dirtime  : %d\n", so->so_DirTime);
	    }
    }
    printf("====================================================\n");
}
