
/*
 * DHISEXPIRE.C	- Expire the history file with minimal downtime
 *
 * (c)Copyright 2002, Russell Vincent, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 */

#include "defs.h"

#define	USE_DEADMAGIC

int VerboseOpt = 0;
int QuietOpt = 0;
int ShowProgress = 0;
int DonePause = 0;
int UseNewHistory = 0;
int DoRemember = 1;
int UnDead = 0;
int FileCopy = 0;
time_t MaxAge = -1;
int MustExit = 0;
int DeadFd = -1;	/* history marked dead and not yet replaced */
int OldStaysDead = 0;	/* no -a: the old history is left marked dead */
char *FileName = NULL;
char NewFileName[PATH_MAX];
char OldFileName[PATH_MAX];
int HistoryVersion = 0;
int HeadSize = 0;
int DeadWait = 60;	/* -w: seconds to wait for writers once dead */
int HupIgnored = 0;	/* SIGHUP was ignored at the start (nohup) */

void DoUnDead(int fd);
void DoExpire(int fd, uint32 hsize, int rsize);
int ServerCmd(char *cmd);
void Fail(char *fname, char *errmsg);
void OpenBackup(void);
void BackupOld(void);
void CopyBackup(int fd);
void InstallNew(void);
void CopyNew(void);
char InstallTmp[PATH_MAX + 8];	/* -m: the copy of the new history */
char BackupTmp[PATH_MAX + 8];	/* the backup until it is complete: not
				 * .new, which the new history can be */
struct stat LinkSt;		/* the history when OpenBackup() linked it */
int BackupFd = -1;	/* -m: BackupTmp, open for the copy after the switch */

/*
 * Copy a history file name (plus suffix) into one of the PATH_MAX buffers;
 * a name that does not fit is refused, not cut: a cut name is a different
 * file, and the backup or new history would go there.
 */
static void
setFileName(char *buf, size_t size, const char *name, const char *suffix)
{
    int n = snprintf(buf, size, "%s%s", name, suffix);

    if (n < 0 || (size_t)n >= size) {
	fprintf(stderr, "dhisexpire: file name too long (%s): %.64s...\n",
		strerror(ENAMETOOLONG), name);
	exit(1);
    }
}

/*
 * Are a and b the same name in the same directory?  Only links to directories
 * are followed: rename() replaces a link at the name itself, and what it leads
 * to stays.  A directory that cannot be looked at ends the run: taken for
 * another one, a history could be removed as a backup.
 */
static int
sameName(const char *a, const char *b)
{
    const char *path[2];
    const char *base[2];
    struct stat st[2];
    int i;

    path[0] = a;
    path[1] = b;
    for (i = 0; i < 2; ++i) {
	char dir[PATH_MAX + 8];
	char *p;

	snprintf(dir, sizeof(dir), "%s", path[i]);
	if ((p = strrchr(dir, '/')) == NULL) {
	    base[i] = path[i];
	    snprintf(dir, sizeof(dir), ".");
	} else {
	    base[i] = path[i] + (p - dir) + 1;
	    p[(p == dir) ? 1 : 0] = 0;
	}
	if (stat(dir, &st[i]) < 0) {
	    char emsg[PATH_MAX + 256];

	    snprintf(emsg, sizeof(emsg), "Unable to look at the directory of %s: %s",
		path[i], strerror(errno));
	    Fail(NULL, emsg);
	}
    }
    return(st[0].st_dev == st[1].st_dev && st[0].st_ino == st[1].st_ino &&
	strcmp(base[0], base[1]) == 0);
}

/*
 * The backup (and BackupTmp, its name until it is complete) replaces what is
 * at its name.  That must not be a history of this run: the old one or the
 * new one would be lost, or the old one, marked dead, put in place again.
 */
static void
checkBackupName(void)
{
    char tmpName[PATH_MAX + 8];
    char emsg[PATH_MAX + 256];
    const char *used[3];
    struct stat st;
    int i;

    snprintf(BackupTmp, sizeof(BackupTmp), "%s.tmp", OldFileName);
    snprintf(tmpName, sizeof(tmpName), "%s.tmp", FileName);	/* InstallTmp */
    used[0] = FileName;
    used[1] = NewFileName;
    used[2] = FileCopy ? tmpName : FileName;
    for (i = 0; i < 3; ++i) {
	if (sameName(OldFileName, used[i]) || sameName(BackupTmp, used[i])) {
	    fprintf(stderr, "dhisexpire: the backup %s or its temporary file %s would replace %s. "
		"The history was not changed. Give the backup another name with -o.\n",
		OldFileName, BackupTmp, used[i]);
	    exit(1);
	}
    }
    /* no file can be renamed over a directory */
    if (lstat(OldFileName, &st) == 0)
	errno = S_ISDIR(st.st_mode) ? EISDIR : ENOENT;
    if (errno != ENOENT) {
	snprintf(emsg, sizeof(emsg), "Unable to make the history backup %s: %s",
	    OldFileName, strerror(errno));
	Fail(NULL, emsg);
    }
}

