
/*
 * LIB/HISTORY.C
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 * Generally speaking, the history mechanism can be pictured from the
 * point of view of a reader or from the point of view of a writer.  From
 * the point of view of a reader, A base table lookup begins a hash chain
 * of history records that runs backwards through the history file.  More
 * recent entries are encountered first, resulting in a certain degree of
 * locality of reference based on age.
 *
 * A writer must scan the chain to ensure that the message-id does not
 * already exist.  The new history record is appended to the history file
 * and inserted at the base of the hash chain.  The file append requires
 * an exclusive lock to ensure atomic operation (O_APPEND is often not atomic
 * on heavily loaded systems, the exclusive lock is required).
 *
 * In a heavily loaded system, the exclusive lock and append may become a
 * bottleneck.
 *
 * Size limits.  In a version 1 file the hash table and the next links hold
 * 32 bit byte offsets, so such a file is limited to 4GB.  Versions 2 and 3 hold 32 bit record numbers up to
 * 2^32 - 2 (0 is the dummy, all ones is reserved, D-204). Version 4 holds
 * 64 bit numbers and is limited by the file offset.
 */

#include "defs.h"
#include <stdint.h>

Prototype int HistoryOpen(const char *fileName, int fastMode);
Prototype int HistoryClose(void);
Prototype int HistorySync(void);
Prototype void HistoryCloseReplaced(void);
Prototype int HistoryShareLock(int fd, const char *fileName);
Prototype int HistoryUpdateLock(int fd, const char *fileName);
Prototype int HistoryLockUpdates(void);
Prototype void HistoryUnlockUpdates(void);
Prototype int HistoryReadAt(int fd, void *buf, size_t len, off_t offset);
Prototype ssize_t HistoryReadRecords(int fd, void *buf, size_t len, int rsize);
Prototype void HistoryDecode(History *h, const void *buf, int version);
Prototype HistIndex HistoryIndex(const void *buf, int version);
Prototype int HistoryLookup(const char *msgid, History *h);
Prototype int HistoryLookupByHash(hash_t hv, History *h);
Prototype HistIndex HistoryPosLookupByHash(hash_t hv, History *h);
Prototype int HistoryAdd(const char *msgid, History *h);
Prototype int HistoryStore(History *h, const History *old, int anyFlag);
Prototype int HistoryStoreExp(History *h, HistIndex index);
Prototype int HistoryExpire(const char *msgid, History *h, int unexp);
Prototype void PrintHistory(History *h);
Prototype int HistHeadMsgIdHash(const HistHead *hh);
Prototype int HistHeadMagicOK(const HistHead *hh);

Prototype uint32 NewHSize;

#define HBLKINCR	16
#define HBLKSIZE	256

HistHead	HHead;
HistHead	*HHeadMap = NULL;
static unsigned char *HAry;
#define SlotSize HistSlotSize(HHead.version)
#define RecSize HistRecSize(HHead.version)
#define TableSize ((size_t)HSize * SlotSize)
int		HFd = -1;
int		LoggedDHistCorrupt;
int		HFlags;
static int	UpdatesHeld;		/* HistoryLockUpdates() calls not given back */
uint32		HSize;
uint32		HMask;
off_t		HEntryOff;		/* Start of actual history records */
uint32		NewHSize = 0;
int		HBlkIncr = HBLKINCR;
int		HBlkGood;
char		HistoryFileName[PATH_MAX];
int		DoingReOpen = 0;
static int	ReOpenLockError = 0;	/* errno of a failed lock in a reopen */
static uint32	HMagic = HMAGIC;	/* magic of the open history while it is alive */
static void	reopenWait(void);

/*
 * Write an entire buffer at a fixed offset.  A successful short write is
 * not an error, and EINTR can occur before any bytes have been written.
 * pwrite() also leaves the descriptor's shared seek position unchanged.
 * On failure distinguish a partial write from no write at all. Even
 * a needless rollback can fail when the quota is exhausted.
 */
#define HIST_PARTIAL (-2)
static int
HistoryWriteAt(int fd, const void *buf, size_t len, off_t offset)
{
    const char *ptr = buf;

    while (len) {
        size_t chunk = (len > 1024 * 1024) ? 1024 * 1024 : len;
        ssize_t n = pwrite(fd, ptr, chunk, offset);

        if (n > 0) {
            ptr += n;
            offset += n;
            len -= (size_t)n;
        } else if (n < 0 && errno == EINTR) {
            continue;
        } else {
            if (n == 0)
                errno = EIO;
            return(ptr == buf ? -1 : HIST_PARTIAL);
        }
    }
    return(0);
}

/*
 * Read an entire buffer at a fixed offset, in pieces like HistoryWriteAt():
 * one read() on Linux gives at most 0x7ffff000 bytes, less than the hash
 * table of hsize 512m.
 */
int
HistoryReadAt(int fd, void *buf, size_t len, off_t offset)
{
    char *ptr = buf;

    while (len) {
	size_t chunk = (len > 1024 * 1024) ? 1024 * 1024 : len;
	ssize_t n = pread(fd, ptr, chunk, offset);

	if (n > 0) {
	    ptr += n;
	    offset += n;
	    len -= (size_t)n;
	} else if (n == 0 || errno != EINTR) {
	    if (n == 0)
		errno = EIO;
	    return(-1);
	}
    }
    return(0);
}

/*
 * read() for whole records of rsize bytes: 0 is the end of the file, -1 an
 * error.  One read() can end inside a record, before a page that cannot be
 * read or in a record that is being written: only the next one tells which.
 * A part at the end of the file stays unread, the next call begins with it.
 * After -1 the position can be inside a record: the caller must stop.  A
 * buffer for less than one record gives 0, like the end of the file.
 */
ssize_t
HistoryReadRecords(int fd, void *buf, size_t len, int rsize)
{
    size_t have = 0;
    int part;
    int split = 0;

    while (have < (size_t)rsize) {
	ssize_t n = read(fd, (char *)buf + have, len - have);

	if (n > 0) {
	    if (have != 0)
		split = 1;
	    have += n;
	} else if (n == 0)
	    break;
	else if (errno != EINTR)
	    return(-1);
    }
    if (split && have >= (size_t)rsize) {
	/* HistoryAdd may have rolled back or cleared the prefix while
	 * we read the rest. Fetch the first record again in place. */
	off_t end = lseek(fd, 0, SEEK_CUR);

	if (end < 0 || HistoryReadAt(fd, buf, rsize, end - (off_t)have) < 0)
	    return(-1);
    }
    part = have % rsize;
    if (part != 0 && lseek(fd, -(off_t)part, SEEK_CUR) < 0)
	return(-1);
    return(have - part);
}

