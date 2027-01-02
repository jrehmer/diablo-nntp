
/*
 * UTIL/CONVOVER.C
 *
 * (c)Copyright 2001, Russell Vincent , All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 *
 *	This program performs maintenance tasks on the dreaderd
 *	overview/header database.
 *
 *	WARNING: The server must be down when this is run
 */

#include <dreaderd/defs.h>
#include <poll.h>

typedef struct Group {
    struct Group *gr_Next;
    int		gr_State;
    artno_t	gr_StartNo;
    artno_t	gr_EndNo;
    int		gr_CTS;
    int		gr_LMTS;
    int		gr_Iter;
    char	*gr_GroupName;
    char	*gr_Flags;
    char	*gr_Hash;
    int		gr_UpdateFlag;
} Group;

char *allocTmpCopy(const char *buf, int bufLen);
void ConvertHash(const char *group, GroupHashType *srcHash, GroupHashType *dstHash, int iter, artno_t begNo, artno_t endNo);
int SetField(char **pptr, const char *str);
Group *EnterGroup(const char *groupName, artno_t begNo, artno_t endNo, int lmts, int cts, int iter, const char *flags);
Group *FindGroupByHash(char *Hash, int iter, int hier);
/* HierDirClass(): where a hierarchy file is for a group (D-336) */
#define HIERDIR_OFF	0
#define HIERDIR_IN	1
#define HIERDIR_OTHER	2
static int HierDirOf(const char *name, GroupHashType *method, char *dir, size_t size);
static int HierDirClass(const char *name, const char *dirPath);
static int HierGroupKnown(const char *name, const char *dirPath);
static int HierOtherOver(const char *name);
int OverFileIsGroups(const Group *group, int iter);
static int OverPathGroup(const char *path, const char *group, char *other, size_t otherSize,
			char *why, size_t whySize);
static int ReadOverHead(const char *path, OverHead *oh, char *why, size_t whySize);
static int OverHeadGroup(const OverHead *oh, const char *group, char *other, size_t otherSize);
static int OverHeadDataEntries(const OverHead *oh);
Group *FindGroupByName(const char *groupName);
int IterInProgress(char *Hash, int iter);
static int IterSettled(const char *Hash, int iter);
static int RemovedGroupFiles(const char *dirPath, const char *name, int data, const char *Hash, int iter);
int ScanActive(int convert, int newOnly);
int RescanActive(void);
static void ScanInterrupted(int convert, int done, int handled, int early);
static void CleanInterrupted(void);
void CleanSpool(char *cleanDir);
/*
 * DirFrame - one directory of the path from the group home down to the
 * directory being scanned, by (st_dev, st_ino) of its stat(): a symlink
 * to a directory on that path (cd -> ., up -> ..) is a loop.
 */
typedef struct DirFrame {
    dev_t		df_Dev;
    ino_t		df_Ino;
    const struct DirFrame *df_Up;
} DirFrame;

void scanDirectory(const char *dirpath, char *dirname, int *level, int noLinks,
						const DirFrame *dirs);
int DeleteFile(const char *dirPath, const char *name);
int MoveGroupFile(char *path1, char *path2);
void ProcessFile(const char *dirPath, const char *name, int top);
static void CleanTop(void);
static int HierName(const char *name);
static int TopTempName(const char *name);
static int OverNamesGroup(const char *path, const char *name);
static void TopGoneAdd(const char *name);
static int TopGone(const char *name);
static int TopOverIrregular(const Group *group, int iter, char *bad, size_t size);
static int ReaderRunning(char *why, size_t size);
static int ReaderConnect(int fd, const struct sockaddr_un *soun, int secs);
static long long ReaderNowMs(void);
static Group *CleanOtherGroup(const char *name);
static int OverName(const char *name);
static void OtherGoneAdd(const char *name);
static int OtherGone(const char *name);
static int OtherOverGone(const char *name);
static int OtherOverEntryGone(const char *name);
typedef struct DataCheck DataCheck;
static void CleanOtherCheck(DataCheck *check, DataCheck *checkZ);
int getDataEntries(const char *path, int *locked);

#define	ACT_CONVERT	0x01
#define	ACT_CLEAN	0x02

#define GRF_DESCRIPTION 0x00000001
#define GRF_STARTNO     0x00000002
#define GRF_ENDNO       0x00000004
#define GRF_FLAGS       0x00000008
#define GRF_FROMLOCAL   0x00000800
#define GRF_NEW         0x00001000
#define GRF_FROMREMOTE  0x00002000
#define GRF_MODIFIED    0x00008000
#define GRF_EDITEDBEG   0x00010000

#define GHSIZE		1024
#define GHMASK		(GHSIZE-1)

static int GroupHomeFd = AT_FDCWD;
int Action = 0;
GroupHashType SrcHash;
GroupHashType DstHash;
int VerboseOpt = 0;
int ForReal = 1;
volatile sig_atomic_t MustExit = 0;
char *GroupMatch = NULL;
char *CleanDir = NULL;
KPDB  *KDBActive;
Group *GHash[GHSIZE];
int TotalFiles = 0;
int BadGroups = 0;
int RemovedFiles = 0;
int Failures = 0;		/* failed file operations: exit status 1 */
int FileCopy = 0;
int ActiveSeq = -1;		/* append count of dactive.kp when it was last scanned */
int CleanOther = 0;		/* clean -o: remove the other hierarchy layout's files (D-337) */
int ConvLeftovers = 0;		/* files convert named and left in the old layout (D-407) */
static int ConvMissing;		/* nonempty groups skipped for lack of a source over file */
static int ConvFound;		/* source or identified destination of a nonempty group */
#define READER_CONNECT_WAIT 3	/* s: ReaderRunning() waits at most this for its connect() */

void
sigInt(int sigNo)
{
    ++MustExit;
    if (MustExit > 3)
	_exit(1);	/* exit() would flush stdout: it can block (D-357) */
}

void
Usage(char *progname)
{
    printf("Usage: %s [-f activefile][-m][-n][-o][-w wild][-v] action params ...\n", progname);
    printf("    where:\n");
    printf("            -f file    set the active file to use\n");
    printf("            -w wild    limit the set of groups to work on\n");
    printf("            -n         don't actually make any changes (dummy run)\n");
    printf("            -m         move files with a file copy, instead of renaming them\n");
    printf("                          (needed when converting across filesystems)\n");
    printf("            -o         clean: also remove the files of the groups in the\n");
    printf("                          directory of the other hierarchy layout, left\n");
    printf("                          by a switch between hierarchy and hierarchy-full\n");
    printf("                          (dreaderd must stay stopped for the whole run;\n");
    printf("                          refused, or stopped, when it seems to run;\n");
    printf("                          the switch cannot be undone after it)\n");
    printf("\n");
    printf("           action is one of\n");
    printf("\tclean				delete unused files\n");
    printf("\tconvert srchash dsthash		convert hash method\n");
    printf("\t    srchash and dsthash are one of\n");
    printf("\t\tcrc\n");
    printf("\t\tmd5-32/N[/N]\n");
    printf("\t\tmd5-64/N[/N]\n");
    printf("\t\thierarchy\n");
    printf("\t\thierarchy-full\n");
    printf("\t    WARNING: No other diablo processes must be running during\n");
    printf("\t\tthe conversion\n");
    exit(1);
}

int
main(int ac, char **av)
{
    int i;
    int cleanSkipped = 0;
    int noOverview;
    char *dbfile = NULL;

    LoadDiabloConfig(ac, av);
    RequireNativeOverview();

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];
	if (*ptr != '-') {
	    if (strcmp(ptr, "convert") == 0) {
		if (++i >= ac || SetGroupHashMethod(av[i], &SrcHash) != 0) {
		    printf("Missing or bad src hash method%s%s\n", i < ac ? ": " : "", i < ac ? av[i] : "");
		    Usage(av[0]);
		}
		if (++i >= ac || SetGroupHashMethod(av[i], &DstHash) != 0) {
		    printf("Missing or bad dst hash method%s%s\n", i < ac ? ": " : "", i < ac ? av[i] : "");
		    Usage(av[0]);
		}
		if (bcmp(&SrcHash, &DstHash, sizeof(SrcHash)) == 0) {
		    printf("Cannot convert to same method\n");
		    Usage(av[0]);
		}
		/*
		 * hierarchy and hierarchy-full are both HASHGRP_HIER with the
		 * same file names; only the directories differ.  In hierarchy
		 * the plain data of "X.gz" and the compressed data of "X" can be
		 * one file (D-325), and which group it belongs to cannot be told,
		 * so there is no safe conversion between the two yet.
		 */
		if (SrcHash.gh_type == HASHGRP_HIER &&
		    DstHash.gh_type == HASHGRP_HIER &&
		    SrcHash.gh_hierfull != DstHash.gh_hierfull) {
		    printf("Cannot convert between hierarchy and hierarchy-full (not supported yet, D-325)\n");
		    Usage(av[0]);
		}
		Action |= ACT_CONVERT;
	    } else if (strcmp(ptr, "clean") == 0) {
		Action |= ACT_CLEAN;
	    } else {
		fprintf(stderr, "Unknown action: %s\n", ptr);
		Usage(av[0]);
	    }
	    continue;
	}
	ptr += 2;
	/*
	 * A letter that takes no value must stand alone, and the value of
	 * -d and -v must be a number: "-on" was -o without the dry run -n,
	 * "-vo" -v0 without -o (#527 r1, go-while's F1).
	 */
	if (ptr[-1] != 0 && *ptr != 0 && strchr("mnoV", ptr[-1]) != NULL) {
	    fprintf(stderr, "Unknown option: %s (-%c takes no value; give each option on its own)\n",
							ptr - 2, ptr[-1]);
	    Usage(av[0]);
	}
	if ((ptr[-1] == 'd' || ptr[-1] == 'v') && *ptr != 0) {
	    char *end;

	    (void)strtol(ptr, &end, 0);
	    if (*end != 0) {
		fprintf(stderr, "Unknown option: %s (the value of -%c is a number)\n",
							ptr - 2, ptr[-1]);
		Usage(av[0]);
	    }
	}
	switch(ptr[-1]) {
	case 'C':           /* parsed by LoadDiabloConfig */
	    if (*ptr == 0)
		++i;
	    break;
	case 'd':
	    DebugOpt = (*ptr) ? strtol(ptr, NULL, 0) : 1;
	    break;
	case 'f':
	    dbfile = (*ptr) ? ptr : av[++i];
	    break;
	case 'm':
	    FileCopy = 1;
	    break;
	case 'n':
	    ForReal = 0;
	    break;
	case 'o':
	    CleanOther = 1;
	    break;
	case 'V':
	    PrintVersion();
	    break;
	case 'v':
	    VerboseOpt = (*ptr) ? strtol(ptr, NULL, 0) : 1;
	    break;
	case 'w':
	    GroupMatch = (*ptr) ? ptr : av[++i];
	    break;
	default:
	    fprintf(stderr, "Unknown option: %s\n", ptr - 2);
	    Usage(av[0]);
	}
    }

    if (Action == 0)
	Usage(av[0]);

    /*
     * clean -o (D-337): the files of a group in its directory of the other
     * hierarchy layout are left alone by clean and dexpireover, as a
     * dreaderd started before readergrouphash was changed may still write
     * them (D-336).  They are removed only with dreaderd stopped, and
     * before anything is touched.  The admin keeps dreaderd stopped for
     * the whole run: the check is no lock (dreaderd removes its pid file
     * and socket when it starts), so it is asked again before each
     * removal (CleanOtherCheck()), which leaves a window of one file.
     */
    if (CleanOther) {
	char why[PATH_MAX + 128];

	if ((Action & ACT_CLEAN) == 0 || (Action & ACT_CONVERT)) {
	    fprintf(stderr, "-o is an option of clean only\n");
	    exit(1);
	}
	if (DOpts.ReaderGroupHashMethod.gh_type != HASHGRP_HIER) {
	    char hashStr[256];

	    fprintf(stderr, "clean -o: readergrouphash is %s, not hierarchy or hierarchy-full: there is no other hierarchy layout, nothing done\n",
				GetHash(&DOpts.ReaderGroupHashMethod, hashStr));
	    exit(1);
	}
	if (ReaderRunning(why, sizeof(why))) {
	    fprintf(stderr, "clean -o: dreaderd may be running (%s): stop it first, nothing done\n", why);
	    exit(1);
	}
    }

    /*
     * If we are converting, make sure that we set the default hash method
     * to the new one, so that we can do the correct type of clean otherwise
     * we are in serious trouble
     */
    if (Action & ACT_CONVERT) {
	char srcHashStr[256];	/* GetHash() needs about 150 */
	char dstHashStr[256];
	bcopy(&DstHash, &DOpts.ReaderGroupHashMethod, sizeof(DstHash));
	printf("Converting from %s to %s\n", GetHash(&SrcHash, srcHashStr),
					GetHash(&DstHash, dstHashStr));
    }

    /*
     * Open active file database
     */

    if (dbfile) {
	KDBActive = KPDBOpen(dbfile, O_RDWR);
    } else {
	KDBActive = KPDBOpen(PatDbExpand(ReaderDActivePat), O_RDWR);
    }
    if (KDBActive == NULL) {
	fprintf(stderr, "Unable to open dactive.kp\n");
	exit(1);
    }

    rsignal(SIGINT, sigInt);
    rsignal(SIGHUP, sigInt);
    rsignal(SIGTERM, sigInt);
    rsignal(SIGALRM, SIG_IGN);

    /*
     * scan dactive.kp
     */

    ScanActive(Action & ACT_CONVERT, 0);

    /*
     * An active range alone does not mean a reader ever wrote an over
     * file.  Judge the selected groups together, after the whole scan.
     * A destination naming the group can explain a rerun, but it cannot
     * rule out old files under a different source method.
     */
    noOverview = ConvMissing && !ConvFound;
    if (ConvMissing) {
	printf("Skipped %d nonempty group(s) without a source over file; check the source method and skipped groups before switching methods or running clean\n", ConvMissing);
	if (noOverview && !Failures)
	    printf("Conversion failed: no selected nonempty group matched a source or destination over file\n");
    }

    /*
     * A group that convert refused or did not reach keeps its files in the
     * old layout, and clean, which looks them up in the new one (DstHash),
     * would remove them as files of no group (#537 r4): clean runs only
     * after a conversion without failures, and of every group (not with
     * -w, which leaves the other groups in the old layout, #537 r1 F2).  A
     * signal during the scan ends the run in ScanInterrupted(), which
     * prints its own "Clean skipped" line; the "was interrupted" case here
     * is a signal after the scan's last check.
     */
    if ((Action & ACT_CLEAN) && (Action & ACT_CONVERT) && (Failures || MustExit)) {
	printf("Clean skipped: the conversion %s, the files of a group it did not move are still in the old layout; run clean after a conversion without failures\n",
				MustExit ? "was interrupted" : "failed");
	cleanSkipped = 1;
    } else if ((Action & ACT_CLEAN) && (Action & ACT_CONVERT) && GroupMatch) {
	printf("Clean skipped: -w limited the conversion, the files of the groups it does not name are still in the old layout; run clean after a conversion of every group\n");
	cleanSkipped = 1;
    } else if ((Action & ACT_CLEAN) && (Action & ACT_CONVERT) && ConvMissing) {
	printf("Clean skipped: a nonempty group had no source over file; clean could remove its old files\n");
	cleanSkipped = 1;
    } else if ((Action & ACT_CLEAN) && (Action & ACT_CONVERT) && ConvLeftovers) {
	/*
	 * #568 r3: an old directory can have a name of the new layout (a
	 * hierarchy directory "ab" is a crc bucket), and clean would remove
	 * a file there that the conversion named for the admin to check.
	 */
	printf("Clean skipped: the conversion left %d file(s) in the old layout that no group reads, named above, and clean could remove them; check them, then run clean\n",
								ConvLeftovers);
	cleanSkipped = 1;
    } else if (Action & ACT_CLEAN)
	CleanSpool(CleanDir);

    if (KDBActive)
	KPDBClose(KDBActive);

    if ((Action & ACT_CONVERT) && ForReal && !ConvMissing)
	printf("Don't forget to set the new hash method in diablo.config\n");
    if (Failures)
	printf("%d file operations failed\n", Failures);

    return((Failures || noOverview || cleanSkipped) ? 1 : 0);
}

/*
 * ConvertDestFree() - a move of convert may give the name path2 to the
 * file path1 (D-317): nothing is there, or it is path1 itself (one path, or
 * one file: two methods that give the group the same path, or a hard link;
 * rename() and MoveFile() then do nothing), or a symlink, which the move
 * replaces and does not follow (D-332).  Anything else at path2 is another
 * file, which rename() would replace: 0.  When path2 cannot be looked at
 * (lstat() fails otherwise than ENOENT, e.g. EACCES), 1: the move fails on
 * it with its own message.  Called in the group home (relative paths).
 */
static int
ConvertDestFree(const char *path1, const char *path2)
{
    struct stat st1;
    struct stat st2;

    if (lstat(path2, &st2) != 0)
	return(1);
    if (S_ISLNK(st2.st_mode) || strcmp(path1, path2) == 0)
	return(1);
    if (lstat(path1, &st1) == 0 &&
	st1.st_dev == st2.st_dev && st1.st_ino == st2.st_ino)
	return(1);
    return(0);
}

/*
 * ConvertAltFree() - path2 is the new name of the other variant of a data
 * block (plain or .gz) whose file the group does not have in the old layout,
 * path1 the old name of that variant (#537 r2).  Nothing moves onto path2, so
 * what is there stays next to the group's block, and dreaderd's
 * MakeOverHFile() opens the plain name before the .gz one: free only when
 * nothing is there (or it cannot be looked at, as in ConvertDestFree()), or
 * when path2 is path1 (one path in both layouts: the conversion leaves the
 * name as it was).  Unlike at a name a file is moved onto, a symlink is
 * another file here, wherever it points: no move replaces it, and the
 * group's own source file it might name is renamed away by the move.
 */
static int
ConvertAltFree(const char *path1, const char *path2)
{
    struct stat st;

    return(lstat(path2, &st) != 0 || strcmp(path1, path2) == 0);
}

/*
 * The names convert has given out in this run (D-317): ConvAssigned holds
 * the over file name (relative to the group home) of each group moved to a
 * crc or md5 name, so that a later group of the same hash does not get it
 * as well, also with -n, where nothing moves; ConvRaised holds the groups
 * whose ITER this run raised.  ITER is a new field (or one of another
 * length) in many records, and KPDBWrite() then appends a new copy of the
 * record, which the scan of ScanActive() reaches again: such a group is
 * not converted twice (with a crc or md5 source the file names of its new
 * iteration in the old layout can be the files of another group).
 * ConvMoved holds the crc or md5 source over file names this run moved
 * away: ConvertHash()'s walk goes on past them as past another group's file
 * (#537 check L1), as dreaderd still would on the old layout.  Only this
 * run's moves: what an earlier, stopped run moved is not known, so the walk
 * also looks a few iterations above a gap (CONV_GAP_LOOK, #537 L5).
 */
#define CONV_HSIZE	16384
#define CONV_ITER_TRIES	1000	/* iterations tried above a group's ITER */
#define CONV_ITER_MAX	999999	/* ITER is written as %06d */
#define CONV_GAP_LOOK	16	/* iterations looked at above a gap in the walk */

typedef struct ConvName {
    struct ConvName *cn_Next;
    char	cn_Name[1];
} ConvName;

static ConvName *ConvAssigned[CONV_HSIZE];
static ConvName *ConvRaised[CONV_HSIZE];
static ConvName *ConvMoved[CONV_HSIZE];
static int ConvStopped;		/* out of memory in ConvNameAdd() */

static int
ConvNameHas(ConvName **tab, const char *name)
{
    ConvName *cn;

    for (cn = tab[hhash(name).h1 & (CONV_HSIZE - 1)]; cn; cn = cn->cn_Next) {
	if (strcmp(cn->cn_Name, name) == 0)
	    return(1);
    }
    return(0);
}

/*
 * ConvNameAdd() - 0, or -1 when there is no memory: then the conversion
 * stops (ConvStopped: ScanActive() ends the scan after this group, with
 * its own message here, not the one of a signal), and the failure counted
 * skips the clean.  The callers before the moves move nothing of the group.
 */
static int
ConvNameAdd(ConvName **tab, const char *name)
{
    ConvName **pcn = &tab[hhash(name).h1 & (CONV_HSIZE - 1)];
    size_t len = strlen(name);
    ConvName *cn = malloc(sizeof(ConvName) + len);

    if (cn == NULL) {
	printf("Out of memory: the conversion stops at %s\n", name);
	++Failures;
	ConvStopped = 1;
	return(-1);
    }
    memcpy(cn->cn_Name, name, len + 1);
    cn->cn_Next = *pcn;
    *pcn = cn;
    return(0);
}

/*
 * MoveDestFree() - the check of MoveGroupFile() and MoveGroupBlock() before a
 * move to path2 (ConvertDestFree()): 1, or 0 with a message (failure counted).
 */