void
Usage(void)
{
    printf("Expire old entries in the history file.\n\n");
    printf("dhisexpire [-a] [-p] [-r remember] [-T seconds] [-v] [-x]\n");
    printf("           [-C diablo.config] [-d[n]] [-V] dhistory-file [new-history]\n");
    printf("  where:\n");
    printf("\t-a\t- rename the new history to old history when finished\n");
    printf("\t\t  (without -a the old history stays marked dead: run dhisexpire -u\n");
    printf("\t\t  to make it usable again, or install the new one yourself)\n");
    printf("\t-m\t- rename history files across filesystems (file copy;\n");
    printf("\t\t  a link on the same filesystem)\n");
#ifndef	USE_DEADMAGIC
    printf("\t-P\t- don't pause diablo server\n");
#endif
    printf("\t-ofile\t- set path/name for backup of old history file\n");
    printf("\t-p\t- show progress on stdout\n");
    printf("\t-rN\t- set rememberdays\n");
    printf("\t-TN\t- don't dump articles older than N seconds\n");
    printf("\t-u\t- remove dead flag for a history file\n");
    printf("\t-v\t- be a little more verbose\n");
    printf("\t-wN\t- wait at most N seconds for running writers (default 60)\n");
    printf("\t-x\t- keep records older than rememberdays old\n");
    printf("\t-Cfile\t- specify diablo.config to use\n");
    printf("\t-d[n]\t- set debug [with optional level]\n");
    printf("\t-V\t- print version and exit\n");
    exit(1);
}

#ifdef USE_DEADMAGIC
/*
 * A signal while the history is marked dead: mark it alive again.  Only
 * calls that are safe in a signal handler.
 */
void
sigDead(int sigNo)
{
    HistHead hh;
    ssize_t n;

    if (DeadFd >= 0 && pread(DeadFd, &hh, sizeof(hh), 0) == sizeof(hh) &&
						hh.hmagic == HDEADMAGIC) {
	hh.hmagic = HLIVEMAGIC(&hh);
	/* a failure cannot be reported from here; a cast does not silence gcc */
	n = pwrite(DeadFd, &hh, sizeof(hh), 0);
	(void)n;
    }
    _exit(1);
}
#endif

/*
 * Is the file open as BackupFd still the one at BackupTmp?  When it returns 0,
 * errno is 0 if another file or none is there, else why that is not known.
 */
static int
backupIsOurs(void)
{
    struct stat a;
    struct stat b;

    if (fstat(BackupFd, &a) < 0 || stat(BackupTmp, &b) < 0) {
	if (errno == ENOENT)
	    errno = 0;
	return(0);
    }
    errno = 0;
    return(a.st_dev == b.st_dev && a.st_ino == b.st_ino);
}

/*
 * The run that writes the file at BackupTmp holds a lock on it until the file
 * has its final name.  Another run can begin on the new history meanwhile.
 * Without the lock no run removes or renames the file.  Returns NULL when
 * the file open as BackupFd is locked and still at BackupTmp, else the reason.
 */
static const char *
lockBackup(void)
{
    if (hflock(BackupFd, HDEADLOCK, XLOCK_EX|XLOCK_NB) == 0) {
	if (backupIsOurs())
	    return(NULL);
	if (errno != 0)
	    return(strerror(errno));
    } else if (errno != EAGAIN && errno != EACCES) {
	return(strerror(errno));
    }
    return("another dhisexpire is writing it");
}

/*
 * A signal while CopyBackup() copies: the new history is in use, so only the
 * unfinished backup is removed, and no history is touched.  Only calls that
 * are safe in a signal handler.
 */
void
sigBackup(int sigNo)
{
    static const char msg[] = "dhisexpire: ended by a signal while copying the old history: "
			"the new history is in use, there is no backup of the old one\n";

    if (backupIsOurs())
	unlink(BackupTmp);
    WriteBestEffort(2, msg, sizeof(msg) - 1);
    _exit(1);
}

/* SIGALRM ends the wait for running writers (-w) */
void
sigWait(int sigNo)
{
}

void
sigInt(int sigNo)
{
    printf("Exit signal caught - exiting\n");
    ++MustExit;
    if (MustExit > 3)
	exit(1);
}

/*
 * Keep others from changing records of the history fd until the new one is
 * in place: a change of a record that is copied already would be lost
 * (D-269).  Held until fd is closed or DoExpire() gives it back.  Another
 * run holds it too, so the history can be another one after the wait.
 * Nothing was made or changed yet, so a failure just ends the run.
 */
static void
lockUpdates(int fd)
{
    struct stat a;
    struct stat b;
    int r;

    if (hflock(fd, HUPDLOCK, XLOCK_EX|XLOCK_NB) < 0) {
	if (!QuietOpt) {
	    printf("Waiting for programs that change records of %s\n", FileName);
	    fflush(stdout);
	}
	nrsignal(SIGALRM, sigWait);
	alarm((DeadWait > INT_MAX / 10) ? INT_MAX : DeadWait * 10);
	r = hflock(fd, HUPDLOCK, XLOCK_EX|XLOCK_INTR);
	alarm(0);
	nrsignal(SIGALRM, SIG_IGN);
	if (r < 0) {
	    fprintf(stderr, "%s: %s. The history was not changed.\n",
		(errno == EINTR) ? "Timed out waiting for another dhisexpire or programs that change history records" :
		"Unable to lock the history for updates", strerror(errno));
	    exit(1);
	}
    }
    r = (fstat(fd, &a) < 0 || stat(FileName, &b) < 0) ? errno : 0;
    if (r != 0 && r != ENOENT) {
	fprintf(stderr, "Unable to look at the history %s: %s. The history was not changed.\n",
	    FileName, strerror(r));
	exit(1);
    }
    if (r != 0 || a.st_dev != b.st_dev || a.st_ino != b.st_ino) {
	fprintf(stderr, "%s was replaced or moved away meanwhile, by another dhisexpire for example: this run changed nothing\n", FileName);
	exit(1);
    }
}