/* An incomplete history write cannot safely be treated as success. */
static void
HistoryFatalIO(const char *operation)
{
    int error = errno;

    logit(LOG_ERR, "dhistory %s failed for %s: %s",
        operation, HistoryFileName, strerror(error));
    fprintf(stderr, "dhistory %s failed for %s: %s\n",
        operation, HistoryFileName, strerror(error));
    exit(1);
}

/*
 * Take the shared lock on bytes 0-3 that every history opener holds
 * while it has the file open, waiting for a fast-mode writer to finish.
 */
int
HistoryShareLock(int fd, const char *fileName)
{
    if (hflock(fd, 0, XLOCK_SH|XLOCK_NB) == 0)
	return(0);
    if (errno != EAGAIN && errno != EACCES)
	return(-1);
    logit(LOG_NOTICE, "%s is in use by a fast-mode writer, waiting", fileName);
    fprintf(stderr, "%s is in use by a fast-mode writer, waiting\n", fileName);
    return(hflock(fd, 0, XLOCK_SH));
}

/* Does a dhisexpire hold the lock it keeps while the history is dead? */
static int
deadMarkerHeld(int fd)
{
    struct flock fl = { 0 };

    fl.l_type = F_WRLCK;
    fl.l_whence = SEEK_SET;
    fl.l_start = HDEADLOCK;
    fl.l_len = 4;
    if (fcntl(fd, F_GETLK, &fl) < 0)
	return(1);	/* cannot tell: wait as before */
    return(fl.l_type != F_UNLCK);
}

/* Is the history open as fd still marked dead? */
static int
stillDead(int fd)
{
    uint32 magic;

    return(pread(fd, &magic, sizeof(magic), 0) != sizeof(magic) ||
	magic == HDEADMAGIC);
}

/* Is another file at fileName now (or none)?  Then a new one came. */
static int
fileReplaced(int fd, const char *fileName)
{
    struct stat a;
    struct stat b;

    if (fstat(fd, &a) < 0 || stat(fileName, &b) < 0)
	return(1);
    return(a.st_dev != b.st_dev || a.st_ino != b.st_ino);
}

/* A failed lock in HistoryOpen: -2 in a reopen (it is retried), else exit. */
static int
openLockFailed(int fd, const char *fileName)
{
    int error = errno;

    close(fd);
    if (DoingReOpen) {
	ReOpenLockError = error;
	return(-2);
    }
    logit(LOG_ERR, "lock %s failed (%s)", fileName, strerror(error));
    fprintf(stderr, "lock %s failed (%s)\n", fileName, strerror(error));
    exit(1);
}