static int
MoveDestFree(char *path1, char *path2)
{
    if (ConvertDestFree(path1, path2))
	return(1);
    printf("Cannot move %s -> %s: another file is there, not replaced\n", path1, path2);
    ++Failures;
    return(0);
}

/*
 * Move one file to its new name, by copy (-m) or rename.  A failure is
 * reported and the group is not marked converted.  Another file at the new
 * name is not replaced (D-317): ConvertHash() checks every new name of the
 * group before the first move, and the move fails here on a file made at a
 * name after that check.  The check and the move are
 * two steps, so a file made at the name in between (by a process that must
 * not run during the conversion) is still replaced.
 */
int
MoveGroupFile(char *path1, char *path2)
{
    if (!MoveDestFree(path1, path2))
	return(-1);
    if (FileCopy) {
	if (MoveFile(path1, path2) != 0) {
	    printf("Cannot move %s -> %s\n", path1, path2);
	    ++Failures;
	    return(-1);
	}
    } else if (rename(path1, path2) != 0) {
	printf("Cannot rename %s -> %s (%s)\n", path1, path2, strerror(errno));
	++Failures;
	return(-1);
    }
    return(0);
}

/*
 * MoveGroupBlock() - move the files of one data block to their new names: the
 * plain file src -> dst if hasPlain, the compressed one srcGz -> dstGz if
 * hasGz.  A block with both (e.g. after an interrupted dexpireover -z) moves
 * all or nothing (#537 r3): a block moved by half, its plain file at the new
 * name and its .gz one at the old, is refused by every later run, which takes
 * the moved file for another file at the name of the variant the group does
 * not have (ConvertAltFree()).  With -m both files are copied before either
 * source is removed, and a failed second copy removes the first; with rename()
 * a failed second rename renames the first back.  So a failed copy or rename
 * leaves the whole block at its old names, as long as the undo works.  If
 * the undo fails too, the message names both files, the block stays split
 * and the admin moves the file back by hand.  With -m, once both copies are
 * made the sources are removed: when removing the plain one fails, both
 * copies are removed again; when only removing the .gz one fails, both copies
 * stay at the new names and the old .gz file stays too, and the message says
 * to remove it by hand.  0, or -1 with a message (failures counted).
 */
static int
MoveGroupBlock(char *src, char *dst, char *srcGz, char *dstGz, int hasPlain, int hasGz)
{
    int r1;
    int r2;

    if (!hasPlain || !hasGz) {
	if (hasPlain)
	    return(MoveGroupFile(src, dst));
	return(hasGz ? MoveGroupFile(srcGz, dstGz) : 0);
    }
    if (!MoveDestFree(src, dst) || !MoveDestFree(srcGz, dstGz))
	return(-1);
    if (!FileCopy) {
	if (rename(src, dst) != 0) {
	    printf("Cannot rename %s -> %s (%s)\n", src, dst, strerror(errno));
	    ++Failures;
	    return(-1);
	}
	if (rename(srcGz, dstGz) != 0) {
	    printf("Cannot rename %s -> %s (%s)\n", srcGz, dstGz, strerror(errno));
	    ++Failures;
	    if (rename(dst, src) != 0)
		printf("Cannot rename %s back to %s (%s): the block is split, move it back by hand (%s is still at its old name)\n",
					dst, src, strerror(errno), srcGz);
	    return(-1);
	}
	return(0);
    }
    /* CopyFile() 1: the names are one file, nothing to copy or remove */
    if ((r1 = CopyFile(src, dst)) < 0) {
	printf("Cannot move %s -> %s\n", src, dst);
	++Failures;
	return(-1);
    }
    if ((r2 = CopyFile(srcGz, dstGz)) < 0) {
	printf("Cannot move %s -> %s\n", srcGz, dstGz);
	++Failures;
	if (r1 == 0 && unlink(dst) != 0)
	    printf("Cannot remove the copy %s (%s): remove it by hand, %s is still there\n",
					dst, strerror(errno), src);
	return(-1);
    }
    if (r1 == 0 && unlink(src) != 0) {
	printf("Cannot move %s -> %s: unable to remove %s (%s)\n", src, dst, src, strerror(errno));
	++Failures;
	if (unlink(dst) != 0)
	    printf("Cannot remove the copy %s (%s): remove it by hand, %s is still there\n",
					dst, strerror(errno), src);
	if (r2 == 0 && unlink(dstGz) != 0)
	    printf("Cannot remove the copy %s (%s): remove it by hand, %s is still there\n",
					dstGz, strerror(errno), srcGz);
	return(-1);
    }
    if (r2 == 0 && unlink(srcGz) != 0) {
	printf("Cannot move %s -> %s: unable to remove %s (%s), it is copied, remove it by hand\n",
				srcGz, dstGz, srcGz, strerror(errno));
	++Failures;
	return(-1);
    }
    return(0);
}

/*
 * ConvertIter() - the iteration of group in the crc or md5 layout dstHash
 * (D-317).  The file names of groups with the same hash differ only by the
 * iteration, and the hierarchy layouts have no iteration in their names: two
 * such groups can both have ITER 0 after a conversion to hierarchy and back,
 * or a group made on the hierarchy spool, and collisions differ between crc
 * and md5.  As dreaderd's OpenOverInfo() does when the over file at a
 * group's name is another group's, the iteration goes up from the group's
 * ITER until the over file name is free: no file there (ConvertDestFree()
 * with the group's own over file ovSrc) and not given to another group in
 * this run.  Only the over file name decides, as in dreaderd: a data file
 * name taken while the over file name is free stops the group before
 * anything moves (ConvertDataTaken()).  The lowest iterations are not
 * looked at, and an ITER above what is needed is kept.  Returns the
 * iteration and its over file name in ovDst; the first taken name in taken
 * ("" when the ITER is kept); -1 when none of CONV_ITER_TRIES iterations is
 * free (or the next would be above CONV_ITER_MAX); -2 when the over file at
 * a name names the group (in taken): a copy that a convert -m stopped
 * before it removed the source left, or a second over file of the group,
 * where going up would leave the group's moved data files behind (#537
 * check L2).
 */
static int
ConvertIter(const char *group, GroupHashType *dstHash, int iter, const char *ovSrc,
				char *ovDst, size_t dstSize, char *taken, size_t takenSize)
{
    int n;

    taken[0] = 0;
    for (n = iter; ; ++n) {
	snprintf(ovDst, dstSize, "%s", GFName(group, GRPFTYPE_OVER, 0, 1, n, dstHash));
	if (!ConvNameHas(ConvAssigned, ovDst) && ConvertDestFree(ovSrc, ovDst))
	    return(n);
	if (OverPathGroup(ovDst, group, NULL, 0, NULL, 0) == 1) {
	    snprintf(taken, takenSize, "%s", ovDst);
	    return(-2);
	}
	if (taken[0] == 0)
	    snprintf(taken, takenSize, "%s", ovDst);
	if (n - iter + 1 >= CONV_ITER_TRIES || n >= CONV_ITER_MAX)
	    return(-1);
    }
}

/*
 * ActiveRange() - the group name is in the active file now: 1, with its NB
 * and NE in *begNo and *endNo when they are not NULL (-1 for a field the
 * record lacks, as ScanActive() reads them); 0 when it is not there.  The
 * file itself is asked, as dexpireover's activeHas() does, so a group that
 * the scan of ScanActive() has not reached yet, or that -w leaves out, is
 * found too.
 */
static int
ActiveRange(const char *name, artno_t *begNo, artno_t *endNo)
{
    int recLen;
    const char *rec = KPDBReadRecord(KDBActive, name, KP_LOCK, &recLen);

    if (rec == NULL)
	return(0);
    if (begNo != NULL)
	*begNo = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL, 10);
    if (endNo != NULL)
	*endNo = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    return(1);
}

/*
 * ActiveIter() - the iteration number (ITER) of the group name in the
 * active file, 0 when it has none or is not there.
 */
static int
ActiveIter(const char *name)
{
    int recLen;
    int iter;
    const char *rec = KPDBReadRecord(KDBActive, name, KP_LOCK, &recLen);

    if (rec == NULL)
	return(0);
    iter = (int)strtoul(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    return(iter);
}

/*
 * HierGzPair() - the group whose data file names meet those of group in the
 * hierarchy layout method (D-325).  Plain hierarchy leaves a component of
 * one character out of the directory (FindGroupDir()), so a group X whose
 * last component has one character and the group X.gz have their files in
 * one directory (e2e.x and e2e.x.gz in e2e/, x and x.gz at the top of the
 * group home), and "d.<n>.X.gz" is the name of X's compressed data and of
 * X.gz's plain data at once.  gz gets "<group>.gz" when that group is in
 * the active file and its plain data names are group's compressed data
 * names; plain gets group without its ".gz" when that group is in the
 * active file and its compressed data names are group's plain data names;
 * "" otherwise (hierarchy-full, crc and md5 never give two groups one
 * name).  The directory part of a data name is the same for every block,
 * so the names of block 0 are compared.
 */
static void
HierGzPair(const char *group, GroupHashType *method, char *gz, size_t gzSize,
						char *plain, size_t plainSize)
{
    size_t len = strlen(group);
    char mine[PATH_MAX];
    char name[PATH_MAX];
    char z[PATH_MAX];
    int n;

    gz[0] = 0;
    plain[0] = 0;
    if (method->gh_type != HASHGRP_HIER)
	return;
    n = snprintf(mine, sizeof(mine), "%s", GFName(group, GRPFTYPE_DATA, 0, 1, 0, method));
    if (n < 0 || (size_t)n + 3 >= sizeof(mine))
	return;
    /* group is X: X.gz's plain data name is "<X's plain data name>.gz" */
    n = snprintf(name, sizeof(name), "%s.gz", group);
    if (n > 0 && (size_t)n < gzSize &&
	snprintf(z, sizeof(z), "%s.gz", mine) < (int)sizeof(z) &&
	strcmp(GFName(name, GRPFTYPE_DATA, 0, 1, 0, method), z) == 0 &&
	ActiveRange(name, NULL, NULL))
	snprintf(gz, gzSize, "%s", name);
    /* group is X.gz: its plain data name is "<X's plain data name>.gz" */
    if (len > 3 && strcmp(group + len - 3, ".gz") == 0 && len - 3 < plainSize) {
	snprintf(name, sizeof(name), "%.*s", (int)(len - 3), group);
	n = snprintf(z, sizeof(z), "%s.gz", GFName(name, GRPFTYPE_DATA, 0, 1, 0, method));
	if (n > 0 && (size_t)n < sizeof(z) && strcmp(z, mine) == 0 &&
	    ActiveRange(name, NULL, NULL))
	    snprintf(plain, plainSize, "%s", name);
    }
}

/*
 * GzMagic() - the file path begins with the gzip magic bytes 0x1f 0x8b: 1;
 * with other bytes, or it is shorter than two bytes: 0; -1 when it cannot
 * be read, or is no regular file.  The article headers that dreaderd writes
 * into a plain data file never begin with them.  The file is opened first
 * and then looked at (fstat()), so what is read is what was checked; with
 * O_NONBLOCK a FIFO at the name does not hold the open (it has no effect on
 * reading a regular file).
 */
static int
GzMagic(const char *path)
{
    unsigned char magic[2];
    struct stat st;
    ssize_t n;
    int fd;

    if ((fd = open(path, O_RDONLY | O_NONBLOCK)) < 0)
	return(-1);
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
	close(fd);
	return(-1);
    }
    n = read(fd, magic, sizeof(magic));
    close(fd);
    if (n < 0)
	return(-1);
    return(n == 2 && magic[0] == 0x1f && magic[1] == 0x8b);
}

/*
 * SameBytes() - the regular files a and b have the same contents: 1; else,
 * also when one of them cannot be read or is no regular file, 0.  Both are
 * opened first and then looked at (fstat()), so the files compared are the
 * ones checked (a stat() by name before the open() could look at another
 * file than the one opened); O_NONBLOCK as in GzMagic().
 */
static int
SameBytes(const char *a, const char *b)
{
    char ba[8192];
    char bb[8192];
    struct stat sa;
    struct stat sb;
    int fa;
    int fb;
    int same = 0;

    if ((fa = open(a, O_RDONLY | O_NONBLOCK)) < 0)
	return(0);
    if ((fb = open(b, O_RDONLY | O_NONBLOCK)) < 0) {
	close(fa);
	return(0);
    }
    if (fstat(fa, &sa) != 0 || fstat(fb, &sb) != 0 || !S_ISREG(sa.st_mode) ||
	!S_ISREG(sb.st_mode) || sa.st_size != sb.st_size) {
	close(fa);
	close(fb);
	return(0);
    }
    for (;;) {
	ssize_t na = read(fa, ba, sizeof(ba));
	ssize_t nb;
	ssize_t got = 0;

	if (na <= 0) {
	    same = (na == 0 && read(fb, bb, 1) == 0);
	    break;
	}
	while (got < na && (nb = read(fb, bb + got, na - got)) > 0)
	    got += nb;
	if (got != na || memcmp(ba, bb, na) != 0)
	    break;
    }
    close(fa);
    close(fb);
    return(same);
}

/*
 * PairBlockOf() - D-407: artBase is the base of a data block of the group g
 * in the hierarchy layout method within its article range: g is in the
 * active file with NB <= NE, has an over file in this layout, artBase is a
 * multiple of its articles per data file (from the over file's header, as
 * ConvertHash() reads it) and the block holds an article of NB..NE.  When
 * the header cannot be read, any base up to NE counts.  1 when so, else 0.
 * Called in the group home.
 */
static int
PairBlockOf(const char *g, GroupHashType *method, artno_t artBase)
{
    char ov[PATH_MAX];
    struct stat st;
    OverHead oh;
    artno_t begNo;
    artno_t endNo;
    artno_t mask;
    int r;

    if (!ActiveRange(g, &begNo, &endNo) || begNo > endNo)
	return(0);
    if (snprintf(ov, sizeof(ov), "%s", GFName(g, GRPFTYPE_OVER, 0, 1, 0, method)) >= (int)sizeof(ov))
	return(0);
    /* no over file: g has nothing to read, and convert skips it */
    if (stat(ov, &st) != 0 && (errno == ENOENT || errno == ENOTDIR))
	return(0);
    if ((r = ReadOverHead(ov, &oh, NULL, 0)) != 0 && r != -4)
	return(artBase <= endNo);
    mask = OverHeadDataEntries(&oh) - 1;	/* -4: all zero, OD_HARTS */
    return((artBase & mask) == 0 && artBase >= (begNo & ~mask) &&
					artBase <= (endNo & ~mask));
}

/*
 * PairGzOwner() - D-407: whose the file path is, the compressed data name of
 * the block artBase of the group x and the plain data file name of that
 * block of the group xgz ("<x>.gz") in the hierarchy layout method (a pair
 * of HierGzPair()).  The same is asked whichever of the two groups is being
 * converted, from both groups' ranges and block sizes, so that the answer
 * does not depend on the order of the active file:
 *   xgz reads it: the block is one of xgz's range;
 *   x reads it: the block is one of x's range (PairBlockOf()), x has no
 *	plain data file of it (dreaderd's MakeOverHFile() then opens path as
 *	x's compressed data), and path holds gzip data or cannot be read
 *	(GzMagic()).
 * PAIR_GZ when xgz reads it and x does not: xgz's plain data; PAIR_BOTH
 * when both do: whose it is cannot be told; PAIR_X when xgz has no article
 * in the block and path holds gzip data (or cannot be read) at a block of
 * x's range: x's compressed block (made by a dexpireover -z from before
 * D-318, or moved there by a convert into plain hierarchy), which x reads,
 * or a second, compressed copy beside x's plain file, which then moves with
 * it (#568 r2: it stayed in the old layout, unreported); PAIR_NONE when
 * neither group reads it and it is not x's: it stays in the old layout, and
 * ConvertHash() names it.  *unread is set when path could not be read.
 */
#define PAIR_GZ		0
#define PAIR_X		1
#define PAIR_BOTH	2
#define PAIR_NONE	3

static int
PairGzOwner(const char *x, const char *xgz, GroupHashType *method, artno_t artBase,
						const char *path, int *unread)
{
    struct stat st;
    int xPlain;
    int inGz;
    int gz;

    *unread = 0;
    xPlain = (stat(GFName(x, GRPFTYPE_DATA, artBase, 1, 0, method), &st) == 0);
    inGz = PairBlockOf(xgz, method, artBase);
    if (inGz && xPlain)
	return(PAIR_GZ);		/* dreaderd reads x's plain data file */
    if (!PairBlockOf(x, method, artBase))
	return(inGz ? PAIR_GZ : PAIR_NONE);
    if ((gz = GzMagic(path)) == 0)	/* not gzip data: not x's compressed data */
	return(inGz ? PAIR_GZ : PAIR_NONE);
    *unread = (gz < 0);
    return(inGz ? PAIR_BOTH : PAIR_X);
}

/*
 * ConvertPairClaimed() - D-407: before anything of group moves out of the
 * hierarchy source layout srcHash, each block of its range begNo..endNo
 * whose file is also a file of the other group of a pair (HierGzPair():
 * gzPair, whose plain data is at group's compressed data names, or
 * plainPair, whose compressed data names are group's plain data names) is
 * looked at with PairGzOwner(): when both groups read the file (PAIR_BOTH),
 * 1, with the reason in msg and what to do in hint; then neither group of
 * the pair is converted, in either order of the active file: such a block
 * is in the range of both, so the loop of each meets it, and both ask
 * PairGzOwner() the same.  0 when no block is so.
 */
static int
ConvertPairClaimed(const char *group, GroupHashType *srcHash, const char *gzPair,
			const char *plainPair, artno_t begNo, artno_t endNo,
			int dataEntriesMask, char *msg, size_t msgSize,
			char *hint, size_t hintSize)
{
    artno_t artBase;

    if (begNo > endNo)
	return(0);
    for (artBase = begNo & ~dataEntriesMask; ; artBase += dataEntriesMask + 1) {
	char src[PATH_MAX];
	char srcGz[PATH_MAX];
	char xPlain[PATH_MAX];
	struct stat st;
	const char *x = NULL;
	const char *xgz = NULL;
	const char *path = NULL;
	int unread = 0;

	if (snprintf(src, sizeof(src), "%s", GFName(group, GRPFTYPE_DATA, artBase, 1, 0, srcHash)) >= (int)sizeof(src) ||
	    snprintf(srcGz, sizeof(srcGz), "%s.gz", src) >= (int)sizeof(srcGz))
	    return(0);			/* ConvertHash() refuses the long name */
	if (gzPair[0] && stat(srcGz, &st) == 0 &&
	    PairGzOwner(group, gzPair, srcHash, artBase, srcGz, &unread) == PAIR_BOTH) {
	    x = group;
	    xgz = gzPair;
	    path = srcGz;
	} else if (plainPair[0] && stat(src, &st) == 0 &&
	    PairGzOwner(plainPair, group, srcHash, artBase, src, &unread) == PAIR_BOTH) {
	    x = plainPair;
	    xgz = group;
	    path = src;
	}
	if (x != NULL) {
	    snprintf(xPlain, sizeof(xPlain), "%s", GFName(x, GRPFTYPE_DATA, artBase, 1, 0, srcHash));
	    if (snprintf(msg, msgSize, "%s is the plain data file of the group %s and the compressed data of %s for a block of the articles of both, %s has no plain data file %s for it (D-325), and the file %s: whose it is cannot be told",
				path, xgz, x, x, xPlain,
				unread ? "cannot be read" : "holds gzip data") < 0 ||
		snprintf(hint, hintSize, "if it is the compressed data of %s, decompress it to %s and remove it, then run convert again",
				x, xPlain) < 0)
		hint[0] = 0;
	    return(1);
	}
	/* no base past the block of endNo is computed: it may be above LL_MAX */
	if (artBase >= (endNo & ~dataEntriesMask))
	    break;
    }
    return(0);
}

/*
 * ConvertPairDest() - D-408: in a plain hierarchy destination dstHash the
 * compressed data name of a group X whose X.gz is in the active file is
 * X.gz's plain data file name (HierGzPair(): dstGzPair), so no compressed
 * block of X can be moved there: it would take X.gz's name, and dreaderd
 * would write X.gz's articles of that block into it (dexpireover -z keeps
 * X's data plain in that layout for the same reason, D-318).  A group X
 * with the compressed file of a block of its range in the old layout
 * (srcHash, iteration iter: its own names, ConvertHash() found its over
 * file there) is not converted, whichever group the active file lists
 * first and whatever is at the new names, so also with -n, where nothing
 * reserves the names of a group checked before: 1 with the reason in msg
 * and what to do in hint (keep the block plain; when the old layout has
 * both files of the block, dreaderd reads the plain one, and the two may
 * differ, so neither is to be written over or removed unseen).  0 when it
 * has none.
 */