int
main(int ac, char **av)
{
    int fd;
    int i;
    uint32 hsize = 1024 * 1024;
    int rsize;
    struct stat st;
    struct sigaction sa;

    if (sigaction(SIGHUP, NULL, &sa) == 0 && sa.sa_handler == SIG_IGN)
	HupIgnored = 1;
    /*
     * Output that nobody reads any more must not end the run: that could leave
     * the history marked dead, or the new one in use without a backup.
     */
    rsignal(SIGPIPE, SIG_IGN);

    NewFileName[0] = 0;
    OldFileName[0] = 0;

    LoadDiabloConfig(ac, av);

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];

	if (*ptr != '-') {
	    if (FileName) {
		if (NewFileName[0] != 0) {
		    fprintf(stderr, "unexpected argument\n");
		    exit(1);
		}
		setFileName(NewFileName, sizeof(NewFileName), ptr, "");
		continue;
	    }
	    FileName = ptr;
	    continue;
	}
	ptr += 2;
	switch(ptr[-1]) {
	case 'a':
	    UseNewHistory = 1; 
	    break;
	case 'm':
	    FileCopy = 1; 
	    break;
#ifndef	USE_DEADMAGIC
	case 'P':
	    DonePause = 1;
	    break;
#endif
	case 'o':
	    if (*ptr == 0)
		ptr = av[++i];
	    if (ptr == NULL)
		Usage();
	    setFileName(OldFileName, sizeof(OldFileName), ptr, "");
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
	case 'u':
	    UnDead = 1;
	    break;
	case 'v':
	    if (*ptr)
		VerboseOpt = strtol(ptr, NULL, 0);
	    else
		++VerboseOpt;
	    break;
	case 'w':
	    DeadWait = strtol(*ptr ? ptr : av[++i], NULL, 0);
	    if (DeadWait <= 0)
		Usage();
	    break;
	case 'x':
	    DoRemember = 0;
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
	    fprintf(stderr, "illegal option: %s\n", ptr - 2);
	    Usage();
	}
    }

    if (FileName == NULL) {
	Usage();
    }
    if (NewFileName[0] == 0)
	setFileName(NewFileName, sizeof(NewFileName), FileName, ".new");
    if (OldFileName[0] == 0)
	setFileName(OldFileName, sizeof(OldFileName), FileName, ".bak");
    if (strcmp(OldFileName, "0") == 0)
	OldFileName[0] = 0;

    if ((fd = open(FileName, O_RDWR)) >= 0 && fstat(fd, &st) == 0) {
	/*
	 * new style history file has a header
	 */

	HistHead hh;

	if (UnDead) {
	    struct stat now;

	    /*
	     * A dhisexpire at work holds this lock while the history is
	     * dead: it puts the new one in place, and programs that find
	     * the old one alive would go on with it after that (D-803).
	     */
	    if (hflock(fd, HDEADLOCK, XLOCK_EX|XLOCK_NB) < 0) {
		if (errno == EAGAIN || errno == EACCES)
		    fprintf(stderr, "A dhisexpire is at work on %s: wait until it has ended. The history was not changed.\n",
			FileName);
		else
		    fprintf(stderr, "Unable to lock the history dead marker: %s. The history was not changed.\n",
			strerror(errno));
		exit(1);
	    }
	    /* it can have put the new one in place since our open */
	    if (stat(FileName, &now) < 0 || now.st_dev != st.st_dev || now.st_ino != st.st_ino) {
		fprintf(stderr, "%s was replaced or moved away meanwhile: this run changed nothing\n", FileName);
		exit(1);
	    }
	    DoUnDead(fd);
	    close(fd);
	    return(0);
	}
	lockUpdates(fd);
	if (read(fd, &hh, sizeof(hh)) != sizeof(hh)) {
	    perror("Corrupted history file");
	    exit(1);
	}
	if (!HistHeadMagicOK(&hh)) {
	    fprintf(stderr, "Corrupted history file - bad magic\n");
	    exit(1);
	}
	if (HistoryShareLock(fd, FileName) < 0) {
	    perror("History lock failed");
	    exit(1);
	}
	if (hh.version < HVERSION_HASH || hh.version > HVERSION) {
	    fprintf(stderr, "WARNING! Version mismatch file V%d, expecting V%d to V%d\n", hh.version, HVERSION_HASH, HVERSION);
	    fprintf(stderr, "dump may be invalid\n");
	}
	/*
	 * The new history is created with diablo.config's msgidhash and the
	 * entries are copied with their hashes, so both must be the same.
	 */
	if (HistHeadMsgIdHash(&hh) != DOpts.MsgIdHashMethod) {
	    fprintf(stderr, "%s is hashed with msgidhash %s, diablo.config has msgidhash %s: not expired\n",
		FileName, MsgIdHashName(HistHeadMsgIdHash(&hh)),
		MsgIdHashName(DOpts.MsgIdHashMethod));
	    exit(1);
	}
	/*
	 * A damaged header must not make the record size 0 (division by
	 * zero below) or smaller than a record (reads past each one).
	 */
	if (hh.henSize < HistRecSize(hh.version) || hh.henSize > 4096) {
	    fprintf(stderr, "Corrupted history file - record size %d (expected %d)\n",
		(int)hh.henSize, (int)HistRecSize(hh.version));
	    exit(1);
	}
	rsize = hh.henSize;
	hsize = hh.hashSize;
	HistoryVersion = hh.version;
	HeadSize = hh.headSize;

	lseek(fd, hh.headSize, 0);

	if (!QuietOpt)
	    printf("Hash table has %u entries, record size %d\n",
	    hsize,
	    rsize
	);

	if (UseNewHistory && OldFileName[0])
	    checkBackupName();
	DoExpire(fd, hsize, rsize);
	if (BackupFd >= 0)
	    CopyBackup(fd);

	close(fd);
    } else {
	perror("History open failed");
	exit(1);
    }
    return(0);
}