int
HistoryOpen(const char *fileName, int hflags)
{
    int fd;
    struct stat st;
    int openflags;
    int openLock = 0;	/* our lock on bytes 0-3: XLOCK_SH or XLOCK_EX */

    ReOpenLockError = 0;

    if (fileName == NULL)
	fileName = strdup(PatDbExpand(DHistoryPat));

    /* a reopen passes HistoryFileName itself: copying onto it empties it */
    if (fileName != HistoryFileName)
	snprintf(HistoryFileName, sizeof(HistoryFileName), "%s", fileName);

    HFlags = hflags;

    if (NewHSize == 0)
	NewHSize = DOpts.HashSize;	/* which may also be 0 */

    /*
     * open the history file
     */

    if (HFlags & HGF_READONLY)
	openflags = O_RDONLY;
    else
	openflags = O_RDWR|O_CREAT;

    if (HFlags & HGF_EXCHECK && stat(fileName, &st) == 0) {
	/*
	 * Only dhisexpire asks for this check, for its new history.  That can
	 * be named as the history itself, which must not be removed.
	 */
	fprintf(stderr, "%s already exists - exiting.  dhisexpire writes the new "
	    "history to this file; an earlier run can have left it.  Remove it "
	    "only if it is not the history being expired, no other dhisexpire is "
	    "running and no other program writes this file.  Then run dhisexpire "
	    "again.\n", fileName);
	exit(1);
    }
    fd = open(fileName, openflags, 0644);

    if (fd < 0) {
	if (DoingReOpen)
	    return(-2);
	logit(LOG_ERR, "open %s failed (%s)", fileName, 
							strerror(errno));
	fprintf(stderr, "open %s failed (%s)", fileName,
							strerror(errno));
	exit(1);
    }

    /*
     * Not for the programs we start: a log program (path_incominglog |prog)
     * would keep a replaced history open as long as it runs.
     */
    (void)fcntl(fd, F_SETFD, FD_CLOEXEC);

    if (fstat(fd, &st) < 0) {
	logit(LOG_ERR, "fstat %s failed", fileName);
	exit(1);
    }

    /*
     * Every opener holds a lock on bytes 0-3 while it has the history
     * open: fast mode an exclusive one (it caches the hash table, so it
     * needs the file to itself), the others a shared one.
     */
    if ((HFlags & (HGF_FAST|HGF_READONLY)) == HGF_FAST) {
	if (hflock(fd, 0, XLOCK_EX|XLOCK_NB) < 0) {
	    if (errno != EAGAIN && errno != EACCES)
		return(openLockFailed(fd, fileName));
	    logit(LOG_ERR, "%s is in use by another process: fast mode needs it to itself",
		fileName);
	    fprintf(stderr, "%s is in use by another process: fast mode needs it to itself\n",
		fileName);
	    exit(1);
	}
	openLock = XLOCK_EX;
    }

    /*
     * initial history file creation, if necessary
     */

    bzero(&HHead, sizeof(HHead));

    if (st.st_size == 0 || 
	read(fd, &HHead, sizeof(HHead)) != sizeof(HHead) ||
	!HMAGIC_OK(HHead.hmagic)
    ) {
	/*
	 * Is this history an old one and we need to wait for a new one?
	 * dhisexpire marks it dead while it copies the last records; a
	 * first open waits for the new file by name, as a reopen does.
	 * Without a dhisexpire at work (it holds HDEADLOCK) and with the
	 * file still at its name, no new one is coming: fail at once.
	 */
	if (HHead.hmagic == HDEADMAGIC && (HFlags & HGF_FAST) == 0) {
	    int replacing = deadMarkerHeld(fd) || fileReplaced(fd, fileName);

	    /*
	     * dhisexpire drops the marker only after the history is valid
	     * again (a failure) or another file is at the name, but it can
	     * be between those steps: look once more before giving up.
	     */
	    if (!replacing) {
		if (stillDead(fd))
		    usleep(100000);
		replacing = !stillDead(fd) || deadMarkerHeld(fd) ||
		    fileReplaced(fd, fileName);
	    }
	    close(fd);
	    if (!replacing) {
		logit(LOG_ERR, "%s is marked dead and no dhisexpire is running: run dhisexpire -u",
		    fileName);
		fprintf(stderr, "%s is marked dead and no dhisexpire is running: run dhisexpire -u\n",
		    fileName);
		if (DoingReOpen)
		    return(-3);
		exit(1);
	    }
	    if (DoingReOpen)
		return(-2);
	    logit(LOG_NOTICE, "%s is marked dead, waiting for the new history (dhisexpire -u revives it)",
		fileName);
	    fprintf(stderr, "%s is marked dead, waiting for the new history (dhisexpire -u revives it)\n",
		fileName);
	    reopenWait();
	    return(0);
	}

	/*
	 * lock after finding the history file to be invalid and recheck.
	 * A read-only descriptor can only take a shared lock (an exclusive
	 * one fails at once with EBADF); it still waits for a creator.
	 * So does a writer that cannot get the exclusive lock at once: the
	 * creator keeps a shared lock while it has the file open, and an
	 * exclusive wait would last until it closes.
	 */

	while (openLock == 0) {
	    HistHead hh;

	    if ((HFlags & HGF_READONLY) == 0 &&
		hflock(fd, 0, XLOCK_EX|XLOCK_NB) == 0) {
		openLock = XLOCK_EX;
		break;
	    }
	    if ((HFlags & HGF_READONLY) == 0 &&
		errno != EAGAIN && errno != EACCES)
		return(openLockFailed(fd, fileName));
	    if (hflock(fd, 0, XLOCK_SH) < 0)
		return(openLockFailed(fd, fileName));
	    /*
	     * No creator is at work while we hold the shared lock: a file
	     * with data but no valid magic is not going to change (it fails
	     * below), and only an empty one is worth another try.
	     */
	    if ((HFlags & HGF_READONLY) ||
		(pread(fd, &hh, sizeof(hh), 0) == sizeof(hh) &&
		HMAGIC_OK(hh.hmagic)) ||
		fstat(fd, &st) < 0 || st.st_size > 0) {
		openLock = XLOCK_SH;
		break;
	    }
	    /* still not created: try for the creation lock again */
	    if (hflock(fd, 0, XLOCK_UN) < 0)
		return(openLockFailed(fd, fileName));
	    usleep(10000);
	}

	fstat(fd, &st);
	lseek(fd, 0L, 0);

	if (st.st_size == 0 || 
	    read(fd, &HHead, sizeof(HHead)) != sizeof(HHead) ||
	    !HMAGIC_OK(HHead.hmagic)
	) {
	    off_t n, b;
	    char *z = calloc(8192, 1);

	    if (z == NULL)
		HistoryFatalIO("allocation of initialization buffer");

	    /*
	     * check for old version of history file
	     */

	    if (st.st_size) {
		logit(LOG_ERR, "Incompatible history file version or corrupted history file\n");
		fprintf(stderr, "%s: incompatible history file version or corrupted history file\n",
		    fileName);
		exit(1);
	    }

	    if (HFlags & HGF_READONLY) {
		logit(LOG_ERR, "Unable to create %s - read-only mode\n",
							fileName);
		fprintf(stderr, "Unable to create %s - read-only mode\n",
							fileName);
		exit(1);
	    }

	    /*
	     * create new history file
	     */

	    logit(LOG_INFO, "Creating history file");

	    if (ftruncate(fd, 0) < 0)
		HistoryFatalIO("initial truncate");
	    bzero(&HHead, sizeof(HHead));

	    HHead.hashSize = NewHSize;
	    HHead.version  = DOpts.History64 ? 4 :
				(DOpts.MsgIdHashMethod == MSGIDHASH_HASH ? HVERSION_HASH : 3);
	    HHead.msgidHash = DOpts.MsgIdHashMethod;
	    if ((HistIndex)HHead.hashSize * SlotSize > SIZE_MAX) {
		fprintf(stderr, "History hash table too large for this machine\n");
		exit(1);
	    }
	    HHead.henSize  = RecSize;
	    HHead.headSize = sizeof(HHead);

	    if (HistoryWriteAt(fd, &HHead, sizeof(HHead), 0) < 0)
		HistoryFatalIO("initial header write");

	    /*
	     * write out the hash table
	     */

	    n = 0;
	    b = (off_t)HHead.hashSize * SlotSize;
	    while (n < b) {
		uint32 r = (b - n > 8192) ? 8192 : b - n;

		if (HistoryWriteAt(fd, z, r, sizeof(HHead) + (off_t)n) < 0)
		    HistoryFatalIO("initial hash table write");
		n += r;
	    }
	    /*
	     * Write out a dummy history entry so we don't use zero offset
	     */
	    if (HHead.version > 1) {
		History h = { 0 };
		if (HistoryWriteAt(fd, &h, RecSize,
		    sizeof(HHead) + (off_t)b) < 0)
		    HistoryFatalIO("dummy record write");
	    }

	    /* Commit the initialized contents before making the magic valid. */
	    if (fsync(fd) < 0)
		HistoryFatalIO("initial sync");

	    /* Mark the database valid only after its contents are complete. */
	    HHead.hmagic = HLIVEMAGIC(&HHead);
	    if (HistoryWriteAt(fd, &HHead, sizeof(HHead), 0) < 0)
		HistoryFatalIO("final header write");
	    if (fsync(fd) < 0)
		HistoryFatalIO("final header sync");

	    free(z);
	    logit(LOG_INFO, "History file creation complete");
	}

	/*
	 * Fast mode keeps its exclusive lock for the whole run; other
	 * openers turn the creation lock into their shared one, so that
	 * no fast-mode writer gets in between.
	 */
	if ((HFlags & HGF_FAST) == 0 && openLock == XLOCK_EX) {
	    if (hflock(fd, 0, XLOCK_SH) < 0)
		return(openLockFailed(fd, fileName));
	    openLock = XLOCK_SH;
	}
    }

    if (openLock == 0) {
	if (HistoryShareLock(fd, fileName) < 0)
	    return(openLockFailed(fd, fileName));
	openLock = XLOCK_SH;
    }

    if (HHead.version < 1) {
	logit(LOG_ERR, "DHistory version %d, expected %d, use the biweekly adm script to regenerate the history file",
	    HHead.version,
	    HVERSION
	);
	fprintf(stderr, "DHistory version %d, expected %d, use the biweekly adm script to regenerate the history file\n",
	    HHead.version,
	    HVERSION
	);
	exit(1);
    }
    if (HHead.version > HVERSION) {
	logit(LOG_ERR, "DHistory version %d, expected %d, YOU ARE RUNNING AN OLD DIABLO ON A NEW HISTORY FILE!",
	    HHead.version,
	    HVERSION
	);
	exit(1);
    }
    /*
     * Each version is walked at its own fixed stride, so an
     * entry size that does not match this build (a different ABI, or a
     * damaged header) must not be read at the wrong stride.  The hash table
     * is mapped at HHead.headSize, which the format lets grow: only a header
     * smaller than this build's is refused.  Version 1 has no such fields.
     */
    if (HHead.version > 1 &&
	(HHead.henSize != RecSize || HHead.headSize < sizeof(HHead))) {
	logit(LOG_ERR, "DHistory entry size %d or header size %d does not match this build (%d, %d); use the biweekly adm script to regenerate the history file",
	    (int)HHead.henSize, (int)HHead.headSize,
	    (int)RecSize, (int)sizeof(HHead));
	fprintf(stderr, "DHistory entry size %d or header size %d does not match this build (%d, %d); use the biweekly adm script to regenerate the history file\n",
	    (int)HHead.henSize, (int)HHead.headSize,
	    (int)RecSize, (int)sizeof(HHead));
	exit(1);
    }
    /*
     * The entries hold the hashes of one msgidhash method.  With the other
     * one every lookup would miss (and the old collisions would come back
     * through the gaps), so the history is refused: rebuild it, or set
     * msgidhash back.  HGF_FILEHASH (dhisctl, didump: tools for one named
     * file) takes the file's method instead.
     */
    if (HFlags & HGF_FILEHASH)
	DOpts.MsgIdHashMethod = HistHeadMsgIdHash(&HHead);
    if (HistHeadMsgIdHash(&HHead) != DOpts.MsgIdHashMethod) {
	logit(LOG_ERR, "DHistory is hashed with msgidhash %s, diablo.config has msgidhash %s: rebuild the history (and the reader overview) or set msgidhash %s",
	    MsgIdHashName(HistHeadMsgIdHash(&HHead)),
	    MsgIdHashName(DOpts.MsgIdHashMethod),
	    MsgIdHashName(HistHeadMsgIdHash(&HHead)));
	fprintf(stderr, "DHistory is hashed with msgidhash %s, diablo.config has msgidhash %s: rebuild the history (and the reader overview) or set msgidhash %s\n",
	    MsgIdHashName(HistHeadMsgIdHash(&HHead)),
	    MsgIdHashName(DOpts.MsgIdHashMethod),
	    MsgIdHashName(HistHeadMsgIdHash(&HHead)));
	exit(1);
    }
    /*
     * The magic goes with the version (HMAGIC3 for version 3); the hot
     * paths compare the mapped header with HMagic to see a dead history.
     */
    HMagic = HLIVEMAGIC(&HHead);
    if (HMAGIC_OK(HHead.hmagic) && !HistHeadMagicOK(&HHead)) {
	logit(LOG_ERR, "DHistory magic 0x%x does not match its version %d: damaged header",
	    (unsigned)HHead.hmagic, HHead.version);
	fprintf(stderr, "DHistory magic 0x%x does not match its version %d: damaged header\n",
	    (unsigned)HHead.hmagic, HHead.version);
	exit(1);
    }
    if (HHead.hmagic != HMagic) {
	logit(LOG_NOTICE, "DHistory magic mismatch");
	fprintf(stderr, "DHistory magic mismatch\n");
    }

    /*
     * Map the history header so that we can check it quickly
     */

    HHeadMap = xmap(NULL, HHead.headSize, PROT_READ, MAP_SHARED, fd, 0);
    if (HHeadMap == 0) {
	if (fd >= 0)
	    close(fd);
	logit(LOG_CRIT, "dhistory header mmap error: %s", strerror(errno));
	exit(1);
    }

    /*
     * Map history file
     */

    HSize = HHead.hashSize;
    if (HSize == 0 || (HSize & (HSize - 1)) != 0 ||
	fstat(fd, &st) != 0 || st.st_size < HHead.headSize ||
	(HistIndex)HSize * SlotSize > SIZE_MAX ||
	(off_t)HSize * SlotSize > st.st_size - HHead.headSize
    ) {
	logit(LOG_CRIT, "Invalid history hash size %u", (unsigned)HSize);
	exit(1);
    }
    HMask = HSize - 1;

    /*
     * In FAST mode we hold the history file locked (above) in order to
     * cache the hash table array at the beginning, which in turn
     * allows us to essentially append new entries to the end of
     * the file without having to seek back and forth updating
     * the hash table.
     *
     * When we aren't in FAST mode, we memory-map the hash table
     * portion of the history file.
     */

    if ((HFlags & (HGF_FAST|HGF_READONLY)) == (HGF_FAST|HGF_READONLY))
	fprintf(stderr, "Ignoring fast mode for readonly history open\n");

    if (HFlags & HGF_FAST) {
	HAry = calloc(HSize, SlotSize);
	if (HAry == NULL) {
	    perror("calloc");
	    exit(1);
	}
	if (HistoryReadAt(fd, HAry, TableSize, HHead.headSize) < 0) {
	    perror("read");
	    exit(1);
	}
    } else {
	int mapflags = PROT_READ;

	if ((HFlags & HGF_READONLY) == 0)
	    mapflags |= PROT_WRITE;
	HAry = xmap(NULL, TableSize, mapflags, MAP_SHARED, fd, HHead.headSize);
	if (HFlags & HGF_MLOCK)
	    mlock(HAry, TableSize);
    }

    if (HAry == NULL || HAry == (void *)-1) {
	if (fd >= 0)
	    close(fd);
	logit(LOG_CRIT, "dhistory mmap error: %s", strerror(errno));
	exit(1);
    }
    HFd = fd;
    HEntryOff = HHead.headSize + (off_t)TableSize;
    return(0);
}