static int
ConvertPairDest(const char *group, const char *dstGzPair, GroupHashType *srcHash,
		GroupHashType *dstHash, int iter, artno_t begNo, artno_t endNo,
		int dataEntriesMask, char *msg, size_t msgSize, char *hint, size_t hintSize)
{
    artno_t artBase;

    if (begNo > endNo)
	return(0);
    for (artBase = begNo & ~dataEntriesMask; ; artBase += dataEntriesMask + 1) {
	char src[PATH_MAX];
	char srcGz[PATH_MAX];
	char dstGz[PATH_MAX];
	struct stat st;
	int r;

	if (snprintf(src, sizeof(src), "%s", GFName(group, GRPFTYPE_DATA, artBase, 1, iter, srcHash)) >= (int)sizeof(src) ||
	    snprintf(srcGz, sizeof(srcGz), "%s.gz", src) >= (int)sizeof(srcGz) ||
	    snprintf(dstGz, sizeof(dstGz), "%s.gz", GFName(group, GRPFTYPE_DATA, artBase, 1, 0, dstHash)) >= (int)sizeof(dstGz))
	    return(0);			/* ConvertDataTaken() refuses the long name */
	if (stat(srcGz, &st) == 0) {
	    if (stat(src, &st) == 0)
		r = snprintf(hint, hintSize, "the block has two files, %s and %s, both of %s, and dreaderd reads %s: they may differ, so compare them (gzip -dc %s | cmp - %s); then move %s out of the group home (keep it if they differ) and run convert again",
				src, srcGz, group, src, srcGz, src, srcGz);
	    else
		r = snprintf(hint, hintSize, "keep the block plain: decompress %s to %s and remove %s, then run convert again",
				srcGz, src, srcGz);
	    if (r < 0 ||
		snprintf(msg, msgSize, "its data block %s is compressed, and in plain hierarchy its compressed data name %s is the plain data file name of the group %s (D-325)",
				srcGz, dstGz, dstGzPair) < 0)
		msg[0] = 0;
	    return(1);
	}
	/* no base past the block of endNo is computed: it may be above LL_MAX */
	if (artBase >= (endNo & ~dataEntriesMask))
	    break;
    }
    return(0);
}

/*
 * OldIterOf() - D-408, #568 r3: the iteration of the group x's files in the
 * old layout srcHash, as ConvertHash() finds it, when that is x's ITER: its
 * over file at ITER names x, or has a header that names no group (version
 * 1) or is all zero, which ConvertHash() takes as x's.  1 with ITER in
 * *iter; 0 (ITER in *iter) when that is not shown: no over file there, one
 * of another group, or a header that cannot be read; ConvertHash() then
 * goes up past it, or skips or refuses x.  Called in the group home.
 */
static int
OldIterOf(const char *x, GroupHashType *srcHash, int *iter)
{
    OverHead oh;
    int r;

    *iter = ActiveIter(x);
    r = ReadOverHead(GFName(x, GRPFTYPE_OVER, 0, 1, *iter, srcHash), &oh, NULL, 0);
    return(r == -4 || (r == 0 && OverHeadGroup(&oh, x, NULL, 0) != 0));
}

/*
 * ConvertPairHint() - D-408: the hint for the group X.gz, whose new plain
 * data name dst holds another file, when dst is also the compressed data
 * name of the group X (plainPair) in a plain hierarchy destination dstHash;
 * src and srcGz are X.gz's names of the block artBase in the old layout
 * srcHash, hasPlain and hasGz whether it has them.  This run never moves a
 * compressed block of X there (ConvertPairDest()), so the file is from an
 * earlier run or another program.  Only what is shown is said, and no file
 * whose owner is not shown is to be removed or written over: a file with
 * the bytes of src is X.gz's own copy, left by a convert -m stopped before
 * it removed src; with only srcGz in the old layout, a dstGz with the bytes
 * of srcGz shows that a convert -m copied the block, but not that dst is
 * the plain file of that copy, which dreaderd reads first, so dst is to be
 * checked before srcGz goes (#568 r2); a file that is no gzip data may be
 * X.gz's plain file that a convert stopped between its two renames left
 * there.  Gzip data: a file with the bytes of X's compressed file at its
 * old name is a copy of it (X's own refusal says how to keep the block
 * plain in the old layout, the one way given, #568 r2); the old name is
 * the one of the iteration ConvertHash() would find, and where that is not
 * shown to be X's ITER (OldIterOf()) the hint says that whose the file is
 * could not be established (#568 r3); next to X's plain
 * data file at its new name it is not to be decompressed onto that file
 * (dreaderd reads that one for X, and the two may differ); with X
 * converted and no plain file of the block it may be X's only copy, to be
 * decompressed; with X not converted it is no copy of X's old file, and it
 * is not to be decompressed here.  Else whose the file is cannot be told.
 * 1 with the hint.
 */
static int
ConvertPairHint(const char *plainPair, GroupHashType *srcHash, GroupHashType *dstHash,
		artno_t artBase, const char *dst, const char *dstGz,
		const char *src, const char *srcGz, int hasPlain, int hasGz,
		char *hint, size_t hintSize)
{
    char xPlain[PATH_MAX];
    char xOldGz[PATH_MAX];
    char xOver[PATH_MAX];
    struct stat st;
    const char *isGz;
    int gz;
    int r;

    snprintf(xPlain, sizeof(xPlain), "%.*s", (int)(strlen(dst) - 3), dst);
    gz = GzMagic(dst);
    isGz = (gz > 0) ? "is gzip data" : "cannot be read";
    if (hasPlain && SameBytes(dst, src))
	r = snprintf(hint, hintSize, "%s is a copy of %s (the same bytes), left by a convert -m stopped before it removed %s: remove the copy %s and run convert again",
				dst, src, src, dst);
    else if (!hasPlain && hasGz && lstat(dstGz, &st) == 0 && SameBytes(dstGz, srcGz))
	/* dst is not shown to be of the copy: dreaderd reads it first (#568 r2) */
	r = snprintf(hint, hintSize, "%s has the bytes of %s: a convert -m stopped before it removed %s copied this block, and %s should be the plain file of the same copy, which dreaderd reads before %s: check that %s holds this group's data of the block; if it does, remove %s and run convert again; if not, move %s out of the group home and remove %s, the copy, then run convert again",
				dstGz, srcGz, srcGz, dst, dstGz, dst, srcGz, dst, dstGz);
    else if (!hasPlain && hasGz && gz == 0 && lstat(dstGz, &st) != 0)
	r = snprintf(hint, hintSize, "%s is no gzip data, so not the compressed data of the group %s (D-325): it may be the group's own plain data file, left there by a convert stopped between the moves of the plain and the .gz file of the block; if it is, move it back to %s and run convert again",
				dst, plainPair, src);
    else if (gz != 0) {
	/*
	 * X's data of this block: in the old layout while X is not converted
	 * (its over file is not at its new name), where its own refusal
	 * (ConvertPairDest()) says how to keep a compressed block plain; one
	 * way only, so that X does not end with a plain file in both layouts
	 * (#568 r2).  The old name is that of X's ITER, as dreaderd names it.
	 */
	int xIter;
	int known = OldIterOf(plainPair, srcHash, &xIter);

	snprintf(xOldGz, sizeof(xOldGz), "%s.gz",
		GFName(plainPair, GRPFTYPE_DATA, artBase, 1, xIter, srcHash));
	snprintf(xOver, sizeof(xOver), "%s", GFName(plainPair, GRPFTYPE_OVER, 0, 1, 0, dstHash));
	if (known && SameBytes(dst, xOldGz))
	    r = snprintf(hint, hintSize, "%s is a copy of %s (the same bytes), the compressed data of the group %s, which is still at its old name, left by a convert -m stopped before it removed it (D-325): keep %s, move the copy out of the group home, and run convert again; %s itself is converted once that block is plain, as its own message says",
				dst, xOldGz, plainPair, xOldGz, plainPair);
	else if (lstat(xPlain, &st) == 0)
	    r = snprintf(hint, hintSize, "%s %s, and in plain hierarchy it is also the compressed data name of the group %s, which has the plain data file %s of this block, read by dreaderd for it (D-325): do not remove it, and do not decompress it onto %s, as the two may differ; compare them and move it out of the group home once you know it is not needed, then run convert again",
				dst, isGz, plainPair, xPlain, xPlain);
	else if (stat(xOver, &st) == 0)
	    r = snprintf(hint, hintSize, "%s %s, and in plain hierarchy it is also the compressed data name of the group %s, which is converted and has no plain data file %s of this block (D-325): if it is the compressed data of %s, decompress it to %s and remove it, then run convert again",
				dst, isGz, plainPair, xPlain, plainPair, xPlain);
	else if (known)
	    r = snprintf(hint, hintSize, "%s %s, and in plain hierarchy it is also the compressed data name of the group %s, which is not converted yet (D-325), and it is no copy of %s: do not remove it and do not decompress it here; compare it with the data of %s of this block in the old layout, and move it out of the group home once you know it is not needed, then run convert again",
				dst, isGz, plainPair, xOldGz, plainPair);
	else
	    /* #568 r3: the old file compared would not be the one convert moves */
	    r = snprintf(hint, hintSize, "%s %s, and in plain hierarchy it is also the compressed data name of the group %s, which is not converted yet (D-325); whose it is could not be established, as the old files of %s are not shown to be at its iteration number %d: do not remove it and do not decompress it here; compare it with the data of %s of this block in the old layout, and move it out of the group home once you know it is not needed, then run convert again",
				dst, isGz, plainPair, plainPair, xIter, plainPair);
    } else
	r = snprintf(hint, hintSize, "%s is no gzip data and not a copy of the group's own data file, and in plain hierarchy it is also the compressed data name of the group %s (D-325): whose it is cannot be told; do not remove it, and move it out of the group home once you know whose it is, then run convert again",
				dst, plainPair);
    if (r < 0)
	hint[0] = 0;
    return(1);
}

/*
 * ConvertDataTaken() - the check of the data file names of group in the new
 * layout before any of its files moves (D-317): 1 and the first name that
 * holds another file in taken, 0 when none does, -1 when a name is too long.
 * Each data block of the range whose file the group has in the old layout
 * is looked at (not a block whose file an earlier, stopped run moved
 * already: that file is the group's, D-151), and both names of the block,
 * the plain and the .gz one, whichever of them the group has: dreaderd's
 * MakeOverHFile() opens the plain name first and the .gz name only when
 * there is no plain file, so another file at either name would be replaced
 * by the group's data or shadow it.  The name of a variant the group has is
 * checked as MoveGroupFile() checks it (ConvertDestFree(): not taken are
 * the group's own file of one path or inode and a symlink, which the move
 * replaces, D-332); the name of the variant it does not have with
 * ConvertAltFree(), where a symlink is taken (#537 r2).  A
 * group stopped here keeps every file in the old layout, and a second run,
 * after the other file is gone, converts it: the iteration is not raised for
 * a data file name, because only the over file name tells whose a name is
 * (dreaderd looks at the over file only), and a data file of no group left at
 * a free over file name of the new layout would be found by the next group
 * that dreaderd or convert gives that name.  The blocks are those of
 * begNo..endNo, as ConvertHash() moves them (the last one holds endNo).
 * hint gets a line for the admin when a regular file is at the taken name
 * and may be the group's own (else ""): at the new plain name of a block
 * that has only its .gz file in the old layout, the plain file renamed by a
 * run stopped between the two renames of MoveGroupBlock() (#537 r1 F6), or,
 * with the new .gz name taken too, both copies of a -m run stopped between
 * its two unlinks; at a name a file moves onto, a copy of a -m run stopped
 * before it removed the source (#537 check L4).  None of these when the
 * new plain name of the group X.gz is also the compressed data name of the
 * group X in a plain hierarchy destination (dstPlainPair): the file may be
 * X's data, and ConvertPairHint() says only what it shows (D-408).  There
 * the .gz name of a group X whose X.gz is in the active file (dstGzPair)
 * is X.gz's plain data name: X with a compressed block is refused before
 * (ConvertPairDest()), and when X has only the plain file of a block, the
 * file of X.gz at that name stays beside X's block, as it does in that
 * layout (dreaderd reads X's plain file first, and dexpireover -z keeps X's
 * data plain there, D-318), so the name is not looked at; it refused X
 * when the active file listed X.gz first.  gzPair: with a hierarchy source,
 * the group whose plain data files are at the group's .gz data names
 * (D-407); such a file is the group's compressed block only when
 * PairGzOwner() says so, as ConvertHash() moves it.
 */
static int
ConvertDataTaken(const char *group, GroupHashType *srcHash, GroupHashType *dstHash,
			int iter, int newIter, artno_t begNo, artno_t endNo,
			int dataEntriesMask, const char *gzPair, const char *dstGzPair,
			const char *dstPlainPair, char *taken, size_t takenSize,
			char *hint, size_t hintSize)
{
    artno_t artBase;

    hint[0] = 0;
    if (begNo > endNo)
	return(0);
    for (artBase = begNo & ~dataEntriesMask; ; artBase += dataEntriesMask + 1) {
	char src[PATH_MAX];
	char srcGz[PATH_MAX];
	char dst[PATH_MAX];
	char dstGz[PATH_MAX];
	const char *name = NULL;
	struct stat st;
	int hasPlain;
	int hasGz;

	if (snprintf(src, sizeof(src), "%s", GFName(group, GRPFTYPE_DATA, artBase, 1, iter, srcHash)) >= (int)sizeof(src) ||
	    snprintf(dst, sizeof(dst), "%s", GFName(group, GRPFTYPE_DATA, artBase, 1, newIter, dstHash)) >= (int)sizeof(dst) ||
	    snprintf(srcGz, sizeof(srcGz), "%s.gz", src) >= (int)sizeof(srcGz) ||
	    snprintf(dstGz, sizeof(dstGz), "%s.gz", dst) >= (int)sizeof(dstGz))
	    return(-1);
	/* the group's files are looked for as ConvertHash() moves them */
	hasPlain = (stat(src, &st) == 0);
	hasGz = (stat(srcGz, &st) == 0);
	if (hasGz && gzPair[0]) {
	    int unread;

	    hasGz = (PairGzOwner(group, gzPair, srcHash, artBase, srcGz, &unread) == PAIR_X);
	}
	if (hasPlain || hasGz) {
	    if (hasPlain ? !ConvertDestFree(src, dst) : !ConvertAltFree(src, dst))
		name = dst;
	    else if (hasGz ? !ConvertDestFree(srcGz, dstGz) :
			     !dstGzPair[0] && !ConvertAltFree(srcGz, dstGz))
		name = dstGz;
	    if (name) {
		snprintf(taken, takenSize, "%s", name);
		if (lstat(name, &st) == 0 && S_ISREG(st.st_mode)) {
		    if (dstPlainPair[0] && name == dst)
			ConvertPairHint(dstPlainPair, srcHash, dstHash, artBase, dst, dstGz, src, srcGz,
						hasPlain, hasGz, hint, hintSize);
		    else if (name == dst && !hasPlain && lstat(dstGz, &st) != 0)
			snprintf(hint, hintSize, "%s may be the group's own plain data file, left there by a convert stopped between the moves of the plain and the .gz file of the block: then move it back to %s and run convert again",
								dst, src);
		    else if (name == dst && !hasPlain)
			snprintf(hint, hintSize, "%s and %s may be the group's own block, copied by a convert -m stopped before it removed %s: then remove %s and run convert again",
								dst, dstGz, srcGz, srcGz);
		    else if (name == dst || hasGz)
			snprintf(hint, hintSize, "%s may be a copy of %s left by a convert -m stopped before it removed it: then remove the copy and run convert again",
								name, name == dst ? src : srcGz);
		}
		return(1);
	    }
	}
	/* no base past the block of endNo is computed: it may be above LL_MAX */
	if (artBase >= (endNo & ~dataEntriesMask))
	    break;
    }
    return(0);
}