void
DoUnDead(int fd)
{
    HistHead hh = { 0 };

    if (lseek(fd, 0, SEEK_SET) == -1) {
	perror("Unable to seek to pos 0 in history");
	return;
    }
    if (read(fd, &hh, sizeof(hh)) != sizeof(hh)) {
	perror("Unable to read history header");
	return;
    }
    if (hh.hmagic != HDEADMAGIC) {
	fprintf(stderr, "History file not marked as dead\n");
	return;
    }
    if (hh.version < HVERSION_HASH || hh.version > HVERSION) {
	 fprintf(stderr, "ERROR! Version mismatch file V%d, expecting V%d to V%d\n", hh.version, HVERSION_HASH, HVERSION);
	return;
    }
    hh.hmagic = HLIVEMAGIC(&hh);
    if (lseek(fd, 0, SEEK_SET) == -1) {
	perror("Unable to seek to pos 0 in history");
	return;
    }
    if (write(fd, &hh, sizeof(hh)) != sizeof(hh)) {
	perror("Unable to write history header");
	return;
    }
    printf("History file %s no longer marked as dead\n", FileName);
}

void
DoExpire(int fd, uint32 hsize, int rsize)
{
    char *hbuf;
    int hlen = rsize * 4096;
    int n;
    int rememberMins = DOpts.RememberSecs / 60;
    uint32 gmt = time(NULL) / 60;
    off_t seekpos = 0;
    HistIndex totalentries, okcount = 0, count = 0, failed = 0;
    HistIndex ExpireDropCount = 0, ExpireKeepCount = 0, MaxAgeCount = 0;
    off_t table = (off_t)hsize * HistSlotSize(HistoryVersion);
    int r;
    History entry, *h = &entry;
    struct stat newSt = { 0 };
    int finished = 0;
    int synced = 0;
    struct timeval tstart;
    struct timeval tend;
    double elapsed;

    hbuf = (char *)malloc(hlen);
    if (hbuf == NULL) {
	fprintf(stderr, "Unable to malloc %d bytes (%s)\n", hlen,
							strerror(errno));
	exit(1);
    }

    seekpos = lseek(fd, table + (HistoryVersion > 1 ? rsize : 0), SEEK_CUR);

    {
	struct stat st;

	if (fstat(fd, &st) == -1) {
	    fprintf(stderr, "Unable to fstat history: %s\n", strerror(errno));
	    exit(1);
	}
	totalentries = (st.st_size - seekpos) / rsize;
	if (!QuietOpt)
	    printf("History entries start at offset %lld, %llu records\n",
				(long long)seekpos, totalentries);
    }

    HistoryOpen(NewFileName, HGF_FAST|HGF_NOSEARCH|HGF_EXCHECK);
    if (stat(NewFileName, &newSt) < 0) {
	fprintf(stderr, "Unable to look at the new history %s: %s\n",
	    NewFileName, strerror(errno));
	Fail(NewFileName, "The old history was not changed");
    }

    gettimeofday(&tstart, NULL);

    while (!finished || MustExit) {
	int i;

	{
	    ssize_t r;
	    char emsg[256];

	    /*
	     * A read error is not the end of the file: stop here and keep
	     * the old history rather than install a truncated copy.  A
	     * partial last record reads as the end too; the second pass
	     * must find it at its start.
	     */
	    r = HistoryReadRecords(fd, hbuf, hlen, rsize);
	    if (r < 0) {
		snprintf(emsg, sizeof(emsg),
		    "Error reading the history file: %s", strerror(errno));
		Fail(NewFileName, emsg);
	    }
	    n = r / rsize;
	}

	if (n == 0) {
	    /*
	     * The feeder waits for the sync in HistoryClose(): write most of
	     * the new history before, then look for records added meanwhile.
	     * A failure must end the run: Linux reports it only once.
	     */
	    if (DonePause == 0 && !synced) {
		synced = 1;
		if (HistorySync() < 0) {
		    perror("fsync");
		    Fail(NewFileName, "Unable to write the new history");
		}
		/* Hold all chains through the last copy on downgrade so
		 * even a late overflow fails before we write the dead magic. */
		if (HistoryVersion == 4 && !DOpts.History64) {
		    nrsignal(SIGALRM, sigWait);
		    alarm(DeadWait);
		    r = rflock(fd, HeadSize, table, XLOCK_EX|XLOCK_INTR);
		    alarm(0);
		    nrsignal(SIGALRM, SIG_IGN);
		    if (r < 0)
			Fail(NewFileName, "Unable to drain history writers for downgrade");
		}
		continue;
	    }
	    /* what can still be found out while the old history is in use */
	    if (DonePause == 0 && UseNewHistory) {
		struct stat st;

		/* can a backup be made? */
		if (OldFileName[0])
		    OpenBackup();
		/* the new history is put in place by its name: is it still there? */
		if (stat(NewFileName, &st) < 0) {
		    fprintf(stderr, "Unable to look at the new history %s: %s\n",
			NewFileName, strerror(errno));
		    Fail(NULL, "The old history was not changed");
		}
		if (st.st_dev != newSt.st_dev || st.st_ino != newSt.st_ino)
		    Fail(NULL, "The new history was removed or replaced during the run");
	    }
#ifdef USE_DEADMAGIC
	    if (DonePause > 0) {
		if (DonePause == 2) {
		    DonePause = 5;
		    if (HistoryClose() != RCOK)
			Fail(NewFileName, "Unable to write the new history");
		    /*
		     * Until the rename in InstallNew() the name stays at the
		     * old history, so a failure leaves it in place.
		     */
		    if (UseNewHistory) {
			if (FileCopy)
			    CopyNew();
			if (OldFileName[0] && BackupFd < 0)
			    BackupOld();
			InstallNew();
		    }
		    if (!UseNewHistory)
			OldStaysDead = 1;
		    DeadFd = -1;	/* the old history is replaced, or a backup */
		    hflock(fd, HDEADLOCK, XLOCK_UN);
		    hflock(fd, HUPDLOCK, XLOCK_UN);	/* they go to the new one */
		}
		finished = 1;
	    } else {
		off_t seekpos = lseek(fd, 0, SEEK_CUR);
		HistHead hh = { 0 };
		struct stat a;
		struct stat b;

		/*
		 * Held while the history is dead, until it is replaced or
		 * alive again (also when we die): openers that find it dead
		 * wait only while it is held.
		 */
		if (hflock(fd, HDEADLOCK, XLOCK_EX|XLOCK_NB) < 0)
		    Fail(NewFileName, "Unable to lock the history dead marker");
		/*
		 * Another run that began on the same file may have put its
		 * new history in place: ours has none of the entries added
		 * since.  No run can do that from here on, we hold the lock.
		 */
		r = (fstat(fd, &a) < 0 || stat(FileName, &b) < 0) ? errno : 0;
		if (r != 0 && r != ENOENT) {
		    char emsg[PATH_MAX + 256];

		    snprintf(emsg, sizeof(emsg), "Unable to look at the history %s: %s",
			FileName, strerror(r));
		    Fail(NewFileName, emsg);
		}
		if (r != 0 || a.st_dev != b.st_dev || a.st_ino != b.st_ino) {
		    char emsg[PATH_MAX + 256];

		    snprintf(emsg, sizeof(emsg), "%s was replaced or moved away during the run: "
			"it stays as it is now, the new history of this run is removed", FileName);
		    Fail(NewFileName, emsg);
		}
		if (lseek(fd, 0, SEEK_SET) == -1)
		    Fail(NewFileName, "Unable to seek to pos 0 in history");
		if (read(fd, &hh, sizeof(hh)) != sizeof(hh))
		    Fail(NewFileName, "Unable to read history header");
		hh.hmagic = HDEADMAGIC;
		if (lseek(fd, 0, SEEK_SET) == -1)
		    Fail(NewFileName, "Unable to seek to pos 0 in history");
		/*
		 * From the write on the history stays dead until it is
		 * replaced: Fail() and the signal handler mark it alive again.
		 * Set them up first, so that no signal leaves it dead; both
		 * change only a magic that is dead.
		 */
		DeadFd = fd;
		rsignal(SIGINT, sigDead);
		if (!HupIgnored)
		    rsignal(SIGHUP, sigDead);
		rsignal(SIGTERM, sigDead);
		if (WriteAll(fd, &hh, sizeof(hh)) < 0) {
		    perror("historyheadwrite");
		    /* it can have ended inside the magic, which DoUnDead() refuses */
		    hh.hmagic = HLIVEMAGIC(&hh);
		    if (pwrite(fd, &hh, sizeof(hh), 0) != sizeof(hh))
			perror("Unable to restore the history header");
		    Fail(NewFileName, "Unable to write history header");
		}
		/*
		 * Wait for the adds and updates that began before the dead
		 * magic: they hold a hash chain lock.  Later ones find the
		 * magic dead under their lock and wait for the new history,
		 * so the copy below gets every added record (an update finds
		 * the magic dead after its write and does it again there).
		 * A writer that hangs must not keep the history dead.
		 */
		nrsignal(SIGALRM, sigWait);
		alarm(DeadWait);
		r = rflock(fd, HeadSize, table,
						XLOCK_EX|XLOCK_INTR);
		alarm(0);
		nrsignal(SIGALRM, SIG_IGN);
		if (r < 0) {
		    char emsg[256];

		    snprintf(emsg, sizeof(emsg), "%s: %s",
			(errno == EINTR) ? "Timed out waiting for running history writers" :
			"Unable to lock the history hash chains", strerror(errno));
		    logit(LOG_ERR, "dhisexpire: %s", emsg);
		    Fail(NewFileName, emsg);
		}
		if (rflock(fd, HeadSize, table,
							XLOCK_UN) < 0)
		    Fail(NewFileName, "Unable to unlock the history hash chains");
		if (lseek(fd, seekpos, SEEK_SET) == -1)
		    Fail(NewFileName, "Unable to seek in history");
		DonePause = 2;
	    }
#else
	    if (DonePause > 0) {
		if (DonePause == 2) {
		    rsignal(SIGINT, sigInt);
		    if (!HupIgnored)
			rsignal(SIGHUP, sigInt);
		    rsignal(SIGTERM, sigInt);
		    rsignal(SIGALRM, SIG_IGN);
		    DonePause = 3;
		    if (ServerCmd("pause") == 0)
			Fail(NewFileName, "Unable to pause diablo server");
		    DonePause = 4;
		    if (HistoryClose() != RCOK)
			Fail(NewFileName, "Unable to write the new history");
		    /*
		     * Until the rename in InstallNew() the name stays at the
		     * old history, so a failure leaves it in place.
		     */
		    if (UseNewHistory) {
			if (FileCopy)
			    CopyNew();
			if (OldFileName[0] && BackupFd < 0)
			    BackupOld();
			InstallNew();
		    }
		    DeadFd = -1;	/* the old history is replaced, or a backup */
		    if (ServerCmd("go") == 0)
			Fail(NewFileName, "Unable to resume diablo server");
		    DonePause = 5;
		}
		finished = 1;
	    } else {
		if (ServerCmd("flush") == 0)
		    Fail(NewFileName, "Unable to flush diablo server");
		if (ServerCmd("readonly") == 0)
		    Fail(NewFileName, "Unable to set readonly mode");
		if (ServerCmd("flush") == 0)
		    Fail(NewFileName, "Unable to flush diablo server");
		DonePause = 2;
		sleep(2);
	    }
#endif
	    continue;
	}

	gmt = time(NULL) / 60;

	for (i = 0; i < n; ++i) {
	    if (count++ > totalentries)
		totalentries = count;
	    if (ShowProgress && ((count % 32768) == 0)) {
		printf("%llu/%llu  (%d%%)   \r", count, totalentries,
				(int)((double)count * 100 / totalentries));
	    }

	    HistoryDecode(h, hbuf + i * rsize, HistoryVersion);
	    if (h->gmt == 0)		/* a gap, no record */
		continue;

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

	    if (DoRemember && DOpts.RememberSecs != 0 && H_EXPIRED(h->exp)) {
		int32 dgmt = gmt - h->gmt;	/* DELTA MINUTES */
		if (dgmt < -rememberMins || dgmt > rememberMins) {
		    ExpireDropCount++;
		    continue;
		} else {
		    ExpireKeepCount++;
		}
	    }

	    if ((r = HistoryAdd(NULL, h)) == 0)
		++okcount;
	    else if (r != RCTRYAGAIN)
		++failed;
	    else
		Fail(NewFileName, "HistoryAdd: write failed!");
	}
    }

    gettimeofday(&tend, NULL);

    if (DonePause == 3 && ServerCmd("go") == 0)		/* Got signal */
	Fail(NewFileName, "Unable to resume diablo server");
    if (ShowProgress && totalentries > 0)
	printf("%llu/%llu  (%d%%)   \n", count, totalentries,
				(int)((double)count * 100 / totalentries));
    if (!QuietOpt) {
	elapsed = (tend.tv_sec + tend.tv_usec / 1000000.0) -
				(tstart.tv_sec + tstart.tv_usec / 1000000.0);
	if (elapsed == 0)
	    elapsed = 1;
        printf("%.3f seconds\n", elapsed);
        printf("%llu entries processed (%.0f per second)\n",
					count, (double)count / elapsed);
        printf("%llu entries kept\n", okcount);
        printf("%llu entries failed\n", failed);
        printf("%llu expired entries kept\n", ExpireKeepCount);
        printf("%llu expired entries dropped\n", ExpireDropCount);
        printf("%llu dropped as beyond max age\n", MaxAgeCount);
    }
#ifdef USE_DEADMAGIC
    if (OldStaysDead)
	printf("Note: the old history stays marked dead (no -a): run dhisexpire -u %s or use -a\n", FileName);
#endif
}