/*
 * On close, we have to commit the hash table if we were in
 * FAST mode, otherwise we need only unmap the file before
 * closing it.  RCTRYAGAIN: the table is not committed, and errno
 * says why.
 */

int
HistoryClose(void)
{
    int r = RCOK;

    if (HFd >= 0 && !(HFlags & HGF_READONLY)) {
	if (HFlags & HGF_FAST) {
	    /* synced too: the file is often renamed into place next */
	    if (HistoryWriteAt(HFd, HAry,
		TableSize, HHead.headSize) < 0 ||
		fsync(HFd) < 0) {
		int error = errno;

		logit(LOG_ERR, "dhistory fast-mode index write failed: %s",
		    strerror(error));
		errno = error;
		r = RCTRYAGAIN;
	    } else {
		free(HAry);
		HAry = NULL;
	    }
	} else {
	    if (HAry && HAry != (void *)-1) {
		if (HFlags & HGF_MLOCK)
		    munlock(HAry, TableSize);
		xunmap((void *)HAry, TableSize);
		HAry = NULL;
	    }
	}
    }
    if (r == RCOK) {
	if (HAry && HAry != (void *)-1) {
	    if (HFlags & HGF_MLOCK)
		munlock(HAry, TableSize);
	    xunmap((void *)HAry, TableSize);
	    HAry = NULL;
	}
	if (HHeadMap != NULL) {
	    xunmap((void *)HHeadMap, HHead.headSize);
	    HHeadMap = NULL;
	}
	if (HFd >= 0) {
	    hflock(HFd, 0, XLOCK_UN);
	    close(HFd);
	}
	HFd = -1;
	UpdatesHeld = 0;	/* the lock went with the file */
    }
    return(r);
}

