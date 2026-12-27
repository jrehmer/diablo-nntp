#ifndef DIABLO_OVERSTORE_H
#define DIABLO_OVERSTORE_H

/* Include after defs.h for artno_t. */
struct TimeRestrict;

typedef struct OverStoreRange {
    const char *group;
    artno_t next;
    artno_t last;
    struct TimeRestrict *timeRestrict;
    int (*canContinue)(void *context);
    void (*emit)(void *context, artno_t number, const char *header,
		    int headerLen, int articleSize, int lines);
    void *context;
    int done;		/* set when last was visited; zero it before the first call */
} OverStoreRange;

/*
 * Visit readable rows in order through last, inclusive, with next advanced
 * past visited numbers and holes. The caller can pause before each scan
 * step, which may visit several rows when the legacy mmap path is enabled.
 * Header bytes are borrowed for the emit call only. Return zero if the
 * group has no readable index, or one after scanning or pausing.
 *
 * Contract, as the reader uses it:
 * - Both callbacks must be set. canContinue is called once before each
 *   step and counts steps (and may FD_SET the descriptor), so call it
 *   exactly once per step. A step is one number, or one datafile
 *   window with USE_OVER_MADVISE. A SQLite step is one membership (even hidden),
 *   skipping gaps by index. The callback returns zero to stop at once;
 *   next then names the first number not yet visited.
 * - The header is NUL-terminated at headerLen: OutputOverview scans each
 *   line to the NUL, not to headerLen. It is valid only inside emit,
 *   before any later remap or PutOverInfo.
 * - lines is -1 for none. OVER prints articleSize + 1 as :bytes when
 *   the stored header has no Bytes line.
 * - The legacy store skips a number with no record, a record over
 *   OVER_HMAPSIZE / 2, one older than ov_LimitSecs, one received before
 *   timeRestrict, one without data, and one failing the NUL checks. The
 *   USE_OVER_MADVISE scan applies timeRestrict and the NUL checks but
 *   not the ov_LimitSecs age or the OVER_HMAPSIZE / 2 size check.
 * - The return value does not tell done from paused: done is set once
 *   last was visited, or at once when next is above last. No number
 *   past last is computed, as last may be LL_MAX (D-344). The reader
 *   allows 10000 steps per pass, 50 for XPAT, fewer when the headers
 *   and the pattern are long.
 */
int OverStoreReadRange(OverStoreRange *range);

typedef struct OverStorePoint {
    const char *header;
    int headerLen;
    int articleSize;
    int lines;
    int timeRcvd;
    int groupIteration;
    artno_t groupEnd;
} OverStorePoint;

/*
 * Return one with a readable row, or zero on a miss. The group name and
 * number are already resolved by the caller. The header is NUL-terminated
 * at headerLen; consume it before another overview lookup or yielding to
 * the reader event loop. The scalar fields can be kept for a spool request.
 *
 * The call returns with no reference held on the group, so the header
 * points into memory the store does not pin. The legacy store has it in
 * the one read buffer of the process (OverDataRead()): PutOverInfo() does
 * not free it, but the next record read, of any group, can. A later store
 * must keep the returned header bytes alive itself until the next overview
 * lookup or the reader event loop.
 * On a miss (return value zero) the fields of *point are undefined.
 */
int OverStoreReadPoint(const char *group, artno_t number, OverStorePoint *point);

/*
 * Find an exact Message-ID in the named group, from its highest article
 * number down. A positive maxScan limits the number of article numbers
 * visited, including holes.
 * Return the article number, or -1 if no readable match was found. The
 * caller handles group access policy, NNTP replies and any spool fallback.
 */
artno_t OverStoreFindMessageId(const char *group, const char *msgid, artno_t maxScan);

/*
 * After a zero or -1 from a call above: nonzero, once, if the store could not
 * be read, which is no "not there" and no end of a list. The error is logged.
 * Before the status line the answer is OVERSTORE_ERROR (StoreErrorReply()),
 * after it NNTerminate(), so that no "." ends a list with articles missing.
 * Every caller asks: the mark is one for all connections of the process.
 */
#define OVERSTORE_ERROR "403 Overview database error\r\n"
#ifdef SQLITE_READER_ENABLED
int OvSqliteFailed(void);
#define OverStoreFailed() OvSqliteFailed()
#else
#define OverStoreFailed() 0
#endif

#ifdef SQLITE_READER_ENABLED
int OvSqliteOpen(int checkOnly);
int OvWriterCheck(Connection *, const char *);
int OvWriterAvailable(void);
void OvWriterDetach(Connection *);
int OvWriterSelect(int, fd_set *, fd_set *, struct timeval *);
void OvWriterDispatch(fd_set *, fd_set *);
void OvArticleDone(Connection *, char *, int);
void OvWriterBegin(Connection *, ArtNumAss *, const char *, const char *);
int OvWriterFinish(Connection *, const char *, int, char *, int);
void OvWriterCancel(Connection *, artno_t, const char *, const char *, const char *);
int OvSqliteCancelTarget(const char *, const char *, artno_t *, char *, OverStorePoint *);
void OvSqliteIdentity(uint64_t *dev, uint64_t *ino);
int OvSqliteNumbers(const char *group, artno_t *low, artno_t *high, int *empty);
int OvSqliteSeek(const char *group, artno_t *cursor, artno_t limit, int forward);
int OvSqliteBounds(const char *group, artno_t *low, artno_t high);
int OvSqlitePoint(const char *group, artno_t number, OverStorePoint *point);
int OvSqliteRange(OverStoreRange *range);
artno_t OvSqliteFind(const char *group, const char *msgid, artno_t maxScan);
#endif

#endif