/*
 * Copy the open file fd to the open file to and sync that one.
 * Returns 0, or -1 with errno.
 */
static int
copyToFd(int fd, int to)
{
    static char buf[65536];
    off_t off = 0;
    ssize_t n;

    while ((n = pread(fd, buf, sizeof(buf), off)) > 0) {
	if (WriteAll(to, buf, n) < 0)
	    return(-1);
	off += n;
    }
    return((n == 0) ? fsync(to) : -1);
}

/*
 * Copy the open file fd to path (created or replaced) and sync it.
 * Returns 0, or -1 with errno after removing path.
 */
static int
copyToFile(int fd, const char *path)
{
    int error;
    int to;

    if ((to = open(path, O_CREAT|O_TRUNC|O_WRONLY, 0644)) < 0)
	return(-1);
    if (copyToFd(fd, to) == 0) {
	if (close(to) == 0)
	    return(0);
	to = -1;
    }
    error = errno;
    if (to >= 0)
	close(to);
    unlink(path);
    errno = error;
    return(-1);
}

/* Sync the directory of path after a rename (best effort). */
static void
syncDir(const char *path)
{
    char dir[PATH_MAX];
    char *p;
    int dfd;

    snprintf(dir, sizeof(dir), "%s", path);
    if ((p = strrchr(dir, '/')) == NULL)
	snprintf(dir, sizeof(dir), ".");
    else if (p == dir)
	p[1] = 0;
    else
	*p = 0;
    if ((dfd = open(dir, O_RDONLY)) >= 0) {
	(void)fsync(dfd);
	close(dfd);
    }
}