/*
 * Sync the records added in FAST mode so far, so that little is left for the
 * sync in HistoryClose().  -1 with errno: do not use the file.
 */
int
HistorySync(void)
{
    return(fsync(HFd));
}

void
historyReOpen(void)
{
    DoingReOpen = 1;
    HistoryClose();
    reopenWait();
}

/*
 * HistoryCloseReplaced() - close the open history if dhisexpire has marked
 * it dead and another file is at its name.  For a process that can
 * go a long time without a lookup or an update, which are what notices a dead
 * history otherwise: until then it keeps the old file open, and a removed
 * file's space is not freed.
 *
 * Nothing is opened here: the next lookup or update opens the file at the
 * name, as it does when it finds the history dead, and only that waits for a
 * dhisexpire at work.  A dead history that is still at its name stays open
 * (dhisexpire is copying the last records, or ran without -a): it can be
 * marked alive again.  So does one whose name cannot be looked at now, or
 * is relative: storing or reading an article changes the directory
 * (cdopen()), so the name may lead to nothing or to another file.
 */
void
HistoryCloseReplaced(void)
{
    struct stat a;
    struct stat b;

    if (HFd < 0 || HHeadMap == NULL || (HFlags & HGF_FAST) != 0 ||
	HHeadMap->hmagic == HMagic || HistoryFileName[0] != '/')
	return;
    if (fstat(HFd, &a) == 0 && stat(HistoryFileName, &b) == 0 &&
	(a.st_dev != b.st_dev || a.st_ino != b.st_ino))
	HistoryClose();
}

/* Open HistoryFileName again, waiting up to 6 minutes for a new file. */
static void
reopenWait(void)
{
    int count = 0;
    int r;

    DoingReOpen = 1;
    while ((r = HistoryOpen(HistoryFileName, HFlags)) == -2 && count++ < 360)
	sleep(1);
    if (r == -3)	/* dead and no dhisexpire: HistoryOpen said so */
	exit(1);
    if (count++ >= 360) {
	if (ReOpenLockError) {
	    fprintf(stderr, "Unable to reopen history file: lock failed (%s)\n",
		strerror(ReOpenLockError));
	    logit(LOG_ERR, "Unable to reopen history file: lock failed (%s)",
		strerror(ReOpenLockError));
	} else {
	    fprintf(stderr, "Unable to reopen history file due to old magic\n");
	    logit(LOG_ERR, "Unable to reopen history file due to old magic");
	}
	exit(1);
    }
    DoingReOpen = 0;
}

void
PrintHistory(History *h)
{
    printf(" [hv=%08x.%08x gm=%d ex=%d off=%d len=%d F=%s]\n",
		h->hv.h1,
		h->hv.h2,
		(int)h->gmt,
		(int)h->exp,
		(int)h->boffset,
		(int)h->bsize,
		((h->exp & EXPF_HEADONLY) ? "H" : "")
    );
}

/* The old link is the first four bytes in native order, even on big
 * endian hosts. The following 24 bytes are identical in both layouts. */
HistIndex
HistoryIndex(const void *buf, int version)
{
    HistIndex wide;
    uint32 narrow;

    if (version == 4) {
	memcpy(&wide, buf, sizeof(wide));
	return(wide);
    }
    memcpy(&narrow, buf, sizeof(narrow));
    return(narrow);
}

void
HistoryDecode(History *h, const void *buf, int version)
{
    h->next = HistoryIndex(buf, version);
    memcpy((char *)h + sizeof(h->next), (const char *)buf + HistSlotSize(version), 24);
}

static int
writeRecord(const History *h, off_t off)
{
    unsigned char buf[28];
    uint32 next = h->next;

    if (HHead.version == 4)
	return(HistoryWriteAt(HFd, h, sizeof(*h), off));
    memcpy(buf, &next, sizeof(next));
    memcpy(buf + sizeof(next), (const char *)h + sizeof(h->next), 24);
    return(HistoryWriteAt(HFd, buf, sizeof(buf), off));
}

static off_t recordOffset(HistIndex index);

static int
readRecord(History *h, HistIndex index)
{
    unsigned char buf[sizeof(History)];
    off_t off = recordOffset(index);

    if (off < 0 || HistoryReadAt(HFd, buf, RecSize, off) < 0)
	return(-1);
    HistoryDecode(h, buf, HHead.version);
    return(0);
}

/* inChain() - whether h is a record of the chain of slot hi, also a
 * cancelled one: an older dcancel set its time to 0. */
static int
inChain(const History *h, HistIndex hi)
{
    return((h->hv.h1 != 0 || h->hv.h2 != 0) &&
	((h->hv.h1 ^ h->hv.h2) & HMask) == hi);
}

#define HIST_LOCK_TRIES	5	/* tries for a chain lock that fails with ENOLCK */

/* A lock error is not an empty slot. */
static HistIndex
lockedSlot(off_t pos, const unsigned char *slot)
{
    HistIndex index;
    int tries = 0;

    while (hflock(HFd, pos, XLOCK_SH) < 0) {
	if (errno != ENOLCK || ++tries == HIST_LOCK_TRIES)
	    HistoryFatalIO("hash chain read lock");
	usleep(100000);
    }
    index = HistoryIndex(slot, 4);
    if (hflock(HFd, pos, XLOCK_UN) < 0)
	HistoryFatalIO("hash chain read unlock");
    return(index);
}