void
ConvertHash(const char *group, GroupHashType *srcHash, GroupHashType *dstHash, int iter, artno_t begNo, artno_t endNo)
{
    char path1[PATH_MAX];
    char path2[PATH_MAX];
    char ovSrc[PATH_MAX];
    char ovDst[PATH_MAX];
    char dir[PATH_MAX];
    char taken[PATH_MAX];
    char other[PATH_MAX];
    char hint[5 * PATH_MAX + 512];
    char msg[4 * PATH_MAX + 256];
    char gzPair[PATH_MAX];
    char plainPair[PATH_MAX];
    char dstGzPair[PATH_MAX];
    char dstPlainPair[PATH_MAX];
    char why[256];
    const char *tooLong;
    int rh;
    OverHead oh;
    struct stat st;
    artno_t artBase;
    int dataEntriesMask;
    int srcIter;
    int n;
    int newIter = iter;

    if (chdir(PatExpand(GroupHomePat)) != 0) {
	printf("Unable to chdir %s (%s)\n", PatExpand(GroupHomePat), strerror(errno));
	++Failures;
	return;
    }

    /*
     * With a crc or md5 source the old name of the group's iteration can be
     * another group's file: a group with the same old hash that has no files
     * of its own (never fed: dreaderd writes ITER only once the group has an
     * over file), or an ITER that an earlier run raised for the new layout
     * (#537 r4).  As dreaderd's OpenOverInfo() does, the iteration goes up
     * from ITER past each over file whose header names another group, and
     * past the names whose file this run moved away (ConvMoved, #537 check
     * L1: another group's, as dreaderd would still see it): the group's
     * files are those of the first iteration that has no such file (also
     * when a dreaderd killed before its ITER write left them above the ITER,
     * D-319).  A missing file can mean a quiet group, a previous conversion
     * or a wrong source method.  A version 1 header has no group name:
     * the file is taken as the group's, as dreaderd takes it.
     */
    for (srcIter = iter; ; ++srcIter) {
	snprintf(path1, sizeof(path1), "%s", GFName(group, GRPFTYPE_OVER, 0, 1, srcIter, srcHash));
	if (stat(path1, &st) != 0) {
	    /*
	     * Only no file (ENOENT, ENOTDIR) is no over file: on another stat()
	     * error the file may be there, and a group skipped as one with none
	     * would lose its files to a clean in the same command (#537):
	     * refused, a failure, as a header that cannot be read.
	     */
	    if (errno != ENOENT && errno != ENOTDIR) {
		printf("Cannot convert %s: cannot stat the over file %s (%s), nothing moved\n",
							group, path1, strerror(errno));
		++Failures;
		return;
	    }
	    if (ConvNameHas(ConvMoved, path1))
		continue;
	    /*
	     * An over file of the group a few iterations above the gap: the
	     * D-319 window behind a colliding group that an earlier, stopped
	     * run moved (ConvMoved knows this run's moves only).  Refused, a
	     * failure, so that a clean in the same command does not remove it
	     * (#537 L5); the admin sets the ITER and runs convert again.  A
	     * file there whose owner cannot be told (a stat() error other than
	     * ENOENT or ENOTDIR, a header that cannot be read, of version 1 or
	     * blank) is refused the same way.
	     */
	    for (n = srcIter + 1; srcHash->gh_type != HASHGRP_HIER && n <= srcIter + CONV_GAP_LOOK; ++n) {
		snprintf(ovDst, sizeof(ovDst), "%s", GFName(group, GRPFTYPE_OVER, 0, 1, n, srcHash));
		/* only no file is no candidate: another stat() error is refused */
		if (stat(ovDst, &st) != 0) {
		    if (errno == ENOENT || errno == ENOTDIR)
			continue;
		    snprintf(why, sizeof(why), "%s", strerror(errno));
		    rh = -2;
		} else {
		    snprintf(why, sizeof(why), "a header of version 1 has no group name");
		    rh = OverPathGroup(ovDst, group, NULL, 0, why, sizeof(why));
		}
		if (rh == 1) {
		    printf("Cannot convert %s: no over file at iteration %d, but %s above it names the group (left there by a dreaderd killed before its ITER write), nothing moved: set its ITER to %06d in the active file (dkp) and run convert again\n",
							group, srcIter, ovDst, n);
		    ++Failures;
		    return;
		}
		if (rh < 0) {
		    printf("Cannot convert %s: no over file at iteration %d, and the owner of %s above it cannot be told (%s), nothing moved: if it is the group's, set its ITER to %06d in the active file (dkp), else move it away, and run convert again\n",
							group, srcIter, ovDst, why, n);
		    ++Failures;
		    return;
		}
	    }
	    if (endNo > 0 && begNo <= endNo) {
		++ConvMissing;
		snprintf(ovDst, sizeof(ovDst), "%s", GFName(group, GRPFTYPE_OVER, 0, 1, iter, dstHash));
		if (OverPathGroup(ovDst, group, NULL, 0, NULL, 0) == 1) {
		    ConvFound = 1;
		    printf("Skipping %s: source over file %s not found; destination over file %s names the group\n",
							group, path1, ovDst);
		} else {
		    printf("Skipping %s: source over file %s not found and no destination over file naming the group at %s\n",
							group, path1, ovDst);
		}
		return;
	    }
	    if (VerboseOpt && srcIter > iter)
		printf("no over file of %s past %d over file name(s) of other groups - skipping conversion\n",
							group, srcIter - iter);
	    else if (VerboseOpt > 2)
		printf("over file for %s not found - skipping conversion\n", group);
	    return;
	}
	/*
	 * The header of the over file is read once, before anything moves: it
	 * gives the data block size and, with a crc or md5 source, the group
	 * the file is of.  A file whose header cannot be read (not readable by
	 * us, short, an unknown version or byte order) is not moved: nothing
	 * tells that it is the group's (#537 r5), nor how many articles a data
	 * file of it holds, so the data files to move are not known either
	 * (#537 r6: getDataEntries() opened the file O_RDWR and took 256 for a
	 * read-only file of 64 per block, and the blocks between were left
	 * behind).  An empty or zero-filled file (-4) is a set-up that
	 * dreaderd did not finish: no overview is in it, and dreaderd takes it
	 * as the file of the group that opens it and sets it up again, so it
	 * is the group's and moves as before (256 articles per data file, as
	 * getDataEntries() took for it; #537 r1 F5).
	 */
	if ((rh = ReadOverHead(path1, &oh, why, sizeof(why))) == -4)
	    break;
	if (rh != 0) {
	    printf("Cannot convert %s: cannot read the over file %s (%s), nothing moved\n",
							group, path1, why);
	    ++Failures;
	    return;
	}
	if (srcHash->gh_type == HASHGRP_HIER || OverHeadGroup(&oh, group, NULL, 0) != 0)
	    break;
    }
    if (endNo > 0 && begNo <= endNo)
	ConvFound = 1;
    /*
     * A group name too long for the hierarchy layouts (D-334) has data file
     * names there above the file name limit: lstat() fails on them with
     * ENAMETOOLONG, which the check before the first move takes as free,
     * and the move would stop half-way (#537 r1 F4).
     */
    if ((tooLong = HierGroupNameTooLong(group, dstHash)) != NULL) {
	printf("Cannot convert %s: %s, nothing moved\n", group, tooLong);
	++Failures;
	return;
    }
    snprintf(path2, sizeof(path2), "%s", GFName(group, GRPFTYPE_OVER, 0, 1, iter, dstHash));
    if (DebugOpt > 1)
	printf("Converting %s -> %s\n", path1, path2);
    /* the entry count is the old file's, read before it moves */
    dataEntriesMask = OverHeadDataEntries(&oh) - 1;
    /*
     * D-407: with plain hierarchy as the source, the compressed data names
     * of a group X whose last component has one character are the plain
     * data files of the group X.gz, when that group exists (HierGzPair(),
     * D-325).  Such a file moves with X.gz as its plain data, and with X as
     * its compressed data only when X alone reads it (PairGzOwner(): a
     * block of X's range with no plain file of X, gzip data, and no block
     * of X.gz's range); before, it went with X, which took X.gz's data away
     * when the active file listed X first.  When both read it, neither
     * group is converted (ConvertPairClaimed()), in either order.
     */
    HierGzPair(group, srcHash, gzPair, sizeof(gzPair), plainPair, sizeof(plainPair));
    if ((gzPair[0] || plainPair[0]) &&
	ConvertPairClaimed(group, srcHash, gzPair, plainPair, begNo, endNo,
			dataEntriesMask, msg, sizeof(msg), hint, sizeof(hint))) {
	printf("Cannot convert %s: %s, nothing moved\n", group, msg);
	printf("  %s\n", hint);
	++Failures;
	return;
    }
    if (gzPair[0] && VerboseOpt)
	printf("%s: its .gz data file names are the plain data files of the group %s (D-325)\n",
							group, gzPair);
    /* D-408: X with a compressed block into plain hierarchy beside X.gz */
    HierGzPair(group, dstHash, dstGzPair, sizeof(dstGzPair), dstPlainPair, sizeof(dstPlainPair));
    if (dstGzPair[0] &&
	ConvertPairDest(group, dstGzPair, srcHash, dstHash, srcIter, begNo, endNo,
			dataEntriesMask, msg, sizeof(msg), hint, sizeof(hint))) {
	printf("Cannot convert %s: %s, nothing moved\n", group, msg);
	printf("  %s\n", hint);
	++Failures;
	return;
    }
    taken[0] = 0;
    if (dstHash->gh_type != HASHGRP_HIER) {
	newIter = ConvertIter(group, dstHash, iter, path1, path2, sizeof(path2),
						taken, sizeof(taken));
	if (newIter == -2) {
	    printf("Cannot convert %s: the over file %s at a new name names the group (a copy left by a convert -m stopped before it removed %s, or a second over file of the group), nothing moved: remove the one that is not wanted\n",
							group, taken, path1);
	    ++Failures;
	    return;
	}
	if (newIter < 0) {
	    printf("Cannot convert %s: the over file names of the iterations %d to %d are taken (%s and others), nothing moved\n",
		group, iter, (iter + CONV_ITER_TRIES - 1 < CONV_ITER_MAX) ?
				iter + CONV_ITER_TRIES - 1 :
				(iter > CONV_ITER_MAX) ? iter : CONV_ITER_MAX, taken);
	    ++Failures;
	    return;
	}
	if (newIter != iter && DebugOpt > 1)
	    printf("Converting %s -> %s (iteration %d)\n", path1, path2, newIter);
    }
    /*
     * Every new name of the group is checked before its first file moves,
     * also with -n (D-317): a refusal half-way would leave the group with
     * some data files in the new layout and its over file in the old one,
     * where dreaderd and a second run miss them.  The over file name of a
     * crc or md5 destination is free (ConvertIter()).
     */
    other[0] = 0;
    hint[0] = 0;
    if (!ConvertDestFree(path1, path2)) {
	snprintf(other, sizeof(other), "%s", path2);
	if (lstat(path2, &st) == 0 && S_ISREG(st.st_mode))
	    snprintf(hint, sizeof(hint), "%s may be a copy of %s left by a convert -m stopped before it removed it: then remove the copy and run convert again",
								path2, path1);
    } else {
	int r = ConvertDataTaken(group, srcHash, dstHash, srcIter, newIter, begNo, endNo,
					dataEntriesMask, gzPair, dstGzPair, dstPlainPair,
					other, sizeof(other), hint, sizeof(hint));

	if (r < 0) {
	    printf("Path too long for data file of %s\n", group);
	    ++Failures;
	    return;
	}
    }
    if (other[0]) {
	printf("Cannot convert %s: another file is at %s, not replaced, nothing moved\n",
								group, other);
	if (hint[0])
	    printf("  %s\n", hint);
	++Failures;
	return;
    }
    if (dstHash->gh_type != HASHGRP_HIER && ConvNameAdd(ConvAssigned, path2) != 0)
	return;
    snprintf(dir, sizeof(dir), "%s", path2);
    snprintf(ovSrc, sizeof(ovSrc), "%s", path1);
    snprintf(ovDst, sizeof(ovDst), "%s", path2);
    MakeGroupDirectory(dir);
    /* each block of begNo..endNo once; none when the range is empty */
    for (artBase = begNo & ~dataEntriesMask; begNo <= endNo; artBase += dataEntriesMask + 1) {
	char srcGz[PATH_MAX];
	char dstGz[PATH_MAX];
	const char *bad;
	int hasPlain;
	int hasGz;

	snprintf(path1, sizeof(path1), "%s", GFName(group, GRPFTYPE_DATA, artBase, 1, srcIter, srcHash));
	snprintf(path2, sizeof(path2), "%s", GFName(group, GRPFTYPE_DATA, artBase, 1, newIter, dstHash));
	/* a data file is plain or compressed (.gz), or both: they move together */
	if (snprintf(srcGz, sizeof(srcGz), "%s.gz", path1) >= (int)sizeof(srcGz) ||
	    snprintf(dstGz, sizeof(dstGz), "%s.gz", path2) >= (int)sizeof(dstGz)) {
	    printf("Path too long for data file of %s\n", group);
	    ++Failures;
	    return;
	}
	/*
	 * Only no file (ENOENT, ENOTDIR) is no file of the block: on another
	 * stat() error the file may be there, and a group converted without
	 * it would lose it to a clean in the same command (#537): refused, a
	 * failure, before the block moves.  The over file stays at its old
	 * name, and a second run converts what is left.
	 */
	hasPlain = (stat(path1, &st) == 0);
	bad = (!hasPlain && errno != ENOENT && errno != ENOTDIR) ? path1 : NULL;
	hasGz = (bad == NULL && stat(srcGz, &st) == 0);
	if (bad == NULL && !hasGz && errno != ENOENT && errno != ENOTDIR)
	    bad = srcGz;
	/*
	 * The .gz name is also the plain data file of the group gzPair (D-407):
	 * the group's compressed block only when it alone reads it.
	 */
	if (hasGz && gzPair[0]) {
	    int unread;
	    int owner = PairGzOwner(group, gzPair, srcHash, artBase, srcGz, &unread);

	    hasGz = (owner == PAIR_X);
	    if (hasGz && VerboseOpt)
		printf("%s: compressed data of %s, in no block of the articles of %s (D-325), moved with %s\n",
							srcGz, group, gzPair, group);
	    /*
	     * Also without -v: the admin removes the old directories by
	     * hand, and a clean in the same command is skipped (main()).
	     */
	    if (owner == PAIR_NONE) {
		printf("%s: not moved, it stays in the old layout: neither %s nor %s reads it (%s has no article in that block) (D-325); check it before you remove the old directories or run clean\n",
							srcGz, group, gzPair, gzPair);
		++ConvLeftovers;
	    }
	}
	if (bad != NULL) {
	    printf("Cannot convert %s: cannot stat the data file %s (%s), it and the over file %s not moved: fix the error and run convert again\n",
							group, bad, strerror(errno), ovSrc);
	    ++Failures;
	    return;
	}
	if (!hasPlain && VerboseOpt > 1)
	    printf("data file for %s not found - ignoring\n", group);
	if (hasPlain && DebugOpt > 1)
	    printf("Converting %s -> %s\n", path1, path2);
	if (hasGz && DebugOpt > 1)
	    printf("Converting %s -> %s\n", srcGz, dstGz);
	if (ForReal && MoveGroupBlock(path1, path2, srcGz, dstGz, hasPlain, hasGz) != 0)
	    return;
	/* the block of endNo is the last: a base past it may be above LL_MAX */
	if (artBase >= (endNo & ~dataEntriesMask))
	    break;
    }
    /*
     * The over file goes last: if a data file could not be moved, the group
     * still has its over file in the old place, and a second run converts
     * what is left (files that already moved are not found there again; the
     * plain and .gz file of a block move together, MoveGroupBlock()).
     */
    if (ForReal && MoveGroupFile(ovSrc, ovDst) != 0)
	return;
    /*
     * The name is recorded at once, before the ITER write, which may fail
     * (#537 check 2 N6); out of memory here only ends the scan after the
     * group (ConvStopped), which goes on to its ITER.
     */
    if (ForReal && srcHash->gh_type != HASHGRP_HIER)
	(void)ConvNameAdd(ConvMoved, ovSrc);
    /*
     * The new ITER is written after the files have moved, as dreaderd writes
     * it after it made the files of a new iteration.  If doverctl dies in
     * between, the group has its files under the new iteration and the old
     * ITER: a second convert that finds no source cannot confirm the
     * destination at the old ITER.  It skips the group and, for a nonempty
     * range, skips a combined clean.  dreaderd goes up from ITER past files
     * that name other groups, finds the files and writes the ITER itself;
     * clean and dexpireover keep files of an iteration at or above the ITER
     * (IterInProgress(), D-285, D-319).  ITER written first and the files
     * not moved would lose the group instead: with a crc or md5 source a
     * second run looks for its files under the new ITER.  SIGINT, SIGHUP and
     * SIGTERM only set MustExit, which the scan looks at between groups.
     */
    if (newIter != iter) {
	if (ForReal) {
	    char iterBuf[16];
	    Group *g;

	    /* before the write: the scan may meet the group's record again */
	    if (ConvNameAdd(ConvRaised, group) != 0) {
		printf("ITER of %s not written: its files have the iteration %d, dreaderd sets it when it opens the group\n",
								group, newIter);
		return;
	    }
	    snprintf(iterBuf, sizeof(iterBuf), "%06d", newIter);
	    if (KPDBWrite(KDBActive, group, "ITER", iterBuf, 0) != 0) {
		printf("Cannot write ITER=%s of %s: its files have the iteration %d, dreaderd sets it when it opens the group\n",
							iterBuf, group, newIter);
		++Failures;
		return;
	    }
	    if ((g = FindGroupByName(group)) != NULL)
		g->gr_Iter = newIter;
	    printf("ITER of %s raised from %d to %d: %s is taken\n",
						group, iter, newIter, taken);
	} else {
	    printf("ITER of %s would be raised from %d to %d: %s is taken\n",
						group, iter, newIter, taken);
	}
    }
    if (VerboseOpt)
	printf("Converted %s\n", group);
}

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

int
SetField(char **pptr, const char *str)
{
    if (*pptr && strcmp(*pptr, str) == 0)
	return(0);
    if (*pptr)
	free(*pptr);
    *pptr = strcpy(malloc(strlen(str) + 1), str);
    return(1);
}

Group *
EnterGroup(const char *groupName, artno_t begNo, artno_t endNo, int lmts, int cts, int iter, const char *flags)
{
    hash_t hv = hhash(GFHash(groupName, &DOpts.ReaderGroupHashMethod));
    Group **pgroup = &GHash[hv.h1 & GHMASK];
    Group *group;

    while ((group = *pgroup) != NULL) {
	if (strcmp(groupName, group->gr_GroupName) == 0)
	    break;
	pgroup = &group->gr_Next;
    }
    if (group == NULL) {
	*pgroup = group = calloc(sizeof(Group) + strlen(groupName) + 1, 1);
	group->gr_State = GRF_NEW;
	group->gr_GroupName = (char *)(group + 1);
	group->gr_Hash = strdup(GFHash(groupName, &DOpts.ReaderGroupHashMethod));
	group->gr_Iter = iter;
	strcpy(group->gr_GroupName, groupName);
    }

    /*
     * update fields
     */
    if (begNo >= 0) {
	group->gr_State |= GRF_STARTNO;
	if (group->gr_StartNo != begNo) {
	    group->gr_State |= GRF_MODIFIED;
	    group->gr_StartNo = begNo;
	}
    }
    if (endNo >= 0) {
	group->gr_State |= GRF_ENDNO;
	if (group->gr_EndNo != endNo) {
	    group->gr_EndNo = endNo;
	    group->gr_State |= GRF_MODIFIED;
	}
    }
    group->gr_LMTS = lmts;

    if (cts) {
	group->gr_CTS = cts;
    }

    if (flags) {
	group->gr_State |= GRF_FLAGS;
	if (SetField(&group->gr_Flags, flags))
	    group->gr_State |= GRF_MODIFIED;
    }
    return(group);
}

/*
 * ScanActive() - read the groups of dactive.kp into GHash.  With newOnly
 * only groups that are not in the table yet are entered (the rescan of
 * RescanActive(): the groups already known keep their range).  Returns the
 * number of groups entered.
 */
int
ScanActive(int convert, int newOnly)
{
    int recLen;
    int recOff;
    int count = 0;
    int entered = 0;
    /*
     * The append count is read before the scan: a group appended while it
     * runs may be missed by it, and the count then still differs afterwards.
     */
    int seq = KPDBAppendCount(KDBActive);
    /* a rescan for a signal that came before it (ProcessFile()) */
    int early = (newOnly && MustExit);

    for (recOff = KPDBScanFirst(KDBActive, 0, &recLen);
	 recOff;
	 recOff = KPDBScanNext(KDBActive, recOff, 0, &recLen)
    ) {
	int groupLen;
	const char *rec;
	const char *group;
	artno_t begNo;
	artno_t endNo;
	int iter;

	ScanInterrupted(convert, 0, count, early);
	rec = KPDBReadRecordAt(KDBActive, recOff, 0, NULL);
	group = KPDBGetField(rec, recLen, NULL, &groupLen, NULL);
	begNo = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL, 10);
	endNo = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
	iter = (int)strtoul(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);	/* written as %06d */

	if (group)
	    group = allocTmpCopy(group, groupLen);

	if (group == NULL)
	    continue;

	if (newOnly && FindGroupByName(group) != NULL)
	    continue;

	EnterGroup(group, begNo, endNo, 0, 0, iter, NULL);
	++entered;
	/* its top-level directory, for LayoutDirName() (D-330) */
	if (!newOnly && DOpts.ReaderGroupHashMethod.gh_type == HASHGRP_HIER)
	    HierTopDirAdd(group);

	if (GroupMatch && WildCmp(GroupMatch, group) != 0)
	    continue;

	/* not the record a raised ITER appended: its group was handled (ConvertHash()) */
	if (convert && !ConvNameHas(ConvRaised, group)) {
	    ConvertHash(group, &SrcHash, &DstHash, iter, begNo, endNo);
	    if (ConvStopped)
		break;
	    if (++count % 1000 == 0)
		printf("Scanned %d groups\n", count);
	}
    }
    ScanInterrupted(convert, 1, count, early);
    ActiveSeq = seq;
    return(entered);
}

/*
 * ScanInterrupted() - a signal (SIGINT, SIGHUP, SIGTERM: sigInt()) came
 * while ScanActive() read the active file: exit with status 1 before
 * ActiveSeq is set, so that no file is judged by a table that misses the
 * groups after the cut, at the start scan (CleanSpool() would remove
 * their files) or at a rescan (RescanActive(): the file in hand would be
 * removed as of no group) (D-311).  With convert the handled groups
 * before the cut (handled: how many) were converted, unless a move failed
 * (-n: nothing was moved); after the loop (done) every group -w names
 * was handled. As in main(), do not suggest switching methods when a
 * nonempty group lacked a source.  early: a rescan
 * for a signal that came before it.  main()'s count of failed operations
 * is printed here too, and with clean its "Clean skipped" line (#537: the
 * exit here skips the clean).
 */
static void
ScanInterrupted(int convert, int done, int handled, int early)
{
    const char *dry = ForReal ? "" : " (-n: nothing was moved)";

    if (MustExit == 0)
	return;
    if (convert && done) {
	fprintf(stderr, "Interrupted: the conversion had read the whole active file, %s%s; stopped\n",
	    Failures ? "not every group was converted (see the failures above)" :
	    GroupMatch ? "every group that -w names was handled" :
	    "every group was handled", dry);
	if (ConvMissing)
	    printf("Check the skipped groups before switching methods or running clean\n");
	else if (ForReal)
	    printf("Don't forget to set the new hash method in diablo.config\n");
    } else if (convert && handled == 0) {
	fprintf(stderr, "Interrupted: the conversion stopped while reading the active file, before any group was handled%s\n",
	    dry);
    } else if (convert) {
	fprintf(stderr, "Interrupted: the conversion stopped while reading the active file, the groups %sbefore the cut were handled%s%s\n",
	    GroupMatch ? "that -w names " : "",
	    Failures ? ", not all converted (see the failures above)" : "", dry);
    } else if (early) {
	fprintf(stderr, "Interrupted before the active file was read again: stopped, no further file removed\n");
    } else {
	fprintf(stderr, "Interrupted while reading the active file: stopped, no further file removed\n");
    }
    if (convert && (Action & ACT_CLEAN))
	printf("Clean skipped: the conversion was interrupted, the files of a group it did not move are still in the old layout; run clean after a conversion without failures\n");
    if (!convert && (Action & ACT_CONVERT) && ForReal)	/* clean's rescan (D-668) */
	printf("Don't forget to set the new hash method in diablo.config\n");
    if (Failures)
	printf("%d file operations failed\n", Failures);
    exit(1);
}

/*
 * CleanInterrupted() - as ScanInterrupted(), between two files of clean's
 * directory scan (D-357).
 */
static void
CleanInterrupted(void)
{
    if (MustExit == 0)
	return;
    fprintf(stderr, "Interrupted while scanning the directories: stopped, no further file removed\n");
    if ((Action & ACT_CONVERT) && ForReal)	/* as main() at its end (D-668) */
	printf("Don't forget to set the new hash method in diablo.config\n");
    if (Failures)
	printf("%d file operations failed\n", Failures);
    exit(1);
}

/*
 * RescanActive() - a file whose group is not in the table may belong to a
 * group created since the scan at the start (a newgroup control, the
 * admin): its overview must not be deleted.  A file name holds only a hash
 * of the group name, so the group is looked up by entering the groups that
 * were added since.  The active file only grows by appends, each of which
 * bumps its append count, so the scan is repeated only when the count has
 * changed since the last one (D-285).  Returns 1 when groups were entered.
 */
int
RescanActive(void)
{
    if (KPDBAppendCount(KDBActive) == ActiveSeq)
	return(0);
    return(ScanActive(0, 1) > 0);
}

Group *
FindGroupByName(const char *groupName)
{
    hash_t hv = hhash(GFHash(groupName, &DOpts.ReaderGroupHashMethod));
    Group *group;

    for (group = GHash[hv.h1 & GHMASK]; group; group = group->gr_Next) {
	if (strcmp(group->gr_GroupName, groupName) == 0)
	    break;
    }
    return(group);
}

/*
 * IterInProgress() - the file of iteration iter for Hash belongs to no group
 * in the table, but a group we know by Hash may be taking it right now.  A
 * group whose hash is already used by another gets the next iteration: the
 * writer (dreaderd) creates the files of iteration n and writes ITER=n into
 * dactive.kp only afterwards, so a file of the group's
 * current iteration or a higher one can be that group's, and an append count
 * that has not changed yet does not show it.  Files of a lower iteration
 * than the group has now stay stale (a group removed and created again).
 * ITER is read from the live record, not from the table (D-285).
 */