/*
 * Remove our link to the history (LinkSt) at BackupTmp, if it is still there.
 * A run on a different history with the same backup name can be writing its own
 * backup at that name meanwhile: its file stays.  FileName can be the history
 * of another run by now, also since just before the link(), which then is one to
 * that history.  Returns NULL, or why the link may still be there.
 */
static const char *
removeLink(void)
{
    struct stat st;
    struct stat now;

    if (lstat(BackupTmp, &st) < 0)
	return((errno == ENOENT) ? NULL : strerror(errno));
    if ((!S_ISREG(st.st_mode) ||
	    (st.st_dev == LinkSt.st_dev && st.st_ino == LinkSt.st_ino) ||
	    (stat(FileName, &now) == 0 &&
		st.st_dev == now.st_dev && st.st_ino == now.st_ino)) &&
			remove(BackupTmp) < 0 && errno != ENOENT)
	return(strerror(errno));
    return(NULL);
}

/*
 * Called before the old history is marked dead: can the backup be made?  On
 * the filesystem of the history BackupOld() links it.  On another one (-m) it
 * is a copy, which takes minutes for a big history or a slow disk: only its
 * file is opened here, and CopyBackup() fills it when the new history is
 * in use.  A link is tried because the device numbers do not always tell
 * (a bind mount has the same one, and no link into it works).
 */