static HistIndex
findRecord(hash_t hv, History *h, int locked)
{
    uint32 hi = (hv.h1 ^ hv.h2) & HMask;
    off_t pos = HHead.headSize + (off_t)hi * SlotSize;
    const unsigned char *slot = HAry + (size_t)hi * SlotSize;
    HistIndex index;
    int retry = 0;

    if (HHead.version != 4)
	index = *(const uint32 *)slot;		/* one load: no lock */
    else if (locked || (HFlags & HGF_FAST))
	index = HistoryIndex(slot, 4);
#if defined(__GCC_ATOMIC_LLONG_LOCK_FREE) && __GCC_ATOMIC_LLONG_LOCK_FREE == 2
    else if ((uintptr_t)slot % 8 == 0) {
	index = __atomic_load_n((const HistIndex *)slot, __ATOMIC_ACQUIRE);
	retry = 1;
    }
#endif
    else
	index = lockedSlot(pos, slot);

    while (index) {
	int bad = readRecord(h, index) < 0;

	/* Only the head can be half of each of two slot values. */
	if (retry && (bad || !inChain(h, hi))) {
	    index = lockedSlot(pos, slot);
	    retry = 0;
	    continue;
	}
	retry = 0;
	if (bad) {
	    if ((LoggedDHistCorrupt & 1) == 0 || DebugOpt) {
		LoggedDHistCorrupt |= 1;
		logit(LOG_ERR, "dhistory file corrupted on lookup @ %llu chain %u", index, hi);
		sleep(1);
	    }
	    break;
	}
	if (h->hv.h1 == hv.h1 && h->hv.h2 == hv.h2)
	    return(index);
	/* Links always point back, also in a chain of many thousands. */
	if (h->next >= index) {
	    if ((LoggedDHistCorrupt & 4) == 0 || DebugOpt) {
		LoggedDHistCorrupt |= 4;
		logit(LOG_ERR, "dhistory file chain loop @ %llu->%llu chain %u",
		    index, h->next, hi);
	    }
	    break;
	}
	index = h->next;
    }
    return((HistIndex)-1);
}

int
HistoryLookup(const char *msgid, History *nh)
{
    History h;

    if (HHeadMap == NULL || HHeadMap->hmagic != HMagic)
	historyReOpen();
    if (findRecord(msgidhash(msgid), &h, 0) == (HistIndex)-1)
	return(-1);
    if (nh != NULL)
	*nh = h;
    return(0);
}

int
HistoryLookupByHash(hash_t hv, History *h)
{
    return(HistoryPosLookupByHash(hv, h) == (HistIndex)-1 ? -1 : 0);
}

HistIndex
HistoryPosLookupByHash(hash_t hv, History *h)
{
    if (HHeadMap == NULL || HHeadMap->hmagic != HMagic)
	historyReOpen();
    return(findRecord(hv, h, 0));
}

/*
 * After an update under the chain lock: was the history marked dead in
 * the meantime?  dhisexpire copied the record long before, so the update
 * must be done again in the new history.  Fast mode has its own file.
 */
static int
updateLost(void)
{
    return((HFlags & HGF_FAST) == 0 && HHeadMap->hmagic != HMagic);
}

/* File offset of the record at index. */
static off_t
recordOffset(HistIndex index)
{
    if (HHead.version > 1) {
	if (index > (HistIndex)(INT64_MAX - HEntryOff) / RecSize)
	    return(-1);
	return(HEntryOff + (off_t)index * RecSize);
    }
    return((off_t)index);
}

/*
 * Keep the legacy all-ones sentinel reserved even on a wide build.
 */
static int
historyFull(off_t writePos)
{
    off_t n;

    if (HHead.version > 1)
	n = (writePos - (off_t)HEntryOff) / (off_t)RecSize;
    else
	n = writePos;
    return(HHead.version < 4 && n >= 0xFFFFFFFFLL);
}

static void
unlockChain(off_t chainlock)
{
    if (chainlock > 0 && hflock(HFd, chainlock, XLOCK_UN) < 0)
	HistoryFatalIO("hash chain unlock");
}

/*
 * Lock the hash chain of hv for an add or a record update.  Returns the
 * lock offset, 0 in fast mode (no lock, it has the file to itself), or
 * -1.  dhisexpire marks the history dead and then waits for every chain
 * lock before it copies the last records: a history found dead under the
 * lock is reopened, so no write goes to the old file after that copy.
 */
static off_t
lockChain(hash_t hv)
{
    int tries = 0;

    for (;;) {
	off_t chainlock;

	if (HHeadMap == NULL || HHeadMap->hmagic != HMagic)
	    historyReOpen();
	if (HFlags & HGF_FAST)
	    return(0);
	chainlock = HHead.headSize +
	    (off_t)((hv.h1 ^ hv.h2) & HMask) * SlotSize;
	while (hflock(HFd, chainlock, XLOCK_EX) < 0) {
	    int error = errno;

	    /* ENOLCK can pass (as in KPDBLockRec); other errors do not */
	    if (error == ENOLCK && ++tries < HIST_LOCK_TRIES) {
		usleep(100000);
		continue;
	    }
	    logit(LOG_ERR, "Unable to lock dhistory chain: %s",
		strerror(error));
	    errno = error;
	    return(-1);
	}
	if (HHeadMap->hmagic == HMagic)
	    return(chainlock);
	unlockChain(chainlock);
    }
}

/*
 * dhisexpire holds HUPDLOCK exclusive while it copies the history fd.  Who
 * changes a record in place has it shared: else a change of a record that
 * is copied already would be lost (D-269).  Adds and lookups do not take it.
 */
int
HistoryUpdateLock(int fd, const char *fileName)
{
    if (hflock(fd, HUPDLOCK, XLOCK_SH|XLOCK_NB) == 0)
	return(0);
    if (errno != EAGAIN && errno != EACCES)
	return(-1);
    logit(LOG_NOTICE, "dhisexpire copies %s, waiting to change it", fileName);
    fprintf(stderr, "dhisexpire copies %s, waiting to change it\n", fileName);
    return(hflock(fd, HUPDLOCK, XLOCK_SH));
}

/*
 * HistoryLockUpdates() - keep dhisexpire from copying the open history until
 * HistoryUnlockUpdates(); waits for one at work, then the history at the name
 * is open.  Before any chain lock.  The functions below that change a record
 * do this themselves; a caller holds it over several changes that belong
 * together.  Returns 0, or -1 when the lock failed (errno).
 */
int
HistoryLockUpdates(void)
{
    int tries = 0;

    for (;;) {
	if (HHeadMap == NULL || HHeadMap->hmagic != HMagic)
	    historyReOpen();
	if (UpdatesHeld > 0 || (HFlags & HGF_FAST) != 0) {
	    ++UpdatesHeld;
	    return(0);
	}
	while (HistoryUpdateLock(HFd, HistoryFileName) < 0) {
	    int error = errno;

	    if (error == ENOLCK && ++tries < HIST_LOCK_TRIES) {
		usleep(100000);
		continue;
	    }
	    logit(LOG_ERR, "Unable to lock dhistory for updates: %s",
		strerror(error));
	    errno = error;
	    return(-1);
	}
	if (HHeadMap->hmagic == HMagic) {
	    UpdatesHeld = 1;
	    return(0);
	}
	hflock(HFd, HUPDLOCK, XLOCK_UN);	/* replaced while we waited */
    }
}

void
HistoryUnlockUpdates(void)
{
    if (UpdatesHeld > 0 && --UpdatesHeld == 0 && (HFlags & HGF_FAST) == 0)
	hflock(HFd, HUPDLOCK, XLOCK_UN);
}