int
IterInProgress(char *Hash, int iter)
{
    Group *group;
    hash_t hv = hhash(Hash);

    for (group = GHash[hv.h1 & GHMASK]; group; group = group->gr_Next) {
	if (strcmp(group->gr_Hash, Hash) == 0) {
	    int recLen;
	    int cur;
	    const char *rec = KPDBReadRecord(KDBActive, group->gr_GroupName,
							KP_LOCK, &recLen);

	    if (rec == NULL)
		continue;
	    cur = (int)strtoul(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
	    KPDBUnlock(KDBActive, rec);
	    if (cur <= iter)
		return(1);
	}
    }
    return(0);
}

/*
 * OverFileIsGroups() - the over file of iteration iter for group exists and
 * its header names the group.  Called in the directory of the file.  A header
 * of version 1 has no name: no group owns it by this.
 */
int
OverFileIsGroups(const Group *group, int iter)
{
    const char *ovpath = GFName(group->gr_GroupName, GRPFTYPE_OVER, 0, 0, iter,
						&DOpts.ReaderGroupHashMethod);

    return(OverPathGroup(ovpath, group->gr_GroupName, NULL, 0, NULL, 0) == 1);
}

/*
 * ReadOverHead() - read the header of the over file at path into oh: 0, -2
 * when the file cannot be opened or read or is shorter than a header, -3
 * when the header is of an unknown version or byte order, -4 when the file
 * is empty or what it has of a header is all zero bytes (oh is then all
 * zero): the state an interrupted set-up of dreaderd's OpenOverInfo()
 * leaves (create, truncate, allocate, then write the header), which
 * dreaderd sets up again for the group that opens it.  why (when not NULL)
 * says what went wrong.  The file is only read (O_RDONLY): a read-only over
 * file is read as any other (#537 r6).
 */
static int
ReadOverHead(const char *path, OverHead *oh, char *why, size_t whySize)
{
    const unsigned char *b = (const unsigned char *)oh;
    size_t i;
    ssize_t n;
    int fd;

    if ((fd = open(path, O_RDONLY)) < 0) {
	if (why != NULL)
	    snprintf(why, whySize, "%s", strerror(errno));
	return(-2);
    }
    bzero(oh, sizeof(*oh));
    n = read(fd, oh, sizeof(*oh));
    if (n < 0 && why != NULL)
	snprintf(why, whySize, "%s", strerror(errno));
    close(fd);
    for (i = 0; n >= 0 && i < sizeof(*oh) && b[i] == 0; ++i)
	;
    if (n >= 0 && i == sizeof(*oh)) {
	if (why != NULL)
	    snprintf(why, whySize, "%s", n == 0 ? "empty" : "zero-filled header");
	return(-4);
    }
    if (n != (ssize_t)sizeof(*oh)) {
	if (n >= 0 && why != NULL)
	    snprintf(why, whySize, "%ld bytes, shorter than a header of %ld",
						(long)n, (long)sizeof(*oh));
	return(-2);
    }
    if (oh->oh_ByteOrder != OH_BYTEORDER || oh->oh_Version < 1 ||
	oh->oh_Version > OH_VERSION) {
	if (why != NULL)
	    snprintf(why, whySize, "header of an unknown version %d or byte order 0x%08x",
				oh->oh_Version, (unsigned int)oh->oh_ByteOrder);
	return(-3);
    }
    return(0);
}

/*
 * OverHeadGroup() - whose the over file of the header oh (ReadOverHead()
 * returned 0) is: 1 when it names group, 0 when it names another group
 * (copied to other when other is not NULL), -1 when the header is of
 * version 1, which has no name.
 */
static int
OverHeadGroup(const OverHead *oh, const char *group, char *other, size_t otherSize)
{
    int r;

    if (oh->oh_Version == 1)
	return(-1);
    r = (strncmp(oh->oh_Gname, group, sizeof(oh->oh_Gname)) == 0);
    if (r == 0 && other != NULL)
	snprintf(other, otherSize, "%.*s", (int)sizeof(oh->oh_Gname), oh->oh_Gname);
    return(r);
}

/*
 * OverHeadDataEntries() - the number of articles per data file of the over
 * file of the header oh (ReadOverHead() returned 0), as dreaderd's
 * OpenOverInfo() takes it: OD_HARTS for a header of version 1 or 2, which
 * has no such field (the format's fixed size then), and for a field that is
 * not a power of two above 0.
 */
static int
OverHeadDataEntries(const OverHead *oh)
{
    if (oh->oh_Version >= 3 && oh->oh_DataEntries > 0 &&
	(oh->oh_DataEntries & (oh->oh_DataEntries - 1)) == 0)
	return(oh->oh_DataEntries);
    return(OD_HARTS);
}

/*
 * OverPathGroup() - whose the over file at path is by its header: as
 * OverHeadGroup(), or -2, -3 and -4 as ReadOverHead() when the header cannot
 * be read: then nothing tells whose the file is, and why (when not NULL)
 * says what went wrong (#537 r5).
 */
static int
OverPathGroup(const char *path, const char *group, char *other, size_t otherSize,
			char *why, size_t whySize)
{
    OverHead oh;
    int r = ReadOverHead(path, &oh, why, whySize);

    return(r != 0 ? r : OverHeadGroup(&oh, group, other, otherSize));
}

/*
 * HierDirOf() - the directory below the group home of the files of the group
 * name in the hierarchy layout method, as GFName() (wantdir 1) puts them,
 * without the trailing '/' ("" for a group of one component).  0 when the
 * path does not fit.
 */
static int
HierDirOf(const char *name, GroupHashType *method, char *dir, size_t size)
{
    const char *gf = GFName(name, GRPFTYPE_OVER, 0, 1, 0, method);
    const char *slash = strrchr(gf, '/');
    size_t len = slash ? (size_t)(slash - gf) : 0;

    if (len >= size)
	return(0);
    memcpy(dir, gf, len);
    dir[len] = 0;
    return(1);
}

/*
 * HierDirClass() - where a hierarchy file in dirPath is for the group name
 * (D-336).  A hierarchy name holds the whole group name, but hierarchy and
 * hierarchy-full put the files of many groups in different directories
 * (e2e.x.gz: e2e/ or e2e/x/, a.b.c: a.b/ or a/b/), and the two readings of a
 * data name "d.<n>.X.gz" (the plain data of X.gz, the compressed data of X,
 * D-318) can be in different directories.  dirPath is compared below the
 * group home as scanDirectory() built it from the names it read, links not
 * resolved (a linked top-level directory "e2e" -> elsewhere is "e2e"), with
 * the directory of the group in the configured layout and in the other
 * hierarchy layout (gh_hierfull flipped); the directory follows from the
 * name and the layout only, so the group need not be loaded.  Also the same
 * directory by stat() counts (a link below the group home, a file system
 * that ignores case).
 *	HIERDIR_IN	the group's directory in the configured layout, or
 *			not known (dirPath not below the group home, a path
 *			too long): the file can be the group's, as before
 *	HIERDIR_OTHER	the group's directory in the other hierarchy layout
 *			only: a copy left by a switch made by editing
 *			readergrouphash, or the live file of a dreaderd
 *			started before the change (it reads readergrouphash
 *			only when it starts)
 *	HIERDIR_OFF	neither layout puts the group's files there
 * The same as that of dexpireover.
 */
static int
HierDirClass(const char *name, const char *dirPath)
{
    GroupHashType other = DOpts.ReaderGroupHashMethod;
    char home[PATH_MAX];
    char dir[PATH_MAX];
    char path[PATH_MAX];
    const char *rel;
    struct stat st;
    struct stat gst;
    size_t homeLen;
    int haveSt;
    int pass;
    int n;

    if (DOpts.ReaderGroupHashMethod.gh_type != HASHGRP_HIER)
	return(HIERDIR_IN);	/* a hierarchy name in a crc or md5 spool */
    n = snprintf(home, sizeof(home), "%s", PatExpand(GroupHomePat));
    if (n < 0 || (size_t)n >= sizeof(home))
	return(HIERDIR_IN);
    homeLen = (size_t)n;
    if (strncmp(dirPath, home, homeLen) != 0)
	return(HIERDIR_IN);
    if (dirPath[homeLen] == 0)
	rel = "";
    else if (dirPath[homeLen] == '/')
	rel = dirPath + homeLen + 1;
    else
	return(HIERDIR_IN);
    haveSt = (stat(dirPath, &st) == 0);
    other.gh_hierfull = !other.gh_hierfull;
    for (pass = 0; pass < 2; ++pass) {
	if (!HierDirOf(name, pass ? &other : &DOpts.ReaderGroupHashMethod,
							dir, sizeof(dir)))
	    return(HIERDIR_IN);
	n = snprintf(path, sizeof(path), "%s/%s", home, dir);
	if (n < 0 || (size_t)n >= sizeof(path))
	    return(HIERDIR_IN);
	if (strcmp(rel, dir) == 0 ||
	    (haveSt && stat(path, &gst) == 0 &&
	     st.st_dev == gst.st_dev && st.st_ino == gst.st_ino))
	    return(pass ? HIERDIR_OTHER : HIERDIR_IN);
    }
    if (VerboseOpt > 1)
	printf("files named for %s in %s are not that group's: not its directory in either hierarchy layout\n",
							name, dirPath);
    return(HIERDIR_OFF);
}

/*
 * HierGroupKnown() - the group name exists: it is in the table, or was
 * created since it was read (RescanActive()).
 */
static int
HierGroupKnown(const char *name, const char *dirPath)
{
    (void)dirPath;
    if (FindGroupByHash((char *)name, 0, 1) != NULL)
	return(1);
    return(RescanActive() && FindGroupByHash((char *)name, 0, 1) != NULL);
}

/*
 * HierOtherOver() - the group name has an over file in its directory of the other
 * hierarchy layout (gh_hierfull flipped), a regular file that is not its
 * over file of the configured layout (another directory, by name and by
 * stat()).  Over file names are those of one group, and dreaderd makes a
 * group's over file before any of its data files, so in a spool that was
 * never switched this is never so: only a leftover of a switch made by
 * editing readergrouphash, a copy, or a dreaderd started before the change,
 * which still writes there, makes it (D-336, D-337).  When it cannot be
 * told (a path too long, stat() fails other than with ENOENT), 1.
 */
static int
HierOtherOver(const char *name)
{
    GroupHashType other = DOpts.ReaderGroupHashMethod;
    char opath[PATH_MAX];
    char path[PATH_MAX];
    struct stat st;
    struct stat ost;
    int n;

    if (DOpts.ReaderGroupHashMethod.gh_type != HASHGRP_HIER)
	return(0);
    other.gh_hierfull = !other.gh_hierfull;
    n = snprintf(opath, sizeof(opath), "%s/%s", PatExpand(GroupHomePat),
			GFName(name, GRPFTYPE_OVER, 0, 1, 0, &other));
    if (n < 0 || (size_t)n >= sizeof(opath))
	return(1);
    n = snprintf(path, sizeof(path), "%s/%s", PatExpand(GroupHomePat),
			GFName(name, GRPFTYPE_OVER, 0, 1, 0,
					&DOpts.ReaderGroupHashMethod));
    if (n < 0 || (size_t)n >= sizeof(path))
	return(1);
    if (strcmp(opath, path) == 0)
	return(0);			/* the same directory in both layouts */
    if (stat(opath, &ost) != 0)
	return(errno != ENOENT);
    if (!S_ISREG(ost.st_mode))
	return(0);
    if (stat(path, &st) == 0 && st.st_dev == ost.st_dev && st.st_ino == ost.st_ino)
	return(0);			/* the configured one, by a link */
    return(1);
}

/*
 * FindGroupByHash() - the group a file belongs to.  The hash in a file name
 * does not tell groups apart whose names have the same hash: the iteration
 * does, but a group that has no over file yet has iteration 0 like the group
 * that holds the hash.  Of several groups with this hash and iteration the
 * one whose over file names it is the owner of the files (D-313); else the
 * first, as before.  hier: the file name is a hierarchy name, which has no
 * iteration, so the group's ITER (it keeps the iteration of its files for a
 * conversion back to crc or md5) is not compared (D-314).
 */
Group *
FindGroupByHash(char *Hash, int iter, int hier)
{
    Group *group;
    Group *first = NULL;
    hash_t hv = hhash(Hash);
    int n = 0;

    for (group = GHash[hv.h1 & GHMASK]; group; group = group->gr_Next) {
	if (strcmp(group->gr_Hash, Hash) == 0 && (hier || group->gr_Iter == iter)) {
	    if (first == NULL)
		first = group;
	    ++n;
	}
    }
    if (n < 2)
	return(first);
    for (group = GHash[hv.h1 & GHMASK]; group; group = group->gr_Next) {
	if (strcmp(group->gr_Hash, Hash) == 0 &&
	    (hier || group->gr_Iter == iter) &&
					OverFileIsGroups(group, iter))
	    return(group);
    }
    return(first);
}

/*
 * LayoutDirName() - name is the name of a top-level directory of the group
 * home that the layout (readergrouphash) can have made, as GFName() builds
 * it (D-326):
 *	crc		"%02x" of a byte: two lowercase hex digits
 *	md5 "/N"	"%0Wx" of a bucket below N: W lowercase hex digits,
 *			W the decimal digits of N-1 (at least 1), with a value
 *			below N ("md5-32/1" makes only "0")
 *	md5-32 "\N"	the first N characters of the base32 hash: [a-z0-5]
 *	md5-64 "\N"	the first N characters of the base64 hash: [a-zA-Z0-9+-]
 *			(N at most :B minus 1 and the 22 characters of the hash)
 *	hierarchy	a group name component or the components joined by "."
 *			(a one-character component is joined to the next:
 *			"a.bcd")
 *	hierarchy-full	the first component of the group name alone ("a" for
 *			"a.b.c", "e2e" for "e2e.x.gz")
 *			For both, the name must be one that FindGroupDir()
 *			makes in either hierarchy layout (clean also removes
 *			the other layout's files, D-337) from a group name
 *			of RFC 5536 section 3.1.4 (lib HierTopDirName(),
 *			D-330): every character a letter, a digit, '+', '-'
 *			or '_', but for a '.' after a first character.  So
 *			".hidden", the junk files of dexpireover -R and an
 *			admin's "backup 2026" are not entered; "lost+found"
 *			is left alone (a group "lost+found.x.y" is not
 *			expected; clean removes every file it does not
 *			parse, and skipped lost+found before D-330 too).
 *			Also entered: the directory of a group of the active
 *			file (lib HierTopDirKnown()), such as "foo~bar/" of
 *			"foo~bar.x", which lib ValidGroupName() accepts and
 *			main cleaned (D-342).  A name starting with '+', '-'
 *			or '_' (or another character but a letter or digit)
 *			is not two alphanumerics (OldDirName()), so it must
 *			be a real directory and no symlink is followed below
 *			it (D-326)
 * The length is the exact length of the layout's first level: a directory
 * that is not ours, such as lost+found, can have the right characters.
 */
static int
LayoutDirName(const char *name)
{
    const GroupHashType *m = &DOpts.ReaderGroupHashMethod;
    static const char hexdigits[] = "0123456789abcdef";
    static const char b32[] = "abcdefghijklmnopqrstuvwxyz012345";
    static const char b64[] = "abcdefghijklmnopqrstuvwxyz0123456789"
			      "ABCDEFGHIJKLMNOPQRSTUVWXYZ+-";
    const char *alpha = "";
    size_t len = strlen(name);
    size_t want = 0;
    unsigned long bound = 0;	/* numbered md5: buckets 0 .. bound-1 */

    switch (m->gh_type) {
	case HASHGRP_HIER:
	    return(HierTopDirName(name) ||
		(strcmp(name, "lost+found") != 0 && HierTopDirKnown(name)));
	case HASHGRP_CRC:
	    want = 2;
	    alpha = hexdigits;
	    break;
	case HASHGRP_32MD5:
	case HASHGRP_64MD5:
	    if (m->gh_dirlvl < 1 || m->gh_dirinfo[0] < 1)
		return(0);
	    if (m->gh_dirtype == HASHGRP_DIR_NUM) {
		int c = m->gh_dirinfo[0];

		alpha = hexdigits;
		bound = (unsigned long)m->gh_dirinfo[0];
		while (c > 0) {
		    ++want;
		    c = (c - 1) / 10;
		}
	    } else {
		alpha = (m->gh_type == HASHGRP_64MD5) ? b64 : b32;
		want = (size_t)m->gh_dirinfo[0];
		if (m->gh_sigbytes > 0 && want > (size_t)m->gh_sigbytes - 1)
		    want = (size_t)m->gh_sigbytes - 1;
		if (want > 22)		/* the length of the md5 hash */
		    want = 22;
	    }
	    break;
	default:
	    return(0);
    }
    if (len == 0 || len != want || strspn(name, alpha) != len)
	return(0);
    if (bound > 0) {
	/* W hex digits can be more than the bucket count (W >= 2 for N > 10) */
	char *end;
	unsigned long v;

	errno = 0;
	v = strtoul(name, &end, 16);
	if (errno != 0 || *end != 0 || v >= bound)
	    return(0);
    }
    return(1);
}

/*
 * OldDirName() - main's rule for the top-level directories of the group
 * home: the first two characters are alphanumeric.  A symlink of such a
 * name is followed, as on main (an admin can spread the overview over
 * disks that way); a name that only LayoutDirName() accepts must be a
 * real directory (D-326).
 */
static int
OldDirName(const char *name)
{
    return(isalnum((unsigned char)name[0]) && isalnum((unsigned char)name[1]));
}

/*
 * DirOnPath() - the directory st (of stat(), so a link's target) is one of
 * dirs, the path from the group home down to the directory being scanned.
 */
static int
DirOnPath(const DirFrame *dirs, const struct stat *st)
{
    for (; dirs != NULL; dirs = dirs->df_Up) {
	if (dirs->df_Dev == st->st_dev && dirs->df_Ino == st->st_ino)
	    return(1);
    }
    return(0);
}

void
CleanSpool(char *cleanDir)
{
    DIR *dir;
    int level = 0;
    DirFrame home;
    struct stat hst;
    /*
     * A copy: PatExpand() returns a static buffer, which every later
     * PatExpand() overwrites (clean -o: ReaderRunning() before each
     * removal), and scanDirectory() keeps its dirpath across the scan.
     */
    char homePath[PATH_MAX];

    snprintf(homePath, sizeof(homePath), "%s", PatExpand(GroupHomePat));
    if (VerboseOpt)
	printf("Scanning group directories\n");

    if (chdir(PatExpand(GroupHomePat)) < 0) {
	fprintf(stderr, "Unable to chdir(\"%s\"): %s\n",
				PatExpand(GroupHomePat), strerror(errno));
	exit(1);
    }
    /* the root of every path: a link back to the group home is a loop */
    if (stat(".", &hst) != 0) {
	fprintf(stderr, "Unable to stat(\"%s\"): %s\n",
				PatExpand(GroupHomePat), strerror(errno));
	exit(1);
    }
    home.df_Dev = hst.st_dev;
    home.df_Ino = hst.st_ino;
    home.df_Up = NULL;
    if ((dir = opendir(".")) != NULL) {
	den_t *den;
	struct stat st;
	int isLink;
	DirFrame top;

	GroupHomeFd = dirfd(dir);
	while ((den = readdir(dir)) != NULL) {
	    /*
	     * Only a directory the layout can have made (D-326).  Not by
	     * the first two characters: md5 "\1" and the hierarchy layout
	     * ("a.bcd.efg" lives in "a.bcd/") have names that do not start
	     * with two alphanumerics.  scanDirectory() removes every file
	     * and entry of a directory that is not a group file, so a
	     * directory that is not ours (lost+found) must not be entered.
	     */
	    if (!LayoutDirName(den->d_name) || lstat(den->d_name, &st) != 0)
		continue;
	    /*
	     * A symlink is followed only for a name main followed: a name
	     * that only the layout rule accepts ("a.bcd", md5 "\1") must
	     * be a real directory, so that a link out of the group home
	     * is not scanned (scanDirectory() removes what it does not
	     * parse).
	     */
	    isLink = S_ISLNK(st.st_mode);
	    if (isLink && !OldDirName(den->d_name)) {
		if (VerboseOpt)
		    printf("Skipping symlink %s/%s: followed only when the name starts with two alphanumerics\n", PatExpand(GroupHomePat), den->d_name);
		continue;
	    }
	    if (isLink && stat(den->d_name, &st) != 0)
		continue;
	    if (S_ISDIR(st.st_mode) && DirOnPath(&home, &st)) {
		if (VerboseOpt)
		    printf("Skipping directory loop %s/%s: it is the group home\n", PatExpand(GroupHomePat), den->d_name);
		continue;
	    }
	    if (S_ISDIR(st.st_mode)) {
		top.df_Dev = st.st_dev;
		top.df_Ino = st.st_ino;
		top.df_Up = &home;
		/*
		 * Below a directory that main did not enter (a name only the
		 * layout rule accepts), no symlink is followed, opened or
		 * removed either (#515 r3, r4): main never scanned such a
		 * tree, so a link out of it would be a new way to remove or
		 * change files outside the group home.  The trees main
		 * entered follow links as before.
		 */
		scanDirectory(homePath, den->d_name, &level,
					!OldDirName(den->d_name), &top);
		CleanInterrupted();	/* before an empty one is removed (D-668) */
		/*
		 * This is a bit of a hack, but we try to remove the
		 * directory in case it is empty. If it is not empty, the
		 * remove should fail silently - at least we hope so!
		 * Not a symlink: remove() would unlink the link itself.
		 */
		if (ForReal && !isLink) {
		    if (remove(den->d_name) == 0)
			printf("Removed empty directory: %s/%s\n", PatExpand(GroupHomePat), den->d_name);
		    else if (errno != ENOTEMPTY && errno != EEXIST) {
			printf("Unable to remove directory %s/%s: %s\n", PatExpand(GroupHomePat), den->d_name, strerror(errno));
			++Failures;
		    }
		}
	    }
	}
	closedir(dir);
	GroupHomeFd = AT_FDCWD;
    }
    /*
     * The files at the top of the group home (D-338): hierarchy and
     * hierarchy-full put there the files of the groups whose directory is
     * the top (plain hierarchy: two components, the first of one
     * character, x.y, a.b, x.yz; both: one component, junk).  With plain
     * hierarchy a group x of one character shares the top with x.gz, so
     * "d.<n>.x.gz" is judged by both groups (D-318), as in a directory.  crc and md5 put
     * no file there.
     */
    if (DOpts.ReaderGroupHashMethod.gh_type == HASHGRP_HIER)
	CleanTop();
    CleanInterrupted();		/* also when there was no file (D-668) */
}

/* A temporary file of RestoreOverviewData(). */
static const char RestorePrefix[] = ".over-restore.";

static int
RestoreTempName(const char *name)
{
    return(strncmp(name, RestorePrefix, sizeof(RestorePrefix) - 1) == 0);
}

/*
 * D-353: dexpireover holds dexpireover.lock shared from before it creates
 * a temporary file through its last rename. A temporary file itself can
 * already be closed, and its original data file can already be gone.
 * Take the lock exclusively without waiting, through the unlink. Leave
 * the lock file in place so every worker opens the same inode. Never
 * wait on output while holding up a worker. Both callers are in dirPath.
 * D-592: the feed holds the lock of a restore file (RestoreOverviewData())
 * until it is gone, so for that one the lock file is the file itself.
 * Only the holder of that lock removes the name, so what the name is
 * under the lock it still is at the unlink.
 */
static void
DeleteTemp(const char *dirPath, const char *name, int top)
{
    struct stat st, named;
    int fd, error = 0;
    int flags = O_RDWR | O_NONBLOCK | O_NOFOLLOW;
    int restore = RestoreTempName(name);
    const char *lock = restore ? name : "dexpireover.lock";

    if (ForReal && !restore)
	flags |= O_CREAT;
    fd = openat(restore ? AT_FDCWD : GroupHomeFd, lock, flags, 0644);
    if (fd < 0) {
	if (restore && errno == ENOENT)
	    return;		/* the restore is done */
	if (ForReal || errno != ENOENT)
	    error = errno;
    } else {
	if (fstat(fd, &st) < 0)
	    error = errno;
	else if (!S_ISREG(st.st_mode))
	    error = EINVAL;
	else if (xflock(fd, XLOCK_EX | XLOCK_NB) < 0) {
	    error = errno;
	    if (error == EAGAIN || error == EACCES) {
		close(fd);
		if (VerboseOpt)
		    printf("Temporary files in use, keeping %s/%s\n", dirPath, name);
		return;
	    }
	} else if (restore && lstat(name, &named) < 0) {
	    error = errno;
	    close(fd);
	    if (error != ENOENT) {	/* else it is gone */
		printf("Unable to check %s/%s, keeping it: %s\n", dirPath, name, strerror(error));
		++Failures;
	    }
	    return;
	} else if (restore &&
		    (named.st_dev != st.st_dev || named.st_ino != st.st_ino)) {
	    close(fd);		/* another restore has the name now */
	    return;
	} else if (ForReal && unlink(name) < 0) {
	    error = errno;
	    close(fd);
	    if (error != ENOENT) {
		printf("Unable to remove %s/%s: %s\n", dirPath, name, strerror(error));
		++Failures;
	    }
	    return;
	}
	close(fd);
    }
    if (error) {
	printf("Unable to lock %s, keeping %s/%s: %s\n",
				lock, dirPath, name, strerror(error));
	++Failures;
	return;
    }
    printf("Deleting %s file: %s/%s\n", top ? "old temp" : "unknown/stale",
				dirPath, name);
    ++RemovedFiles;
}

/*
 * CleanTop() - the files at the top of the group home, the current
 * directory (D-338).  The top also holds the directories of the groups and
 * an admin's own files, so unlike scanDirectory() only the hierarchy names
 * (HierName()) of regular files are looked at, by ProcessFile() with top
 * set, which acts only on the files of groups whose directory is the top;
 * and TopTempName() recognizes the temporary files of dexpireover and
 * dreaderd.  Two passes: the over files first, so that a data
 * file of a removed group is judged after its over file (TopGone()).  Main
 * never looked at the files there, so as for the trees #515 added no
 * symlink is followed, opened or removed (lstat(), a dangling one too),
 * and nothing but a regular file is opened (a FIFO would block the
 * open()).  No directory is entered or removed, and nothing else is
 * reported or removed.
 */
static void
CleanTop(void)
{
    char home[PATH_MAX];	/* a copy: see CleanSpool() */
    DIR *dir;
    den_t *den;
    struct stat st;
    int pass;

    snprintf(home, sizeof(home), "%s", PatExpand(GroupHomePat));
    if ((dir = opendir(".")) == NULL) {
	printf("Unable to open %s: %s\n", home, strerror(errno));
	++Failures;
	return;
    }
    for (pass = 1; pass <= 2; ++pass) {
	rewinddir(dir);
	while ((den = readdir(dir)) != NULL) {
	    int temp = (pass == 2 && TopTempName(den->d_name));
	    int ht = temp ? 0 : HierName(den->d_name);

	    /* pass 1: over files; pass 2: temporary and data files */
	    if (!temp && (ht == 0 || (ht == 1) != (pass == 1)))
		continue;
	    if (lstat(den->d_name, &st) != 0)
		continue;
	    if (S_ISLNK(st.st_mode)) {
		if (VerboseOpt)
		    printf("Skipping symlink %s/%s: not followed at the top of the group home\n", home, den->d_name);
		continue;
	    }
	    if (!S_ISREG(st.st_mode))
		continue;
	    if (temp)
		DeleteTemp(home, den->d_name, 1);
	    else
		ProcessFile(home, den->d_name, 1);
	    CleanInterrupted();
	}
    }
    closedir(dir);
}

/*
 * HierName() - name parses as a hierarchy over (1) or data (2) file name
 * (in the configured layout's order, D-335), not as a crc or md5 one (0).
 */
static int
HierName(const char *name)
{
    char Hash[PATH_MAX];
    artno_t artBase = -1;
    int iter = 0;
    int type = ExtractGroupHashInfo(name, DOpts.ReaderGroupHashMethod.gh_type,
						Hash, &artBase, &iter);

    if (type == HASHGRP_NONE ||
	(type & ~(HASHGRPTYPE_OVER | HASHGRPTYPE_DATA)) != HASHGRP_HIER)
	return(0);
    return((type & HASHGRPTYPE_OVER) ? 1 : 2);
}

/*
 * TopOverIrregular() - group's over file (iteration iter, as
 * DataFileStale() opens it), when its directory is the top of the group
 * home, is there but no regular file (a link, a FIFO; lstat(), D-338),
 * with its path in bad.  0 for a group in a subdirectory.
 */
static int
TopOverIrregular(const Group *group, int iter, char *bad, size_t size)
{
    const char *gf = GFName(group->gr_GroupName, GRPFTYPE_OVER, 0, 1, iter,
						&DOpts.ReaderGroupHashMethod);
    struct stat lst;

    if (strchr(gf, '/') != NULL)
	return(0);
    snprintf(bad, size, "%s/%s", PatExpand(GroupHomePat), gf);
    return(lstat(bad, &lst) == 0 && !S_ISREG(lst.st_mode));
}

/*
 * TopGone - the groups whose over file at the top of the group home this
 * run removed as the file of no group (its header named the group, D-338):
 * the evidence that such a group existed, by which its data files at the
 * top are removed in the second pass of CleanTop().  A data file name alone
 * is no evidence (an admin's d.0.junk~ is the data file name of a group
 * junk~).  As in dexpireover.
 */
static char **TopGoneList;
static int TopGoneCount;

static void
TopGoneAdd(const char *name)
{
    char **n;

    if (TopGone(name))
	return;
    if ((n = realloc(TopGoneList, (TopGoneCount + 1) * sizeof(*TopGoneList))) == NULL)
	return;			/* the data files then stay: no harm */
    TopGoneList = n;
    if ((TopGoneList[TopGoneCount] = strdup(name)) != NULL)
	++TopGoneCount;
}

static int
TopGone(const char *name)
{
    int i;

    for (i = 0; i < TopGoneCount; ++i) {
	if (strcmp(TopGoneList[i], name) == 0)
	    return(1);
    }
    return(0);
}

/*
 * TopTempName() - name, at the top of the group home, is a temporary file
 * of RestoreOverviewData() (D-639) or dexpireover -R or -z (D-338).
 * For dexpireover: a '.' and exactly the over or data file
 * name GFName() gives a group in the table whose directory is the top, or
 * such a data file name and ".gz" (both readings of a hierarchy ".gz" name,
 * D-318), as dexpireover's tempRewriteName() takes them.  Not by the name
 * alone: ".o.0.junk~" reads as a name of the group junk~.  Below the top
 * scanDirectory() removes every name that does not parse, these among them.
 */
static int
TopTempName(const char *name)
{
    char Hash[PATH_MAX];
    char HashZ[PATH_MAX];
    artno_t artBase = -1;
    int iter = 0;
    int type;
    int gftype;
    int z;

    if (name[0] != '.')
	return(0);
    /* Admin files can share the prefix here.  Match the six characters
     * of mkstemp() only.  On illumos they can include '.' and '_'. */
    if (RestoreTempName(name)) {
	const char *suffix = name + (sizeof(RestorePrefix) - 1);

	return(strlen(suffix) == 6 &&
	    strspn(suffix, "abcdefghijklmnopqrstuvwxyz"
			   "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._") == 6);
    }
    /* ResizeGroup shortens .o.0.<group> when the live name fills NAME_MAX. */
    if (strncmp(name, ".r0.", 4) == 0 && strlen(name) == HIER_FILE_NAME_MAX) {
	char expanded[HIER_FILE_NAME_MAX + 2];

	memcpy(expanded + 1, name, sizeof(expanded) - 1);
	memcpy(expanded, ".o.", 3);
	return(TopTempName(expanded));
    }
    Hash[0] = HashZ[0] = 0;
    type = ExtractGroupHashInfoGz(name + 1, DOpts.ReaderGroupHashMethod.gh_type,
					Hash, HashZ, &artBase, &iter);
    if (type == HASHGRP_NONE ||
	(type & ~(HASHGRPTYPE_OVER | HASHGRPTYPE_DATA)) != HASHGRP_HIER)
	return(0);
    gftype = (type & HASHGRPTYPE_OVER) ? GRPFTYPE_OVER : GRPFTYPE_DATA;
    for (z = 0; z < 2; ++z) {
	const char *g = z ? HashZ : Hash;
	const char *gf;
	size_t len;

	if (g[0] == 0 || FindGroupByName(g) == NULL)
	    continue;
	/* "d.<n>.X.gz": the plain data of X.gz (Hash) or X's ".gz" (HashZ) */
	gf = GFName(g, gftype, artBase, 1, 0, &DOpts.ReaderGroupHashMethod);
	len = strlen(gf);
	if (strncmp(gf, name + 1, len) == 0 &&
	    strcmp(name + 1 + len, z ? ".gz" : "") == 0)
	    return(1);
    }
    return(0);
}

/*
 * OverNamesGroup() - the over file path has a header of version 2 or later
 * that names the group name (D-338).  A header of version 1 names no group,
 * so it does not tell: 0, as for a file that cannot be read.
 */
static int
OverNamesGroup(const char *path, const char *name)
{
    OverHead oh;
    int fd;
    int r = 0;

    /* O_NONBLOCK: a FIFO must not block (CleanTop() checks for a regular file) */
    if ((fd = open(path, O_RDONLY | O_NONBLOCK)) >= 0) {
	if (read(fd, &oh, sizeof(oh)) == sizeof(oh) &&
	    oh.oh_Version >= 2 && oh.oh_Version <= OH_VERSION &&
	    oh.oh_ByteOrder == OH_BYTEORDER &&
	    strlen(name) < sizeof(oh.oh_Gname) &&
	    strncmp(oh.oh_Gname, name, sizeof(oh.oh_Gname)) == 0)
	    r = 1;
	close(fd);
    }
    return(r);
}

/*
 * scanDirectory() - scan dirpath/dirname for group files and remove the
 * files of no group.  With noLinks every child that is a symlink, of any
 * type and also a dangling one, is skipped: not followed, not opened, not
 * removed (#515 r4).  Without noLinks child links are followed, as on
 * main.  dirs is the path from the group home down to dirname itself: a
 * child directory on it (a link such as cd -> . or up -> ..) is skipped,
 * not scanned and not removed, as the recursion would not end there.
 * Every message names a child by its full path, path/<child> (D-340).
 */
void
scanDirectory(const char *dirpath, char *dirname, int *level, int noLinks,
						const DirFrame *dirs)
{
    DIR *dir2;
    char path[PATH_MAX];
    char origpath[PATH_MAX];
    int n;

    n = snprintf(path, sizeof(path), "%s/%s", dirpath, dirname);
    if (n < 0 || (size_t)n >= sizeof(path)) {
	fprintf(stderr, "Skipping overlong directory pathname: %s/%s\n", dirpath, dirname);
	return;
    }

    /*
     * Return to where we came from, not with chdir(".."): when dirname is
     * a symlink, ".." of its target is not this directory, and the scan
     * of the group home would go on there (as dexpireover does).
     */
    if (getcwd(origpath, sizeof(origpath)) == NULL) {
	printf("Unable to getcwd(%s): %s\n", path, strerror(errno));
	return;
    }
    if (chdir(dirname) != 0) {
	printf("Unable to chdir(%s)\n", path);
	return;
    }

    if ((dir2 = opendir(".")) != NULL) {
	den_t *den2;
	struct stat st;
	int isLink;
	DirFrame sub;

	/*
	 * Two passes, as in CleanTop(): first the regular files with an over
	 * file name, then everything else, so that a data file is judged
	 * after the over files of its directory whatever order readdir()
	 * gives (clean -o, OtherGone(); #527 r2).  The first pass reports
	 * nothing it skips: the second does.
	 */
	while ((den2 = readdir(dir2)) != NULL) {
	    if (!OverName(den2->d_name) || lstat(den2->d_name, &st) != 0)
		continue;
	    if (S_ISLNK(st.st_mode) && (noLinks || stat(den2->d_name, &st) != 0))
		continue;
	    if (S_ISREG(st.st_mode))
		ProcessFile(path, den2->d_name, 0);
	    CleanInterrupted();
	}
	rewinddir(dir2);
	while ((den2 = readdir(dir2)) != NULL) {
	    if (strcmp(den2->d_name, ".") == 0 || strcmp(den2->d_name, "..") == 0)
		continue;
	    if (lstat(den2->d_name, &st) != 0) {
		printf("Unable to stat(%s/%s)\n", path, den2->d_name);
		continue;
	    }
	    isLink = S_ISLNK(st.st_mode);
	    if (isLink && noLinks) {
		if (VerboseOpt)
		    printf("Skipping symlink %s/%s: not followed below a top-level directory whose name does not start with two alphanumerics\n", path, den2->d_name);
		continue;
	    }
	    if (isLink && stat(den2->d_name, &st) != 0) {
		printf("Unable to stat(%s/%s)\n", path, den2->d_name);
		continue;
	    }
	    if (S_ISDIR(st.st_mode) && DirOnPath(dirs, &st)) {
		if (VerboseOpt)
		    printf("Skipping directory loop %s/%s: already on the path from the group home\n", path, den2->d_name);
		continue;
	    }
	    if (S_ISDIR(st.st_mode)) {
		sub.df_Dev = st.st_dev;
		sub.df_Ino = st.st_ino;
		sub.df_Up = dirs;
		if (*level <= 2)
		    scanDirectory(path, den2->d_name, level, noLinks, &sub);
		CleanInterrupted();	/* before an empty one is removed (D-668) */
		/*
		 * This is a bit of a hack, but we try to remove the
		 * directory in case it is empty. If it is not empty, the
		 * remove should fail silently - at leat we hope so!
		 * Not a symlink: remove() would unlink the link itself.
		 */
		if (ForReal && !isLink) {
		    if (remove(den2->d_name) == 0)
			printf("Removed empty directory: %s/%s\n", path, den2->d_name);
		    else if (errno != ENOTEMPTY && errno != EEXIST) {
			printf("Unable to remove directory %s/%s: %s\n", path, den2->d_name, strerror(errno));
			++Failures;
		    }
		}
	    } else if (S_ISREG(st.st_mode)) {
		if (!OverName(den2->d_name))	/* over files: the first pass */
		    ProcessFile(path, den2->d_name, 0);
	    } else {
		if (VerboseOpt)
		    printf("Removing unknown file: %s/%s\n", path, den2->d_name);
		DeleteFile(path, den2->d_name);
	    }
	    CleanInterrupted();
	}
	closedir(dir2);
    }
    if (chdir(origpath) < 0) {
	fprintf(stderr, "Unable to return with chdir(%s): %s\n", origpath, strerror(errno));
	exit(1);
    }
}

int
DeleteFile(const char *dirPath, const char *name)
{
    char path[PATH_MAX];

    snprintf(path, sizeof(path), "%s/%s", dirPath, name);
    if (ForReal && remove(path) != 0) {
	printf("Unable to remove %s: %s\n", path, strerror(errno));
	++Failures;
	return(-1);
    }
    ++RemovedFiles;
    return(0);
}


/* A .gz name can belong to two groups. Resolve both paths before
 * locking either index and report the results after closing both. */
struct DataCheck {
    char path[PATH_MAX];
    int fd;
    int recOff;			/* locked active record, 0 = none */
    int entries;
    int error;
};

/*
 * DataIndexPath() and DataFileStale() - the data file path (artBase, iteration iter) is outside
 * the range of group, or is not aligned to its over file's slots.  OD_HARTS
 * (the data entries of the over file) is a fudge to make 100% sure we do
 * not delete a brand new data file.  A group that left the active file
 * after the scan began is not judged: the file is not stale for it.  NB
 * and NE are read again, and the record stays locked until DataCheckDone():
 * the feed changes them under that lock before it writes the data (D-591).
 * The over file is the one of the group's name in the current directory, the
 * data file's; with ownDir (clean -o, a reading in the directory of the
 * other hierarchy layout whose over file there this run removes, D-337 r2)
 * the one in the group's directory of the configured layout, so that the
 * result does not depend on whether readdir() gave the old over file first.
 */
static int
DataIndexPath(DataCheck *check, Group *group, int iter, int ownDir)
{
    int recLen;
    int n;
    const char *rec = KPDBReadRecord(KDBActive, group->gr_GroupName,
                                                        KP_LOCK, &recLen);

    if (rec == NULL)
	return(0);
    /* an offset: the lookup of a second group can move the map */
    check->recOff = rec - KDBActive->kp_MapBase;
    group->gr_StartNo = strtoll(KPDBGetField(rec, recLen, "NB",
							NULL, "-1"), NULL, 10);
    group->gr_EndNo = strtoll(KPDBGetField(rec, recLen, "NE",
							NULL, "-1"), NULL, 10);

    if (ownDir)
	n = snprintf(check->path, sizeof(check->path), "%s/%s", PatExpand(GroupHomePat),
			GFName(group->gr_GroupName, GRPFTYPE_OVER, 0, 1, iter,
					&DOpts.ReaderGroupHashMethod));
    else
	n = snprintf(check->path, sizeof(check->path), "%s",
			GFName(group->gr_GroupName, GRPFTYPE_OVER, 0, 0, iter,
					&DOpts.ReaderGroupHashMethod));
    if (n < 0 || (size_t)n >= sizeof(check->path))
	check->error = ENAMETOOLONG;
    return(1);
}

static int
DataFileStale(DataCheck *check, Group *group, artno_t artBase)
{
    int dataEntries;

    if (check->error)
	return(0);
    dataEntries = getDataEntries(check->path, &check->fd);
    if (dataEntries < 0)
	check->error = errno;
    if (dataEntries <= 0)
	return(0);
    /* same criteria as dexpireover: also misaligned or empty ranges */
    if (artBase + dataEntries <= group->gr_StartNo ||
	artBase >= group->gr_EndNo + dataEntries ||
	group->gr_StartNo > group->gr_EndNo ||
	(artBase & (dataEntries - 1))
    ) {
	check->entries = dataEntries;
	return(1);
    }
    return(0);
}

/* Release the index and the active record. */
static void
DataCheckDone(DataCheck *check)
{
    if (check->fd >= 0)
	close(check->fd);
    if (check->recOff)
	KPDBUnlock(KDBActive, KDBActive->kp_MapBase + check->recOff);
    check->fd = -1;
    check->recOff = 0;
}

static void
ReportDataCheck(const DataCheck *check, Group *group, artno_t artBase, const char *path)
{
    if (check->error) {
	printf("group %s, data file \"%s\" read failed - kept (%s: %s)\n",
	    group->gr_GroupName, path, check->path, strerror(check->error));
	++Failures;
    } else if (check->entries && DebugOpt) {
	printf("artBase=%lld, dataEntries=%d group->gr_StartNo=%lld group->gr_EndNo=%lld\n",
		artBase, check->entries, group->gr_StartNo, group->gr_EndNo);
    }
}

/*
 * OverHeadBad() - only OH_BAD can be removed: empty, short, zero-filled
 * (interrupted set-up), a bad byte-order marker or another group's header.
 * A read error or an unsupported format says nothing about the file's
 * use (D-352).
 * With group NULL only the block size is wanted, not the group name.
 */
enum { OH_GOOD, OH_BAD, OH_READ_ERROR, OH_UNSUPPORTED };

static int
OverHeadBad(int fd, const Group *group, OverHead *oh)
{
    size_t got = 0;

    /* A short read alone is not EOF. */
    while (got < sizeof(*oh)) {
	ssize_t n = pread(fd, (char *)oh + got, sizeof(*oh) - got, got);

	if (n < 0)
	    return(OH_READ_ERROR);
	if (n == 0)
	    return(OH_BAD);
	got += n;
    }
    /* Only the four bytes of OH_BYTEORDER reversed mean the other order. */
    if (oh->oh_ByteOrder != OH_BYTEORDER)
	return(oh->oh_ByteOrder == (int)0xC4D3E2F1 ? OH_UNSUPPORTED : OH_BAD);
    if (oh->oh_Version < 1 || oh->oh_Version > OH_VERSION)
	return(OH_UNSUPPORTED);
    if (group != NULL && OverHeadGroup(oh, group->gr_GroupName, NULL, 0) == 0)
	return(OH_BAD);
    return(OH_GOOD);
}

/*
 * OverFileFree() - take the lock at offset 4 of the over file fd (opened
 * read-write from path) exclusive, without waiting, before a bad header is
 * removed (D-310).  Every process that opens the file to write it holds
 * it shared (dreaderd's OpenOverInfo() from right after its open() until
 * the file is closed, dgrpctl, dcancel, dexpireover) and takes the slot
 * lock at offset 0 only under it, so it covers dreaderd's set-up of a new
 * file (the read-only openers, dreadover, dgrpctl's listing and doverctl's
 * initial header check take no lock and write nothing): create empty,
 * ftruncate(), FileAllocSpace(), fsync(), then the header.  Gives 1
 * with the lock held and fd still the file at path; the caller removes the
 * file under it and close() drops it.  Removing under the lock closes the
 * window between this test and remove(): a dreaderd that opened the file
 * just before waits in its hflock(4, XLOCK_SH), then finds st_nlink 0 and
 * creates the file again (OpenOverInfo() "again").  That check looks at
 * st_nlink only: a file that has another name (a hard link, st_nlink above
 * 1, e.g. a cp -al snapshot of the spool) or whose name at path is a
 * symlink (the trees where the scan follows links, OldDirName()) keeps
 * st_nlink 1 or more after the remove(), so that dreaderd would set up a
 * file no reader reaches and the overview written to it is lost.  Such a
 * file is kept ("other names"): it is removed only when lstat() of the
 * path shows a regular file, the one of fd, and fstat() of fd shows
 * st_nlink 1 (at that moment: a link made between the fstat() and the
 * remove(), by a snapshot running just then, is not seen).  Gives 0, why
 * set, when another process holds the lock ("in use"), the file has other
 * names, or the path names another file now or none ("replaced
 * meanwhile").  A lock or stat error other than ENOENT keeps the file
 * too, on the safe side, and sets *failed: the caller reports it also
 * without -v and counts it in Failures.
 */
static int
OverFileFree(int fd, const char *path, char *why, size_t size, int *failed)
{
    struct stat st;
    struct stat pst;

    *failed = 0;
    if (hflock(fd, 4, XLOCK_EX|XLOCK_NB) < 0) {
	if (errno == EAGAIN || errno == EACCES) {
	    snprintf(why, size, "in use");
	} else {
	    snprintf(why, size, "lock failed (%s)", strerror(errno));
	    *failed = 1;
	}
	return(0);
    }
    if (fstat(fd, &st) != 0) {
	snprintf(why, size, "fstat failed (%s)", strerror(errno));
	*failed = 1;
    } else if (lstat(path, &pst) != 0) {
	if (errno == ENOENT) {
	    snprintf(why, size, "replaced meanwhile");
	} else {
	    snprintf(why, size, "lstat failed (%s)", strerror(errno));
	    *failed = 1;
	}
    } else if (S_ISLNK(pst.st_mode)) {
	snprintf(why, size, "other names");
    } else if (st.st_nlink == 0 ||
	st.st_dev != pst.st_dev || st.st_ino != pst.st_ino) {
	snprintf(why, size, "replaced meanwhile");
    } else if (st.st_nlink != 1 || !S_ISREG(pst.st_mode)) {
	snprintf(why, size, "other names");
    } else {
	return(1);
    }
    hflock(fd, 4, XLOCK_UN);
    return(0);
}

/*
 * IterSettled() - no group of the active file can be on its way to iteration
 * iter for Hash: each one with the hash has a lower ITER, and its over file
 * there names it, so that dreaderd goes no further for it.  The groups made
 * since the last look are entered first.  Called in the directory of the
 * files, with the over file of iteration iter locked: it is not opened here,
 * as a close() would drop the lock.
 */
static int
IterSettled(const char *Hash, int iter)
{
    Group *group;
    hash_t hv = hhash(Hash);

    (void)RescanActive();
    for (group = GHash[hv.h1 & GHMASK]; group; group = group->gr_Next) {
	int recLen;
	int cur;
	const char *rec;

	if (strcmp(group->gr_Hash, Hash) != 0 ||
	    (rec = KPDBReadRecord(KDBActive, group->gr_GroupName, KP_LOCK, &recLen)) == NULL)
	    continue;
	cur = (int)strtoul(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
	KPDBUnlock(KDBActive, rec);
	if (cur >= iter || !OverFileIsGroups(group, cur))
	    return(0);
    }
    return(1);
}

/*
 * RemovedGroupFiles() - IterInProgress() keeps the file name, of iteration
 * iter for Hash, for a group that may take the iteration.  When the over file
 * of the iteration names a group that is gone, and no other group is on its
 * way (IterSettled()), none has files there (D-323).  Then the over file is
 * removed here with the data files of the iteration.  All is done under the
 * lock of OverFileFree(), the over file last.  For a group made, or made
 * again, after the look at the active file dreaderd waits for the lock at the
 * over file.  Then it finds st_nlink 0 and makes a new one, or goes past it
 * when a removal failed.  So none of its files is removed.
 * With an over file of a higher iteration for Hash in the directory the files
 * stay until that one is gone: a dreaderd that has it open still can go on
 * with it when its group is made again, and the others must get there too.
 * Without an over file nothing holds the iteration, and the data files stay.
 * No removal is printed while the lock is held (OverFileFree()).
 *
 * Called with the over file.  It is removed before the scan comes to the data
 * files (data); with -n they are there still, and not reported again.  With
 * two removed groups -n names the files of the higher iteration only, as
 * that one is there still: a run can remove both.
 * Returns 0 when the file is left alone.  Called in dirPath.
 */
static int
RemovedGroupFiles(const char *dirPath, const char *name, int data, const char *Hash, int iter)
{
    typedef struct DataName {
	struct DataName *next;
	char name[1];
    } DataName;
    DataName *list = NULL;
    DataName **end = &list;
    DataName *d;
    DataName *bad = NULL;	/* this one could not be removed */
    Group *group;
    hash_t hv = hhash(Hash);
    char over[PATH_MAX];
    char owner[sizeof(((OverHead *)0)->oh_Gname) + 1];
    char why[128];
    OverHead oh;
    int recLen;
    int failed = 0;
    int gone = 0;
    int error = 0;
    int higher = 0;
    int fd;

    for (group = GHash[hv.h1 & GHMASK]; group; group = group->gr_Next) {
	if (strcmp(group->gr_Hash, Hash) == 0)
	    break;
    }
    if (group == NULL || (data && ForReal))
	return(0);
    snprintf(over, sizeof(over), "%s", GFName(group->gr_GroupName,
		GRPFTYPE_OVER, 0, 0, iter, &DOpts.ReaderGroupHashMethod));
    if ((!data && strcmp(name, over) != 0) || (fd = open(over, O_RDWR)) < 0)
	return(0);
    why[0] = 0;
    if (OverFileFree(fd, over, why, sizeof(why), &failed) &&
	OverHeadBad(fd, NULL, &oh) == OH_GOOD && oh.oh_Version > 1) {
	snprintf(owner, sizeof(owner), "%.*s", (int)sizeof(oh.oh_Gname), oh.oh_Gname);
	gone = strcmp(GFHash(owner, &DOpts.ReaderGroupHashMethod), Hash) == 0 &&
		IterSettled(Hash, iter) &&
		KPDBReadRecord(KDBActive, owner, 0, &recLen) == NULL;
    }
    if (gone) {
	DIR *dir = opendir(".");
	den_t *den;
	struct stat st;

	while (dir != NULL && (errno = 0, den = readdir(dir)) != NULL) {
	    char h[PATH_MAX];
	    artno_t artBase;
	    int n = 0;
	    int type = ExtractGroupHashInfo(den->d_name,
			DOpts.ReaderGroupHashMethod.gh_type, h, &artBase, &n);

	    if (type == HASHGRP_NONE || strcmp(h, Hash) != 0)
		continue;
	    if ((type & HASHGRPTYPE_OVER) && n > iter)
		higher = 1;
	    if (!(type & HASHGRPTYPE_DATA) || n != iter || lstat(den->d_name, &st) != 0 || !S_ISREG(st.st_mode))
		continue;
	    if ((d = calloc(1, sizeof(*d) + strlen(den->d_name))) == NULL) {
		errno = ENOMEM;
		break;
	    }
	    strcpy(d->name, den->d_name);
	    *end = d;
	    end = &d->next;
	}
	if (dir == NULL || errno != 0) {
	    snprintf(why, sizeof(why), "directory not read (%s)", strerror(errno));
	    failed = 1;
	    gone = 0;
	} else if (higher) {
	    snprintf(why, sizeof(why), "below one of a higher iteration");
	    gone = 0;
	}
	if (dir != NULL)
	    closedir(dir);
	for (d = list; gone && !data && ForReal && d != NULL && bad == NULL; d = d->next) {
	    if (remove(d->name) != 0) {
		error = errno;
		bad = d;
	    }
	}
	if (gone && !data && ForReal && bad == NULL && remove(over) != 0)
	    error = errno;
    }
    close(fd);		/* drops the lock */
    if (!gone && why[0] && !data && (VerboseOpt || failed))
	printf("over file \"%s/%s\" %s - kept\n", dirPath, over, why);
    if (!gone && failed)
	++Failures;
    for (d = list; gone && !data && d != NULL; d = (d == bad) ? NULL : d->next) {
	++BadGroups;
	printf("Group for over file not found, removing %s/%s\n", dirPath, d->name);
	if (d != bad)
	    ++RemovedFiles;
    }
    if (gone && !data && bad == NULL) {
	++BadGroups;
	printf("Group for over file not found, removing %s/%s\n", dirPath, over);
	if (error == 0)
	    ++RemovedFiles;
    }
    if (error) {
	printf("Unable to remove %s/%s: %s\n", dirPath, bad ? bad->name : over, strerror(error));
	++Failures;
    }
    while ((d = list) != NULL) {
	list = d->next;
	free(d);
    }
    return(gone);
}

/*
 * ProcessFile() - process over. and data. files.  All over. files
 *			   are processed first. 
 *
 */

void
ProcessFile(const char *dirPath, const char *name, int top)
{
    artno_t artBase = -1;
    Group *group = NULL;
    Group *groupZ = NULL;
    char path[PATH_MAX];
    char Hash[PATH_MAX];
    char HashZ[PATH_MAX];
    int iter = 0;
    int type = 0;
    int hier;
    int otherDir = 0;
    Group *assumed = NULL;	/* clean -o: its over file of the other layout taken as gone */

    snprintf(path, sizeof(path), "%s/%s", dirPath, name);

    if (DebugOpt > 0)
	printf("ProcessOverviewFile(%s)\n", path);

    ++TotalFiles;

    bzero(Hash, sizeof(Hash));
    bzero(HashZ, sizeof(HashZ));

    /*
     * The names of the configured layout first (D-335); with convert that
     * is the destination method (main() copies it to DOpts), the layout of
     * the files after the conversion.
     */
    if ((type = ExtractGroupHashInfoGz(name, DOpts.ReaderGroupHashMethod.gh_type, Hash, HashZ, &artBase, &iter)) == HASHGRP_NONE) {
	/* Includes the shortened .r0. index name of ResizeGroup(). */
	if (name[0] == '.' && (strncmp(name, ".r0.", 4) == 0 ||
	    RestoreTempName(name) ||
	    ExtractGroupHashInfo(name + 1, DOpts.ReaderGroupHashMethod.gh_type,
				    Hash, &artBase, &iter) != HASHGRP_NONE)) {
	    DeleteTemp(dirPath, name, 0);
	} else {
	    printf("Deleting unknown/stale file: %s/%s\n", dirPath, name);
	    DeleteFile(dirPath, name);
	}
	return;
    }

    if (DebugOpt > 2)
	printf("File: %s  type=%d  artBase=%lld  iter=%d  Hash=%s\n",
					name, type, artBase, iter, Hash);

    hier = ((type & ~(HASHGRPTYPE_OVER | HASHGRPTYPE_DATA)) == HASHGRP_HIER);
    /*
     * A hierarchy data file "d.<n>.X.gz" is the plain data file of group
     * "X.gz" or the compressed one of group "X" (D-318): HashZ is "X".  The
     * file is kept for as long as it is not stale for every one of the
     * two groups that exist.  Either group may have been created since the
     * scan, so a reading that is missing causes the rescan, also when the
     * other one was found: the file must not be judged by one group alone
     * while the other, created in between, is not known yet.
     */
    /*
     * A hierarchy name is the file of a group only in the group's directory
     * (D-336), and the directory depends on the layout (HierDirClass()):
     *  - a reading whose group (in the table, or not known with -w) has the
     *    file's directory in the other hierarchy layout only leaves the file
     *    alone: it may be the live file of a dreaderd started before
     *    readergrouphash was changed, or a copy left by the switch (D-337).
     *    It is neither expired nor removed.  Except when the other reading
     *    is of the configured layout and the group of the first has no over
     *    file in its directory of the other layout (HierOtherOver()): then no
     *    dreaderd writes the file for it (one makes the over file first),
     *    and both readings stay (D-318).  With hierarchy-full that is X's
     *    compressed data "e2e/d.<n>.e2e.x.gz" beside a group e2e.x.gz, whose
     *    plain data has this path in plain hierarchy;
     *  - a reading whose group has its files elsewhere in both layouts, or
     *    in the other layout only but is no group, is dropped: "d.<n>.X.gz"
     *    in the directory of X alone is X's compressed data, in that of X.gz
     *    alone X.gz's plain data.  When both readings are of the directory
     *    (plain hierarchy: e2e.x and e2e.x.gz in e2e/), both stay (D-318).
     *    A file of no reading is the file of no group.
     */
    if (hier) {
	int c = HierDirClass(Hash, dirPath);
	int cZ = HashZ[0] ? HierDirClass(HashZ, dirPath) : HIERDIR_OFF;
	const char *other = NULL;

	if (c == HIERDIR_OTHER && HierGroupKnown(Hash, dirPath))
	    other = Hash;
	else if (cZ == HIERDIR_OTHER && HierGroupKnown(HashZ, dirPath))
	    other = HashZ;
	/*
	 * With clean -o dreaderd is stopped (main()), so no writer of the
	 * other layout is left once the over file there of a group this run
	 * removes the files of (CleanOtherGroup(): also -w) is gone: the file
	 * is then judged as without it, by both readings (D-337).  Gone is a
	 * fact, not a prediction (#527 r2): its removal worked, the file is
	 * not there (OtherOverGone(); -n: would have been made, OtherGone(),
	 * #530 r3); scanDirectory() and CleanTop() take
	 * the over files of a directory first.  A failed removal, or a group
	 * -w leaves out, keeps the over file there, and so the D-336 rule.
	 */
	if (other != NULL && HashZ[0] &&
	    (other == Hash ? cZ : c) == HIERDIR_IN) {
	    Group *og = CleanOtherGroup(other);

	    if (OtherOverGone(other)) {
		/* no writer of the other layout: both readings, D-318 */
		assumed = og;
		c = cZ = HIERDIR_IN;
		other = NULL;
	    }
	}
	if (other != NULL) {
	    Group *og = CleanOtherGroup(other);

	    /*
	     * clean -o (D-337): the file of a group in the active file in its
	     * directory of the other hierarchy layout, whose other reading
	     * (D-318) is not of the configured layout, is a leftover of a
	     * switch made by editing readergrouphash.  When the other reading
	     * is of the configured layout and the over file is not gone (the
	     * case above), the file stays, as without -o.
	     */
	    if (og != NULL &&
		!(HashZ[0] && (other == Hash ? cZ : c) == HIERDIR_IN)) {
		/*
		 * A data file goes only once the old index that covers it is
		 * gone (#527 r3 N1): the over file there of its group was
		 * removed in this run (scanDirectory() and CleanTop() take the
		 * over files first; -n: would be), or there is no entry of
		 * that name (OtherOverEntryGone(), #530 r2: not the writer
		 * question of OtherOverGone(), for which an old over file that
		 * is the configured one by a hard link is none).  When that
		 * removal failed, the data files stay with it.  Also for
		 * the other reading when it is of that directory too (with
		 * hierarchy-full configured, a.bc.z and a.bc.z.gz share a.bc/
		 * in plain hierarchy): a group -w leaves out keeps its files.
		 */
		const char *held = NULL;

		if (type & HASHGRPTYPE_DATA) {
		    const char *second = (other == Hash) ? HashZ : Hash;
		    int cs = (other == Hash) ? cZ : c;

		    if (!OtherOverEntryGone(other))
			held = other;
		    else if (second[0] && cs == HIERDIR_OTHER &&
			     HierGroupKnown(second, dirPath) &&
			     !OtherOverEntryGone(second))
			held = second;
		}
		if (held != NULL) {
		    if (VerboseOpt)
			printf("data file of %s in the directory of the other hierarchy layout kept: its over file there was not removed: %s\n",
								held, path);
		    return;
		}
		CleanOtherCheck(NULL, NULL);
		printf("Removing file of %s in the directory of the other hierarchy layout: %s\n",
							og->gr_GroupName, path);
		/*
		 * DeleteFile() gives 0 with -n: -n reports what a run would
		 * do.  Only the group's real over file name, o.0.<group>
		 * (dreaderd writes no other, GFName() with base 0), records
		 * the group as gone: o.00.<group> or o.1.<group> parse as
		 * its over file too (extractHier()), and the removal of
		 * such a stray copy says nothing of the old index (#530 r3).
		 */
		if (DeleteFile(dirPath, name) == 0 && (type & HASHGRPTYPE_OVER) &&
		    strcmp(name, GFName(og->gr_GroupName, GRPFTYPE_OVER, 0, 0, 0,
					&DOpts.ReaderGroupHashMethod)) == 0)
		    OtherGoneAdd(og->gr_GroupName);
		return;
	    }
	    if (VerboseOpt)
		printf("file of %s in the directory of the other hierarchy layout, left alone: %s\n",
								other, path);
	    return;
	}
	/*
	 * At the top of the group home (D-338) a name of no group whose
	 * directory is the top is no file of ours: an admin's file, or the
	 * file of a group whose directory is a subdirectory (o.0.e2e.test),
	 * or that of the other layout for a group that is gone.  Left as it
	 * is, not removed as the file of no group.
	 */
	if (top && c != HIERDIR_IN && cZ != HIERDIR_IN) {
	    if (VerboseOpt > 1)
		printf("not a file of a group whose directory is the top of the group home, left as it is: %s\n", path);
	    return;
	}
	if (c != HIERDIR_IN && cZ == HIERDIR_IN)
	    snprintf(Hash, sizeof(Hash), "%s", HashZ);
	if (c != HIERDIR_IN || cZ != HIERDIR_IN)
	    HashZ[0] = 0;
	otherDir = (c != HIERDIR_IN && cZ != HIERDIR_IN);
    }
    if (!otherDir) {
	group = FindGroupByHash(Hash, iter, hier);
	if (HashZ[0])
	    groupZ = FindGroupByHash(HashZ, iter, hier);
    }
    if (!otherDir && (group == NULL || (HashZ[0] && groupZ == NULL)) && RescanActive()) {
	/* created since the scan: look up again what was missing */
	if (group == NULL)
	    group = FindGroupByHash(Hash, iter, hier);
	if (HashZ[0] && groupZ == NULL)
	    groupZ = FindGroupByHash(HashZ, iter, hier);
    }
    /*
     * Not for a hierarchy name: it has no iteration, and FindGroupByHash()
     * finds any group of the name, so IterInProgress() could only find the
     * group of a file in another directory (D-336), which no ITER changes.
     */
    if (group == NULL && groupZ == NULL && !hier && IterInProgress(Hash, iter)) {
	/* a known group is taking this iteration (D-285), or a removed one had it */
	if (!RemovedGroupFiles(dirPath, name, (type & HASHGRPTYPE_DATA) != 0, Hash, iter) &&
	    VerboseOpt)
	    printf("file of a group changing its iteration, left alone: %s\n", path);
	return;
    }
    if (group == NULL && groupZ == NULL && top &&
	(type & HASHGRPTYPE_OVER) && !OverNamesGroup(path, Hash)) {
	/*
	 * The top of the group home is where an admin keeps files too: an
	 * over file there is removed as the file of a group that is gone
	 * only when its header names that group (D-338), so a copy such as
	 * o.0.junk~ (the over file name of a group junk~, whose directory is
	 * the top too) stays.
	 */
	if (VerboseOpt)
	    printf("over file of no group at the top of the group home whose header does not name %s, left alone: %s\n", Hash, path);
	return;
    }
    if (group == NULL && groupZ == NULL && top &&
	(type & HASHGRPTYPE_DATA) && !TopGone(Hash) &&
	!(HashZ[0] && TopGone(HashZ))) {
	/*
	 * A data file of no group at the top is removed only when this run
	 * removed that group's over file at the top (the first pass of
	 * CleanTop()): its header named the group, so the group existed.
	 * Else the name is all there is, and an admin's d.0.junk~ stays
	 * (D-338).
	 */
	if (VerboseOpt)
	    printf("data file of no group at the top of the group home with no over file of that group, left alone: %s\n", path);
	return;
    }
    if (group == NULL && groupZ == NULL) {
	/*
	 * If we gave a wildcard, we can't remove stale groups because
	 * we do not have a full group list.
	 */

	++BadGroups;
	printf("Group for over file not found, removing %s\n", path);
	/*
	 * At the top the group counts as removed (its data files go in the
	 * second pass of CleanTop()) only when its over file is gone: when the
	 * removal fails, the data files stay with it (D-338).  DeleteFile()
	 * gives 0 with -n, so -n reports what a run would do.
	 */
	if (DeleteFile(dirPath, name) == 0 && top && (type & HASHGRPTYPE_OVER))
	    TopGoneAdd(Hash);
	return;
    }
    if (group == NULL) {
	group = groupZ;
	groupZ = NULL;
    }

    if (DebugOpt > 2)
	printf("Maps to group: %s\n", group->gr_GroupName);

    if (type & HASHGRPTYPE_OVER) {
	/*
	 * over. file	(fixed length file)
	 */
	int fd;
	OverHead oh;

	if ((fd = open(path, O_RDWR)) >= 0) {
	    char why[128];
	    int failed = 0;
	    int removing = 0;
	    int rmErrno = 0;
	    int status, readErrno;

	    /*
	     * A bad header is removed only when no process has the file
	     * open (OverFileFree(), D-310): an empty file may be one that
	     * dreaderd is setting up for a live group.  The header is read
	     * again under the lock, as it may have been written meanwhile.
	     * -n takes the same decision.  The file is removed under the
	     * lock and printed about only after close() has dropped it: a
	     * printf() blocks while stdout is stalled (a pager, a stopped
	     * terminal), and a dreaderd opening the file would wait for the
	     * lock as long (#536 review).
	     */
	    why[0] = 0;
	    status = OverHeadBad(fd, group, &oh);
	    if (status == OH_BAD && OverFileFree(fd, path, why, sizeof(why), &failed)) {
		status = OverHeadBad(fd, group, &oh);
		if (status == OH_BAD) {
		    removing = 1;
		    if (ForReal && remove(path) != 0)
			rmErrno = errno;
		}
	    }
	    readErrno = errno;
	    close(fd);	/* drops the lock */
	    if (status == OH_READ_ERROR) {
		printf("group %s, file \"%s\" read failed - kept (%s)\n",
		    group->gr_GroupName, path, strerror(readErrno));
		++Failures;
	    } else if (status == OH_UNSUPPORTED) {
		printf("group %s, file \"%s\" %s - kept\n",
		    group->gr_GroupName, path,
		    oh.oh_ByteOrder != OH_BYTEORDER ? "other byte order" :
		    oh.oh_Version > OH_VERSION ? "newer version" : "unknown version");
	    } else if (removing) {
		printf("group %s, file \"%s\" bad file header - removing\n",
		    group->gr_GroupName,
		    path
		);
		/* as DeleteFile() */
		if (rmErrno) {
		    printf("Unable to remove %s: %s\n", path, strerror(rmErrno));
		    ++Failures;
		} else {
		    ++RemovedFiles;
		}
	    } else if (why[0] && (VerboseOpt || failed)) {
		printf("group %s, file \"%s\" bad file header, %s - kept\n",
		    group->gr_GroupName, path, why);
		if (failed)
		    ++Failures;
	    }
	}
    } else if (type & HASHGRPTYPE_DATA) {
	char why[PATH_MAX];
	DataCheck index, indexZ;
	int stale, rmErrno = 0;

	/*
	 * At the top (D-338) the data file is judged by the header of its
	 * group's over file, which DataFileStale() opens by its name: that
	 * must be a regular file (a FIFO there would block the open(), a
	 * link would be read); else the data file is left as it is.
	 */
	if (top && (TopOverIrregular(group, iter, why, sizeof(why)) ||
		    (groupZ != NULL && TopOverIrregular(groupZ, iter, why, sizeof(why))))) {
	    if (VerboseOpt)
		printf("data file left alone: the over file %s of its group is not a regular file: %s\n",
								why, path);
	    return;
	}
	index.fd = indexZ.fd = -1;
	index.recOff = indexZ.recOff = 0;
	index.entries = indexZ.entries = 0;
	index.error = indexZ.error = 0;
	if (!DataIndexPath(&index, group, iter, group == assumed) ||
	    (groupZ && !DataIndexPath(&indexZ, groupZ, iter, groupZ == assumed))) {
	    const char *gone = index.recOff ? groupZ->gr_GroupName : group->gr_GroupName;

	    DataCheckDone(&index);
	    if (VerboseOpt)
		printf("group %s no longer in the active file, skipping %s\n", gone, path);
	    return;
	}
	/* Keep both possible groups' index and record locks through removal.
	 * A rewrite publishes the data files before its new block size (D-353). */
	stale = DataFileStale(&index, group, artBase) &&
		(groupZ == NULL || DataFileStale(&indexZ, groupZ, artBase));
	if (stale) {
	    if (assumed != NULL)
		CleanOtherCheck(&index, &indexZ);
	    if (ForReal && remove(path) != 0)
		rmErrno = errno;
	}
	DataCheckDone(&indexZ);
	DataCheckDone(&index);
	ReportDataCheck(&index, group, artBase, path);
	if (groupZ)
	    ReportDataCheck(&indexZ, groupZ, artBase, path);
	/* A rewrite may have removed the data file since the directory scan. */
	if (stale && rmErrno != ENOENT) {
	    printf("Deleting stale overview data %s: %s\n", group->gr_GroupName, path);
	    if (rmErrno) {
		printf("Unable to remove %s: %s\n", path, strerror(rmErrno));
		++Failures;
	    } else {
		++RemovedFiles;
	    }
	}
    } else {
	printf("Bad Error: Unknown HASHGRPTYPE\n");
    }
}

/*
 * OtherGone - the groups whose over file in their directory of the other
 * hierarchy layout this clean -o run removed (with -n: would have
 * removed), by the real name o.0.<group> only.  With -n it is the evidence
 * that the old over file is gone (OtherOverGone(), OtherOverEntryGone();
 * D-337, #527 r2); a real run asks the file system instead (#530 r3).
 */
static char **OtherGoneList;
static int OtherGoneCount;

static void
OtherGoneAdd(const char *name)
{
    char **n;

    if (OtherGone(name))
	return;
    if ((n = realloc(OtherGoneList, (OtherGoneCount + 1) * sizeof(*OtherGoneList))) == NULL)
	return;			/* the file then stays: no harm */
    OtherGoneList = n;
    if ((OtherGoneList[OtherGoneCount] = strdup(name)) != NULL)
	++OtherGoneCount;
}

static int
OtherGone(const char *name)
{
    int i;

    for (i = 0; i < OtherGoneCount; ++i) {
	if (strcmp(OtherGoneList[i], name) == 0)
	    return(1);
    }
    return(0);
}

/*
 * OtherOverGone() - clean -o: no writer of the other hierarchy layout is left
 * for the group name, the pair bypass of ProcessFile() (D-318, D-337): there
 * is no over file of its own in its directory of the other layout
 * (HierOtherOver(): one that is the configured over file by a link is
 * none), or, with -n, this run would have removed it (OtherGone(), only
 * for a group it removes the files of, CleanOtherGroup()).  In a real run
 * the file system decides, not the record (#530 r3): a removal that
 * worked leaves no file there.  Not for holding back data files:
 * OtherOverEntryGone().
 */
static int
OtherOverGone(const char *name)
{
    Group *og = CleanOtherGroup(name);

    return((!ForReal && og != NULL && OtherGone(og->gr_GroupName)) ||
	   !HierOtherOver(name));
}

/*
 * OtherOverEntryGone() - clean -o: the directory entry of the over file of
 * the group name in its directory of the other hierarchy layout, the old
 * index that covers the data files there, is gone (#527 r3 N1, #530 r2):
 * lstat() of its path fails with ENOENT, or, with -n, this run would have
 * removed it (OtherGone(); in a real run the lstat() decides, #530 r3).  An entry that is the configured over file by a hard
 * link is not gone: on a switch back it is the index of the old data files
 * by its name (HierOtherOver() says no for it, as it asks about a writer).
 * Any other lstat() error, or a path too long: not gone, the data files
 * stay.  When the group's directory is the same in both layouts there is
 * nothing to hold back: 1 (not reached: HierDirClass() gives HIERDIR_IN
 * for such a directory).
 */
static int
OtherOverEntryGone(const char *name)
{
    GroupHashType other = DOpts.ReaderGroupHashMethod;
    Group *og = CleanOtherGroup(name);
    char opath[PATH_MAX];
    char path[PATH_MAX];
    struct stat st;
    int n;

    if (!ForReal && og != NULL && OtherGone(og->gr_GroupName))
	return(1);			/* -n: would have been removed */
    if (DOpts.ReaderGroupHashMethod.gh_type != HASHGRP_HIER)
	return(1);
    other.gh_hierfull = !other.gh_hierfull;
    n = snprintf(opath, sizeof(opath), "%s/%s", PatExpand(GroupHomePat),
			GFName(name, GRPFTYPE_OVER, 0, 1, 0, &other));
    if (n < 0 || (size_t)n >= sizeof(opath))
	return(0);
    n = snprintf(path, sizeof(path), "%s/%s", PatExpand(GroupHomePat),
			GFName(name, GRPFTYPE_OVER, 0, 1, 0,
					&DOpts.ReaderGroupHashMethod));
    if (n < 0 || (size_t)n >= sizeof(path))
	return(0);
    if (strcmp(opath, path) == 0)
	return(1);			/* the same directory in both layouts */
    if (lstat(opath, &st) == 0)
	return(0);
    return(errno == ENOENT);
}

/*
 * OverName() - name parses as an over file name of the configured layout
 * (scanDirectory()'s first pass).
 */
static int
OverName(const char *name)
{
    char Hash[PATH_MAX];
    artno_t artBase = -1;
    int iter = 0;
    int type = ExtractGroupHashInfo(name, DOpts.ReaderGroupHashMethod.gh_type,
						Hash, &artBase, &iter);

    return(type != HASHGRP_NONE && (type & HASHGRPTYPE_OVER) != 0);
}

/*
 * CleanOtherGroup() - with clean -o, the group of the hierarchy name whose
 * files in its directory of the other hierarchy layout this run removes:
 * in the active file and, with -w, matched by it (D-337).  NULL otherwise.
 */
static Group *
CleanOtherGroup(const char *name)
{
    Group *group;

    if (!CleanOther || (group = FindGroupByHash((char *)name, 0, 1)) == NULL)
	return(NULL);
    if (GroupMatch != NULL && WildCmp(GroupMatch, group->gr_GroupName) != 0)
	return(NULL);
    return(group);
}

/*
 * CleanOtherCheck() - clean -o: right before each removal that relies on
 * dreaderd being stopped, ask ReaderRunning() again (#527 r1, M2).  The
 * check in main() is an observation, not a lock: a dreaderd started during
 * the run (dreaderd removes its old pid file and socket and makes new ones)
 * may write the files of the other layout again, so the run stops at once,
 * exit 1, and at most the one file whose removal was already under way when
 * dreaderd started is gone.  It costs an open() of the pid file and a
 * connect() per file.
 */
static void
CleanOtherCheck(DataCheck *check, DataCheck *checkZ)
{
    char why[PATH_MAX + 128];

    if (ReaderRunning(why, sizeof(why))) {
	/* Release data-check locks before reporting why the run stopped. */
	if (check != NULL) {
	    DataCheckDone(checkZ);
	    DataCheckDone(check);
	}
	fprintf(stderr, "clean -o: dreaderd may be running (%s): stopped, %d files removed before; stop dreaderd and run it again\n",
							why, RemovedFiles);
	exit(1);
    }
}

/*
 * ReaderRunning() - a dreaderd of this site may be running (clean -o,
 * D-337), with the reason in why.  Two signs, both of dreaderd's own:
 *  - its pid file <path_log>/dreaderd.pid, which it writes when it starts
 *    and leaves behind when it exits, names a live process (kill(pid, 0);
 *    EPERM: a process of another user).  A pid that a new process got
 *    after dreaderd died counts too: the admin removes the stale file;
 *  - its control socket (dreader_socket, path_run; drcmd uses it) accepts
 *    a connection.  dreaderd binds it after writing the pid file and
 *    before it forks the processes that write the overview; a socket left
 *    behind refuses the connection (ECONNREFUSED).
 * When it cannot be told (the pid file cannot be read or holds no pid,
 * connect() fails otherwise, or gets no answer within READER_CONNECT_WAIT
 * seconds: ReaderConnect()), 1: a pid file of a crashed dreaderd that
 * holds no pid must be removed by hand.  A socket path too long is no
 * sign: dreaderd refuses to start with it.
 */
static int
ReaderRunning(char *why, size_t size)
{
    char pidPath[PATH_MAX];
    struct sockaddr_un soun;
    const char *sockpath;
    FILE *fi;
    int fd;
    int n;

    n = snprintf(pidPath, sizeof(pidPath), "%s/dreaderd.pid", PatExpand(LogHomePat));
    if (n < 0 || (size_t)n >= sizeof(pidPath)) {
	snprintf(why, size, "the path of dreaderd.pid is too long");
	return(1);
    }
    if ((fi = fopen(pidPath, "r")) != NULL) {
	long pid = 0;
	int ok = (fscanf(fi, "%ld", &pid) == 1 && pid > 0 && pid <= 0x7fffffffL);

	fclose(fi);
	if (!ok) {
	    snprintf(why, size, "%s holds no pid; remove it if no dreaderd runs", pidPath);
	    return(1);
	}
	if (kill((pid_t)pid, 0) == 0 || errno == EPERM) {
	    snprintf(why, size, "%s names the live process %ld; remove the file if that is no dreaderd", pidPath, pid);
	    return(1);
	}
    } else if (errno != ENOENT) {
	snprintf(why, size, "cannot read %s: %s", pidPath, strerror(errno));
	return(1);
    }

    sockpath = PatRunExpand(DReaderSocketPat);
    memset(&soun, 0, sizeof(soun));
    if (strlen(sockpath) >= sizeof(soun.sun_path))
	return(0);
    soun.sun_family = AF_UNIX;
    snprintf(soun.sun_path, sizeof(soun.sun_path), "%s", sockpath);
    if ((fd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0) {
	snprintf(why, size, "socket: %s", strerror(errno));
	return(1);
    }
    n = ReaderConnect(fd, &soun, READER_CONNECT_WAIT);
    close(fd);
    if (n == 0) {
	snprintf(why, size, "its control socket %s accepts connections", sockpath);
	return(1);
    }
    if (n == ECONNREFUSED || n == ENOENT)
	return(0);
    if (n == ETIMEDOUT)
	snprintf(why, size, "cannot tell by its control socket %s: no answer to a connection in %d s", sockpath, READER_CONNECT_WAIT);
    else if (n == EAGAIN || n == EWOULDBLOCK)
	snprintf(why, size, "cannot tell by its control socket %s: it takes no connection now (its backlog is full)", sockpath);
    else
	snprintf(why, size, "cannot tell by its control socket %s: %s", sockpath, strerror(n));
    return(1);
}

/*
 * ReaderConnect() - connect the AF_UNIX stream socket fd to soun and wait at
 * most secs seconds for it (#527 r2 N2): a blocking connect() to the
 * socket of a dreaderd that does not accept (wedged, its listen backlog
 * full) can wait for ever on some systems.  The socket is non-blocking:
 * connect() then fails at once with EAGAIN on Linux when the backlog is
 * full, or with EINPROGRESS (other systems) while the connection is
 * pending, which poll() waits for.  Returns 0 when connected, else the
 * error: ETIMEDOUT when no answer came in time (a listener that does not
 * answer: ReaderRunning() takes it as running), the connect() or SO_ERROR
 * error otherwise (ECONNREFUSED, ENOENT: nobody listens).  A signal does
 * not restart the wait: secs is the whole wait (#530 r1 N4).
 */
static int
ReaderConnect(int fd, const struct sockaddr_un *soun, int secs)
{
    socklen_t len = (socklen_t)offsetof(struct sockaddr_un, sun_path[strlen(soun->sun_path) + 1]);
    long long end = ReaderNowMs() + secs * 1000LL;
    long long left;
    struct pollfd pfd;
    socklen_t elen;
    int flags;
    int err;
    int r;

    if ((flags = fcntl(fd, F_GETFL, 0)) < 0 ||
	fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0)
	return(errno);
    if (connect(fd, (const struct sockaddr *)soun, len) == 0)
	return(0);
    if (errno != EINPROGRESS && errno != EALREADY && errno != EINTR)
	return(errno);
    pfd.fd = fd;
    pfd.events = POLLOUT;
    pfd.revents = 0;
    do {
	left = end - ReaderNowMs();
	r = (left > 0) ? poll(&pfd, 1, (int)left) : 0;
    } while (r < 0 && errno == EINTR);
    if (r < 0)
	return(errno);
    if (r == 0)
	return(ETIMEDOUT);
    err = 0;
    elen = sizeof(err);
    if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &err, &elen) < 0)
	return(errno);
    return(err);
}

/*
 * ReaderNowMs() - milliseconds of CLOCK_MONOTONIC (time() where there is
 * none), for ReaderConnect()'s deadline.
 */
static long long
ReaderNowMs(void)
{
#ifdef CLOCK_MONOTONIC
    struct timespec ts;

    if (clock_gettime(CLOCK_MONOTONIC, &ts) == 0)
	return((long long)ts.tv_sec * 1000LL + ts.tv_nsec / 1000000L);
#endif
    return((long long)time(NULL) * 1000LL);
}

/*
 * getDataEntries() - clean keeps the historical OD_HARTS fallback for a
 * missing or unfinished index.  With an unsupported header (0) or failed
 * open or read (-1, errno set), guessing a block size could remove live
 * data, e.g. block 64 with 64 articles per file (D-352). The caller
 * closes *locked after its decision and any removal. A busy or replaced
 * index gives no block size (0) either.
 */
int
getDataEntries(const char *path, int *locked)
{
    OverHead oh;
    struct stat st;
    int fd, status;

    if ((fd = open(path, O_RDONLY)) < 0)
	return(errno == ENOENT ? OD_HARTS : -1);
    *locked = fd;
    /* The same range as hflock(fd, 4), without its -d5 printf. */
    if (rflock(fd, 4, 4, XLOCK_SH | XLOCK_NB) < 0)
	return(errno == EAGAIN || errno == EACCES ? 0 : -1);
    if (fstat(fd, &st) < 0)
	return(-1);
    if (st.st_nlink == 0)
	return(0);
    status = OverHeadBad(fd, NULL, &oh);
    if (status == OH_READ_ERROR)
	return(-1);
    if (status == OH_UNSUPPORTED)
	return(0);
    if (status == OH_BAD)
	return(OD_HARTS);
    return(OverHeadDataEntries(&oh));
}