void
OpenBackup(void)
{
    char emsg[PATH_MAX + 256];
    const char *why = NULL;
    struct stat a;
    struct stat b;

    /*
     * A file at BackupTmp was left by a run that was killed, unless it is
     * locked.  When it is a link to our history no copy is made there, and it
     * must not be opened: the close would drop our locks on the history.
     */
    if (lstat(BackupTmp, &a) < 0) {
	if (errno != ENOENT)
	    why = strerror(errno);
    } else if (stat(FileName, &b) < 0) {
	why = strerror(errno);
    } else if (!S_ISREG(a.st_mode) ||
			(a.st_dev == b.st_dev && a.st_ino == b.st_ino)) {
	remove(BackupTmp);
    } else if ((BackupFd = open(BackupTmp, O_WRONLY)) >= 0) {
	if ((why = lockBackup()) == NULL)
	    remove(BackupTmp);
	close(BackupFd);
	BackupFd = -1;
    } else if (errno != ENOENT) {
	why = strerror(errno);
    }
    if (why == NULL && stat(FileName, &LinkSt) < 0)
	why = strerror(errno);
    if (why == NULL && link(FileName, BackupTmp) == 0) {
	if ((why = removeLink()) == NULL)
	    return;
    } else if (why == NULL) {
	if (errno == EXDEV && FileCopy)
	    BackupFd = open(BackupTmp, O_CREAT|O_EXCL|O_WRONLY, 0644);
	if (BackupFd < 0) {
	    why = strerror(errno);
	} else if ((why = lockBackup()) != NULL) {
	    close(BackupFd);
	    BackupFd = -1;	/* not ours to remove in Fail() */
	}
    }
    if (why != NULL) {
	snprintf(emsg, sizeof(emsg), "Unable to make the history backup %s: %s",
	    OldFileName, why);
	Fail(NewFileName, emsg);
    }
}

/*
 * Keep the old history as OldFileName: linked under a temporary name and
 * renamed over the previous backup, so that a failure keeps that one.  The
 * old file is never opened by name: closing such a descriptor would drop
 * all our locks on it, the dead marker too.  OpenBackup() has removed a file
 * that was left at BackupTmp; one that is there now is another run's.
 */
void
BackupOld(void)
{
    if (link(FileName, BackupTmp) == -1)
	Fail(NewFileName, "Unable to make the history backup");
    if (rename(BackupTmp, OldFileName) == -1) {
	removeLink();
	Fail(NewFileName, "Unable to rename history backup");
    }
    /*
     * When OldFileName was a link to this history already (a run that ended
     * after its backup was made), rename() has done nothing and left both.
     */
    removeLink();
}

/*
 * Copy the old history (open as fd) to the backup that OpenBackup() opened,
 * and give it its name when it is complete.  The new history is in use and
 * no process waits.  The old one has no name any more, stays marked dead and
 * gets no more records: an add or update that finds it dead goes to the new
 * one (only a dexpire can still set the expired flag of records it has just
 * read, before it notices; the records stay whole).  A failure costs only
 * this backup: an earlier one keeps its name.
 */
void
CopyBackup(int fd)
{
    const char *why = NULL;	/* the reason of a failure */
    const char *lost = NULL;	/* the reason why the file is not ours */
    char copyErr[256];		/* a later strerror() can use the same buffer */
    int hold;

    if (!QuietOpt) {
	printf("New history in use, copying the old one to %s\n", OldFileName);
	fflush(stdout);
    }
    rsignal(SIGINT, sigBackup);
    if (!HupIgnored)
	rsignal(SIGHUP, sigBackup);
    rsignal(SIGTERM, sigBackup);

    if (copyToFd(fd, BackupFd) < 0) {
	snprintf(copyErr, sizeof(copyErr), "%s", strerror(errno));
	why = copyErr;
    }
    if (!backupIsOurs()) {
	lost = (errno != 0) ? strerror(errno) :
			"the unfinished copy was removed or replaced";
    } else if (why == NULL) {
	/* complete: a signal must not say from here on that it is not */
	rsignal(SIGINT, SIG_IGN);
	rsignal(SIGHUP, SIG_IGN);
	rsignal(SIGTERM, SIG_IGN);
	/*
	 * A write error can also come with the close, so close the file before
	 * it gets its name.  That drops our lock: take it again through a
	 * second descriptor.  Another run can have been faster.
	 */
	if ((hold = open(BackupTmp, O_WRONLY)) < 0)
	    why = strerror(errno);
	if (close(BackupFd) < 0 && why == NULL) {
	    snprintf(copyErr, sizeof(copyErr), "%s", strerror(errno));
	    why = copyErr;
	}
	BackupFd = hold;
	/* no second strerror() after a failed open: it can have one buffer */
	lost = (hold < 0) ? why : lockBackup();
	if (why == NULL && lost == NULL) {
	    if (rename(BackupTmp, OldFileName) == 0)
		return;
	    why = strerror(errno);
	}
    }
    if (lost == NULL)
	unlink(BackupTmp);
    fprintf(stderr, "Unable to copy the old history to %s: %s\n", OldFileName,
	why ? why : lost);
    fprintf(stderr, "The new history is in use, there is no backup of the old one\n");
    exit(1);
}