/* lockChain() and unlockChain() for the change of a record in place. */
static off_t
lockUpdate(hash_t hv)
{
    off_t chainlock;

    if (HistoryLockUpdates() < 0)
	return(-1);
    if ((chainlock = lockChain(hv)) < 0) {
	int error = errno;

	HistoryUnlockUpdates();
	errno = error;
    }
    return(chainlock);
}

static void
unlockUpdate(off_t chainlock)
{
    unlockChain(chainlock);
    HistoryUnlockUpdates();
}

/*
 * This is a new and simplifed HistoryAdd that locks an append lock
 * (pos 4) and just appends the single history record and unlocks.
 * It then updates the hash chain (already locked) by adding the
 * new history entry at the beginning as usual.
 *
 * With RCTRYAGAIN the entry was not added, and errno says why.
 */
int
HistoryAdd(const char *msgid, History *h)
{
    HistIndex hi;
    HistIndex pindex;
    HistIndex index;
    unsigned char *slot;
    off_t chainlock;
    int r = RCOK;
    int error = 0;	/* errno of an RCTRYAGAIN */

    /*
     * This should not happen, but if it does, log it and pretend we did it
     */
    if (h->gmt == 0) {
	logit(LOG_ERR, "Not adding history entry with gmt=0");
	return(RCOK);
    }
    /*
     * record lock, search for message id
     *
     */

    if ((chainlock = lockChain(h->hv)) < 0)
	return(RCTRYAGAIN);
    hi = (h->hv.h1 ^ h->hv.h2) & HMask;
    pindex = HHead.headSize + hi * SlotSize;
    slot = HAry + (size_t)hi * SlotSize;

    /*
     * make sure message-id is not already in hash table
     */
    if ((HFlags & HGF_NOSEARCH) == 0) {
	index = HistoryIndex(slot, HHead.version);
	while (index) {
	    static History ht;

	    if (readRecord(&ht, index) < 0) {
		if ((LoggedDHistCorrupt & 2) == 0 || DebugOpt) {
		    LoggedDHistCorrupt |= 2;
		    logit(LOG_ERR, "dhistory file corrupted @ %llu (%s)",
					index, strerror(errno));
		    sleep(1);
		}
		break;
	    }
	    if (ht.hv.h1 == h->hv.h1 && ht.hv.h2 == h->hv.h2) {
		r = RCALREADY;
		break;
	    }
	    pindex = index;
	    index = ht.next;
	    if (index >= pindex) {
		if ((LoggedDHistCorrupt & 4) == 0 || DebugOpt) {
		    LoggedDHistCorrupt |= 4;
		    logit(LOG_ERR, "dhistory file chain loop @ %llu->%llu chain %d (%s)",
					pindex, index,
					(int)((ht.hv.h1 ^ ht.hv.h2) & HMask),
					msgid ? msgid : "no message-id");
		}
		index = 0;
	    }
	}
    }

    if (r == RCOK) {
	off_t writePos;
	HistIndex oldIndex = HistoryIndex(slot, HHead.version);
	int written;

	h->next = oldIndex;

	if ((HFlags & HGF_FAST) == 0 &&
	    hflock(HFd, 4, XLOCK_EX) < 0) {
	    error = errno;
	    logit(LOG_ERR, "Unable to lock dhistory append: %s",
		strerror(error));
	    r = RCTRYAGAIN;
	} else {
	    writePos = lseek(HFd, 0L, SEEK_END);
	    if (writePos < 0) {
		error = errno;
		logit(LOG_ERR, "Unable to seek dhistory end: %s",
		    strerror(error));
		r = RCTRYAGAIN;
	    } else if (writePos > INT64_MAX - 2 * RecSize) {
		error = EFBIG;
		r = RCTRYAGAIN;
	    } else if (HHead.version > 1 &&
		(writePos - (off_t)HEntryOff) % (off_t)RecSize != 0) {
		/*
		 * The file ends inside a record (a crash in the middle of an
		 * append).  Round up to the next record boundary instead of
		 * truncating down: that never loses a complete record, and
		 * the stray bytes become a gap that no chain points to.
		 * Without this every later index is skewed.
		 */
		off_t odd = (writePos - (off_t)HEntryOff) % (off_t)RecSize;
		off_t newPos = writePos + ((off_t)RecSize - odd);
		static const char zeros[sizeof(History)] = { 0 };

		logit(LOG_ERR, "dhistory file ends inside a record, skipping %d stray bytes",
		    (int)odd);
		/* make the gap an all-zero record (gmt 0) for sequential scans */
		(void)HistoryWriteAt(HFd, zeros, (size_t)odd, writePos - odd);
		writePos = newPos;
	    }
	    /*
	     * A slot can name a record that a power failure took.  The links
	     * behind it are lost: begin the chain again.  Clear the slot
	     * first, as it can name the very record that is added now, and
	     * that one must not be found when the add fails.
	     */
	    if (r == RCOK && HHead.version > 1 &&
		oldIndex >= (HistIndex)((writePos - HEntryOff) / RecSize)) {
		static const HistIndex none = 0;

		if ((HFlags & HGF_FAST) == 0 &&
		    HistoryWriteAt(HFd, &none, SlotSize, chainlock) < 0) {
		    error = errno;
		    logit(LOG_ERR, "Unable to clear dhistory chain: %s",
			strerror(error));
		    r = RCTRYAGAIN;
		} else {
		    oldIndex = h->next = 0;
		}
	    }

	    /* A low half of zero could make a short slot write look empty.
	     * Across a wrap the old high half and new low half could also
	     * name an earlier member of this chain, fooling findRecord().
	     * Skip those numbers. The opposite mix is never below oldIndex. */
	    if (r == RCOK && HHead.version == 4) {
		for (;; writePos += RecSize) {
		    uint32 low = (writePos - HEntryOff) / RecSize;
		    History prev;

		    if (writePos > INT64_MAX - RecSize) {
			error = EFBIG;
			r = RCTRYAGAIN;
			break;
		    }
		    if (low == 0)
			continue;
		    if (low >= (uint32)oldIndex || (HFlags & HGF_FAST))
			break;
		    if (readRecord(&prev, oldIndex - (uint32)oldIndex + low) < 0) {
			error = errno;
			r = RCTRYAGAIN;
			break;
		    }
		    if (!inChain(&prev, hi))
			break;
		}
	    }
	    if (r == RCOK && historyFull(writePos)) {
		static int loggedFull;

		if (!loggedFull) {
		    loggedFull = 1;
		    logit(LOG_CRIT, "dhistory is full (no record number left after %lld records): articles are refused until the history is rebuilt with fewer records",
			(long long)((HHead.version > 1) ?
			    (writePos - (off_t)HEntryOff) / (off_t)RecSize :
			    writePos));
		}
		error = EFBIG;
		r = RCTRYAGAIN;
	    }
	    if (r == RCOK && (written = writeRecord(h, writePos)) < 0) {
		error = errno;

		/* Do not leave a partial, unindexed record on disk. */
		if (written == HIST_PARTIAL && ftruncate(HFd, writePos) < 0)
		    HistoryFatalIO("rollback of incomplete record");
		logit(LOG_ERR, "Unable to append dhistory record: %s",
		    strerror(error));
		r = RCTRYAGAIN;
	    }

	    if ((HFlags & HGF_FAST) == 0 &&
		hflock(HFd, 4, XLOCK_UN) < 0)
		HistoryFatalIO("append unlock");

	    if (r == RCOK) {
		if (HHead.version > 1)
		    index = (HistIndex)((writePos - HEntryOff) / RecSize);
		else
		    index = (HistIndex)writePos;

		uint32 narrow = index, old = oldIndex;
		const void *value = HHead.version == 4 ? (void *)&index : (void *)&narrow;
		if ((HFlags & HGF_FAST) == 0) {
		    off_t indexPos = chainlock;

		    /* A mapped store cannot report a quota error to the peer. */
		    written = HistoryWriteAt(HFd, value, SlotSize, indexPos);
		    if (written < 0) {
			error = errno;

			/* Restore the previous chain head on partial writes. */
			if (written == HIST_PARTIAL &&
			    HistoryWriteAt(HFd, HHead.version == 4 ?
			    (void *)&oldIndex : (void *)&old, SlotSize, indexPos) < 0)
			    HistoryFatalIO("restoring hash chain head");
			logit(LOG_ERR, "Unable to update dhistory chain: %s",
			    strerror(error));
			r = RCTRYAGAIN;
		    }
		} else {
		    memcpy(slot, value, SlotSize);
		}
	    }
	}
    }

    unlockChain(chainlock);

    if (r == RCTRYAGAIN)
	errno = error;
    return(r);
}