/*
 * -m: the new history may be on another filesystem.  Put it next to the
 * old one first (it is renamed over it last), so that the name never
 * shows a partial or missing file.  A hard link does that without a copy
 * when both are on the same filesystem: a copy there would be a third
 * history-sized file, which on a RAM disk is memory.  Only a regular
 * file is linked: link() on a symbolic link may link the symbolic link
 * itself, and a relative one points elsewhere from the history's
 * directory; such a new history is copied, as before.
 */
void
CopyNew(void)
{
    struct stat st;
    int nfd;

    snprintf(InstallTmp, sizeof(InstallTmp), "%s.tmp", FileName);
    remove(InstallTmp);
    if (lstat(NewFileName, &st) == 0 && S_ISREG(st.st_mode) &&
					link(NewFileName, InstallTmp) == 0) {
	if (!QuietOpt)
	    printf("New history linked to %s\n", InstallTmp);
	return;
    }
    if (!QuietOpt)
	printf("New history copied to %s\n", InstallTmp);
    if ((nfd = open(NewFileName, O_RDONLY)) < 0)
	Fail(NewFileName, "Unable to open new history");
    if (copyToFile(nfd, InstallTmp) < 0) {
	close(nfd);
	InstallTmp[0] = 0;	/* removed */
	Fail(NewFileName, "Unable to copy new history");
    }
    close(nfd);
}

/*
 * Put the new history (or its -m copy) at FileName.
 *
 * Once the rename succeeds the old history must stay dead: only the dead
 * magic tells the processes that have it open to switch to the new one.
 * Alive again it would get their adds, and those would be lost.  So the
 * signals that mark it alive (sigDead()) are ignored from before the
 * rename on.  One that came earlier has ended the run with the old history
 * in place; after the rename the new one is installed, and the run goes on
 * to its normal end (only the copy of a backup can still be ended by them,
 * see CopyBackup()).  A rename that fails still marks the old history
 * alive, in Fail().
 */
void
InstallNew(void)
{
    rsignal(SIGINT, SIG_IGN);
    rsignal(SIGHUP, SIG_IGN);
    rsignal(SIGTERM, SIG_IGN);
    if (rename(FileCopy ? InstallTmp : NewFileName, FileName) == -1)
	Fail(NewFileName, "Unable to rename new history");
    DeadFd = -1;	/* replaced: not for Fail() to mark alive either */
    InstallTmp[0] = 0;
    if (FileCopy)
	remove(NewFileName);
    syncDir(FileName);
}

int
ServerCmd(char *cmd)
{
    FILE *fi;
    FILE *fo;
    char buf[256];
    int r = 0;

    /*
     * UNIX domain socket
     */

    {
	struct sockaddr_un soun;
	int ufd;
	const char *sockpath;

	memset(&soun, 0, sizeof(soun));

	if ((ufd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0) {
	    perror("udom-socket");
	    return(r);
	}
	soun.sun_family = AF_UNIX;
	sockpath = PatRunExpand(DiabloSocketPat);
	if (strlen(sockpath) >= sizeof(soun.sun_path)) {
	    fprintf(stderr, "socket path too long: %s\n", sockpath);
	    return(r);
	}
	snprintf(soun.sun_path, sizeof(soun.sun_path), "%s", sockpath);
	if (connect(ufd, (struct sockaddr *)&soun, offsetof(struct sockaddr_un, sun_path[strlen(soun.sun_path)+1])) < 0) {
	    perror("udom-connect");
	    return(r);
	}
	fo = fdopen(dup(ufd), "w");
	fi = fdopen(ufd, "r");
    }

    fprintf(fo, "%s\n", cmd);
    fprintf(fo, "quit\n");
    fflush(fo);
    while (fgets(buf, sizeof(buf), fi) != NULL) {
	if (VerboseOpt)
	    printf("%s", buf);
	if (strncmp(buf, "200", 3) == 0)
	    r = 1;
	if (strncmp(buf, "211 Flushing feeds", 18) == 0)
	    r = 1;
	if (strcmp(buf, ".\n") == 0)
	    break;
    }
    fclose(fo);
    fclose(fi);
    return(r);
}

void
Fail(char *fname, char *errmsg)
{
    printf("%s\n", errmsg);
    printf("History rebuild is not complete - keeping old history\n");
    if (DeadFd >= 0) {
	DoUnDead(DeadFd);
	DeadFd = -1;
    }
    HistoryClose();
    if (fname != NULL)
	remove(fname);
    if (InstallTmp[0])
	remove(InstallTmp);
    if (BackupFd >= 0)
	remove(BackupTmp);
    exit(1);
}