/*
 * Are two records of one Message-ID the same, but for the link, and with
 * anyFlag but for the expired flag?
 */
static int
sameRecord(const History *a, const History *b, int anyFlag)
{
    return(a->gmt == b->gmt && a->iter == b->iter &&
	((a->exp ^ b->exp) & (anyFlag ? ~EXPF_EXPIRED : ~0)) == 0 &&
	a->boffset == b->boffset && a->bsize == b->bsize);
}

/*
 * Replace the record of h->hv with *h, under its chain lock.  The link
 * and an expired flag on disk are kept: *h can be an old copy, read
 * before the history was replaced or the record was expired.  With old,
 * only a record that is still *old is replaced (or that is *h already:
 * dhisexpire can have copied it after the first try); with anyFlag its
 * expired flag can have changed since.  Returns 1 when stored, 0 when
 * there is no such record, -1 when the lock failed (errno).
 */
int
HistoryStore(History *h, const History *old, int anyFlag)
{
    HistIndex index;
    History th;
    off_t chainlock;
    int lost;

    do {
	if ((chainlock = lockUpdate(h->hv)) < 0)
	    return(-1);
	index = findRecord(h->hv, &th, 1);
	if (index != (HistIndex)-1 && old != NULL &&
			!sameRecord(&th, old, anyFlag) && !sameRecord(&th, h, anyFlag))
	    index = (HistIndex)-1;
	if (index != (HistIndex)-1) {
	    History nh = *h;

	    nh.next = th.next;
	    if (H_EXPIRED(th.exp))
		nh.exp |= EXPF_EXPIRED;
	    if (writeRecord(&nh, recordOffset(index)) < 0)
		HistoryFatalIO("record update");
	}
	lost = updateLost();
	unlockUpdate(chainlock);
    } while (lost);
    return(index != (HistIndex)-1);
}

/* Write exp into the record at index; the caller holds its chain lock. */
static void
storeExp(uint16 exp, HistIndex index)
{
    if (HistoryWriteAt(HFd, &exp, sizeof(exp),
	recordOffset(index) + HistExpOffset(HHead.version)) < 0)
	HistoryFatalIO("expiration update");
}

/*
 * Store h->exp in the record at index (from a lookup of h->hv), under
 * its chain lock.  When that record is no longer h->hv (the history was
 * replaced since), it is looked up again.  Returns 1 when stored, 0
 * when not found, -1 when the lock failed (errno).
 */
int
HistoryStoreExp(History *h, HistIndex index)
{
    History th;
    off_t chainlock;
    int lost;

    do {
	if ((chainlock = lockUpdate(h->hv)) < 0)
	    return(-1);
	if (readRecord(&th, index) < 0 ||
	    th.hv.h1 != h->hv.h1 || th.hv.h2 != h->hv.h2)
	    index = findRecord(h->hv, &th, 1);
	if (index != (HistIndex)-1)
	    storeExp(h->exp, index);
	lost = updateLost();
	unlockUpdate(chainlock);
    } while (lost);
    return(index != (HistIndex)-1);
}

/*
 * Cancel/expire article in history.  The lookup and the update are
 * done under the chain lock.  Returns 1 when found, 0 when not, 2 when
 * it was found but dhisexpire replaced the history meanwhile and the
 * new one has no such entry, -1 when the lock failed (errno).
 */
int
HistoryExpire(const char *msgid, History *h, int unexp)
{
    HistIndex index;
    hash_t hv;
    off_t chainlock;
    int lost;
    int found = 0;

    if (msgid == NULL)
	hv = h->hv;
    else
	hv = msgidhash(msgid);
    do {
	if ((chainlock = lockUpdate(hv)) < 0)
	    return(-1);
	index = findRecord(hv, h, 1);
	if (index != (HistIndex)-1) {
	    found = 1;
	    if (unexp && H_EXPIRED(h->exp)) {
		h->exp &= ~EXPF_EXPIRED;
		storeExp(h->exp, index);
	    } else if (!unexp && !H_EXPIRED(h->exp)) {
		h->exp |= EXPF_EXPIRED;
		storeExp(h->exp, index);
	    }
	}
	lost = updateLost();
	unlockUpdate(chainlock);
    } while (lost);
    if (index == (HistIndex)-1)
	return(found ? 2 : 0);
    return(1);
}

/*
 * HistHeadMsgIdHash() - the msgidhash method of a history's entries: the
 * header's msgidHash from version 3 on, the "hash" method before.
 */
int
HistHeadMsgIdHash(const HistHead *hh)
{
    return((hh->version >= 3) ? hh->msgidHash : MSGIDHASH_HASH);
}

/*
 * HistHeadMagicOK() - is the header's magic the live magic of its version
 * (HMAGIC before version 3, HMAGIC3 for 3 and HMAGIC4 for 4)?
 */
int
HistHeadMagicOK(const HistHead *hh)
{
    return(hh->version <= HVERSION && hh->hmagic == HLIVEMAGIC(hh));
}
