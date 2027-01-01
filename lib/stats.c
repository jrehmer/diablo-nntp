
/*
 * LIB/STATS.C
 *
 * (c)Copyright 2000, Russell Vincent, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 *
 * This file maintains access to shared stats structures for:
 *    outgoing feeds
 */

#include "defs.h"

#define	FS_VERSION	1

Prototype FeedStats *FeedStatsFindSlot(char *hostname);
Prototype void LockFeedRegion(FeedStats *Stats, int locktype, int stype);
Prototype void FeedStatsClear(FILE *fo, char *hostname, int stype);
Prototype void FeedStatsDump(FILE *fo, char *hostname, int raw, int stype);
Prototype int FeedStatsSnapShot(FILE *fo, char *hostname, char *ext);

/*
 * The counters of one record, or of several added up.  In the file they have
 * 32 bits; here they have 64, so that the TOTAL line does not wrap.
 */
typedef struct FeedSums {
    struct {
	time_t			TimeStart;
	unsigned long long	ConnectCnt;
	unsigned long long	Stats[STATS_NSLOTS];
	double			ReceivedBytes;
	double			AcceptedBytes;
	double			RejectedBytes;
    } RecStats;
    struct {
	time_t			TimeStart;
	unsigned long long	ConnectCnt;
	unsigned long long	Arts[STATS_S_NSLOTS];
	double			ArtsBytesSent;
    } SpoolStats;
    struct {
	time_t			TimeStart;
	unsigned long long	ConnectCnt;
	unsigned long long	OfferedCnt;
	unsigned long long	AcceptedCnt;
	unsigned long long	RefusedCnt;
	unsigned long long	RejectedCnt;
	unsigned long long	DeferredFailCnt;
	double			RejectedBytes;
	double			AcceptedBytes;
    } SentStats;
} FeedSums;

void dumpInStats(FILE *fo, char *hostname, FeedSums *fs, int raw);
void dumpInDetStats(FILE *fo, char *hostname, FeedSums *fs, int raw);
void dumpOutStats(FILE *fo, char *hostname, FeedSums *fs, int raw);
void dumpSpoolStats(FILE *fo, char *hostname, FeedSums *fs, int raw);
void dumpSpoolDetStats(FILE *fo, char *hostname, FeedSums *fs, int raw);

int FSSFd = -1;
int FRSFd = -1;

/**********************************************************************
 * Outgoing feed stats routines
 **********************************************************************/
/*
 * FeedStatsFindSlot - locate a free area of a mmaped file that we use
 * use to store some outgoing feed stats. The file will be created
 * if it doesn't exist.
 */
FeedStats *
FeedStatsFindSlot(char *hostname)
{
    FeedStats *Stats;
    FeedStats fs;
    int count;
    int found;

    if (FSSFd < 0) {
	FSSFd = open(PatDbExpand(DFeedStatsPat), O_RDWR|O_CREAT, 0644);
	if (FSSFd == -1) {
	    logit(LOG_ERR, "Unable to create feeder stats file: %s (%s)",
			PatDbExpand(DFeedStatsPat), strerror(errno));
	    Stats = (FeedStats *)malloc(sizeof(FeedStats));
	    if (Stats == NULL) {
		logit(LOG_CRIT, "Unable to alloc memory for stats struct");
		exit(1);
	    }
	    bzero(Stats, sizeof(FeedStats));
	    return(Stats);
	}
    } else {
	lseek(FSSFd, 0, 0);
    }

    if (hflock(FSSFd, 0, XLOCK_EX) < 0) {
	/*
	 * Without the lock two processes could take the same slot: keep
	 * the stats of this process in memory, as when the file cannot
	 * be opened.
	 */
	int error = errno;

	logit(LOG_ERR, "Unable to lock feeder stats file: %s (%s)",
			PatDbExpand(DFeedStatsPat), strerror(error));
	Stats = (FeedStats *)malloc(sizeof(FeedStats));
	if (Stats == NULL) {
	    logit(LOG_CRIT, "Unable to alloc memory for stats struct");
	    exit(1);
	}
	bzero(Stats, sizeof(FeedStats));
	return(Stats);
    }

    /*
     * The first entry is a dummy entry
     */
    if (read(FSSFd, &fs, sizeof(fs)) == 0) {
	bzero(&fs, sizeof(fs));
	strcpy(fs.hostname, "Outgoing Feeder Stats");
	fs.SentStats.TimeStart = time(NULL);
	fs.RecStats.TimeStart = time(NULL);
	fs.SpoolStats.TimeStart = time(NULL);
	fs.version = FS_VERSION;
	if (WriteAll(FSSFd, &fs, sizeof(fs)) < 0)
	    logit(LOG_ERR, "feed stats: write failed: %s", strerror(errno));
    }
    if (fs.version != FS_VERSION) {
	logit(LOG_CRIT, "Feed stats db '%s' has wrong version - please delete",
					PatDbExpand(DFeedStatsPat));
	fprintf(stderr, "Feed stats db '%s' has wrong version - please delete\n",
					PatDbExpand(DFeedStatsPat));
	exit(1);
    }
    count = 1;
    found = 0;
    while (read(FSSFd, &fs, sizeof(fs)) > 0) {
	if (strcmp(fs.hostname, hostname) == 0) {
	    found = 1;
	    break;
	}
	count++;
    }
    if (!found) {
	bzero(&fs, sizeof(fs));
	fs.region = count;
	diablo_strlcpy(fs.hostname, hostname, sizeof(fs.hostname), sizeof(fs.hostname));
	lseek(FSSFd, count * sizeof(FeedStats), SEEK_SET);
	if (WriteAll(FSSFd, &fs, sizeof(fs)) < 0)
	    logit(LOG_ERR, "feed stats: write failed: %s", strerror(errno));
    }
    Stats = xmap(NULL, sizeof(FeedStats), PROT_READ|PROT_WRITE,
			MAP_SHARED, FSSFd, count * sizeof(FeedStats));
    hflock(FSSFd, 0, XLOCK_UN);
    return(Stats);
}

/*
 * LockFeedRegion - lock a region of the mmaped file so that we
 *	can safely update the values
 *
 *	The lock is in the host's own record (Stats->region is its index in
 *	the file), one per stats type.  It used to be the offset of the
 *	stats inside the struct, i.e. in the dummy first record, so all
 *	hosts shared one lock per type.
 */
void
LockFeedRegion(FeedStats *Stats, int locktype, int stype)
{
    static unsigned int fails;
    off_t base;
    int r = 0;

    if (Stats->region > 0) {
	base = (off_t)Stats->region * sizeof(FeedStats);
	switch (stype) {
	case FSTATS_IN:
	case FSTATS_INDETAIL:
	    r = hflock(FSSFd, base + offsetof(FeedStats, RecStats), locktype);
	    break;
	case FSTATS_OUT:
	    r = hflock(FSSFd, base + offsetof(FeedStats, SentStats), locktype);
	    break;
	case FSTATS_SPOOL:
	case FSTATS_SPOOLDETAIL:
	    r = hflock(FSSFd, base + offsetof(FeedStats, SpoolStats), locktype);
	    break;
	}
	/*
	 * The lock only keeps counter updates whole.  If it fails the
	 * caller still counts: at worst a count is lost.  Logged the 1st,
	 * 2nd, 4th, 8th, ... time.
	 */
	if (r < 0 && locktype != XLOCK_UN) {
	    int error = errno;

	    ++fails;
	    if ((fails & (fails - 1)) == 0)
		logit(LOG_ERR, "Unable to lock feeder stats file: %s (%s, %u times)",
			PatDbExpand(DFeedStatsPat), strerror(error), fails);
	}
    }
}

/*
 * LockFeedRecord - read-lock (or unlock) a whole record, which covers
 *	the record's FSTATS_* locks: no writer is half way through an
 *	update of the record while it is held.
 */
static int
LockFeedRecord(int fd, int count, int locktype)
{
    return(rflock(fd, (off_t)count * sizeof(FeedStats), sizeof(FeedStats),
			(locktype == XLOCK_UN) ? XLOCK_UN : XLOCK_SH));
}

/*
 * FeedStatsClear - zero the stats
 */
void
FeedStatsClear(FILE *fo, char *hostname, int stype)
{
    FeedStats *Stats;
    FeedStats *fs;
    struct stat st;
    int count;
    int cleared = 0;

    FSSFd = open(PatDbExpand(DFeedStatsPat), O_RDWR, 0644);
    if (FSSFd == -1) {
	fprintf(fo, "Unable to open feeder stats file: %s (%s)\n",
			PatDbExpand(DFeedStatsPat), strerror(errno));
	return;
    }
    if (fstat(FSSFd, &st) != 0)
	return;
    fs = Stats = xmap(NULL, st.st_size, PROT_READ|PROT_WRITE, MAP_SHARED, FSSFd, 0);
    if (Stats == NULL) {
	fprintf(fo, "Unable to mmap stats file: %s\n", strerror(errno));
	return;
    }
    if (fs->version != FS_VERSION) {
	fprintf(fo, "Feed stats db '%s' has wrong version - please delete\n",
					PatDbExpand(DFeedStatsPat));
	fflush(fo);
	exit(1);
    }
    count = st.st_size / sizeof(FeedStats);
    while (--count > 0) {
	fs++;
	if (hostname != NULL && strcmp(hostname, fs->hostname) != 0)
	    continue;
	LockFeedRegion(fs, XLOCK_EX, stype);
	switch(stype) {
	case FSTATS_IN:
	case FSTATS_INDETAIL:
	    if (fs->RecStats.TimeStart != 0) {
		bzero(&fs->RecStats, sizeof(fs->RecStats));
		fs->RecStats.TimeStart = time(NULL);
	    }
	    cleared++;
	    break;
	case FSTATS_OUT:
	    if (fs->SentStats.TimeStart != 0) {
		bzero(&fs->SentStats, sizeof(fs->SentStats));
		fs->SentStats.TimeStart = time(NULL);
	    }
	    cleared++;
	    break;
	case FSTATS_SPOOL:
	case FSTATS_SPOOLDETAIL:
	    if (fs->SpoolStats.TimeStart != 0) {
		bzero(&fs->SpoolStats, sizeof(fs->SpoolStats));
		fs->SpoolStats.TimeStart = time(NULL);
	    }
	    cleared++;
	    break;
	}
	LockFeedRegion(fs, XLOCK_UN, stype);
    }
    xunmap(Stats, st.st_size);
    close(FSSFd);
    fprintf(fo, "Cleared %d records of type ", cleared);
    switch (stype) {
    case FSTATS_IN:
    case FSTATS_INDETAIL:
	printf("incoming\n");
	break;
	break;
    case FSTATS_OUT:
	printf("outgoing\n");
	break;
    case FSTATS_SPOOL:
    case FSTATS_SPOOLDETAIL:
	printf("spool\n");
	break;
    }
}

/*
 * AddFeedStats - add the counters of a record to the sums
 */
static void
AddFeedStats(FeedSums *sum, const FeedStats *fs)
{
    int i;

    sum->RecStats.ConnectCnt += fs->RecStats.ConnectCnt;
    for (i = 0; i < STATS_NSLOTS; i++)
	sum->RecStats.Stats[i] += fs->RecStats.Stats[i];
    sum->RecStats.ReceivedBytes += fs->RecStats.ReceivedBytes;
    sum->RecStats.AcceptedBytes += fs->RecStats.AcceptedBytes;
    sum->RecStats.RejectedBytes += fs->RecStats.RejectedBytes;
    sum->SentStats.ConnectCnt += fs->SentStats.ConnectCnt;
    sum->SentStats.OfferedCnt += fs->SentStats.OfferedCnt;
    sum->SentStats.AcceptedCnt += fs->SentStats.AcceptedCnt;
    sum->SentStats.RefusedCnt += fs->SentStats.RefusedCnt;
    sum->SentStats.RejectedCnt += fs->SentStats.RejectedCnt;
    sum->SentStats.DeferredFailCnt += fs->SentStats.DeferredFailCnt;
    sum->SentStats.AcceptedBytes += fs->SentStats.AcceptedBytes;
    sum->SentStats.RejectedBytes += fs->SentStats.RejectedBytes;
    sum->SpoolStats.ConnectCnt += fs->SpoolStats.ConnectCnt;
    for (i = 0; i < STATS_S_NSLOTS; i++)
	sum->SpoolStats.Arts[i] += fs->SpoolStats.Arts[i];
    sum->SpoolStats.ArtsBytesSent += fs->SpoolStats.ArtsBytesSent;
}

/*
 * FeedStatsDump - print the feed stats
 */
void
FeedStatsDump(FILE *fo, char *hostname, int raw, int stype)
{
    FeedStats *Stats;
    FeedStats *fs;
    struct stat st;
    int count;
    int totalonly = 0;
    FeedSums ts;

    if (hostname != NULL && strcmp(hostname, "TOTAL") == 0)
	totalonly = 1;
    FSSFd = open(PatDbExpand(DFeedStatsPat), O_RDONLY, 0644);
    if (FSSFd == -1) {
	fprintf(fo, "Unable to open feeder stats file: %s (%s)\n",
			PatDbExpand(DFeedStatsPat), strerror(errno));
	return;
    }
    if (fstat(FSSFd, &st) != 0)
	return;
    fs = Stats = xmap(NULL, st.st_size, PROT_READ, MAP_SHARED, FSSFd, 0);
    if (Stats == NULL) {
	fprintf(fo, "Unable to mmap stats file: %s\n", strerror(errno));
	return;
    }
    if (fs->version != FS_VERSION) {
	fprintf(fo, "Feed stats db '%s' has wrong version - please delete\n",
					PatDbExpand(DFeedStatsPat));
	fflush(fo);
	exit(1);
    }
    count = st.st_size / sizeof(FeedStats);
    bzero(&ts, sizeof(ts));
    ts.RecStats.TimeStart = time(NULL);
    ts.SentStats.TimeStart = time(NULL);
    ts.SpoolStats.TimeStart = time(NULL);
    while (--count > 0) {
	fs++;
	if (fs->hostname[0] == 0)
	    continue;
	if (hostname != NULL && !totalonly &&
					strcmp(hostname, fs->hostname) != 0)
	    continue;
	if (fs->RecStats.TimeStart > 0 &&
			fs->RecStats.TimeStart < ts.RecStats.TimeStart)
	    ts.RecStats.TimeStart = fs->RecStats.TimeStart;
	if (fs->SentStats.TimeStart > 0 &&
			fs->SentStats.TimeStart < ts.SentStats.TimeStart)
	    ts.SentStats.TimeStart = fs->SentStats.TimeStart;
	if (fs->SpoolStats.TimeStart > 0 &&
			fs->SpoolStats.TimeStart < ts.SpoolStats.TimeStart)
	    ts.SpoolStats.TimeStart = fs->SpoolStats.TimeStart;
	AddFeedStats(&ts, fs);
	if (!totalonly) {
	    FeedSums row;

	    bzero(&row, sizeof(row));
	    row.RecStats.TimeStart = fs->RecStats.TimeStart;
	    row.SentStats.TimeStart = fs->SentStats.TimeStart;
	    row.SpoolStats.TimeStart = fs->SpoolStats.TimeStart;
	    AddFeedStats(&row, fs);
	    switch (stype) {
	    case FSTATS_IN:
		dumpInStats(fo, fs->hostname, &row, raw);
		break;
	    case FSTATS_INDETAIL:
		dumpInDetStats(fo, fs->hostname, &row, raw);
		break;
	    case FSTATS_OUT:
		dumpOutStats(fo, fs->hostname, &row, raw);
		break;
	    case FSTATS_SPOOL:
		dumpSpoolStats(fo, fs->hostname, &row, raw);
		break;
	    case FSTATS_SPOOLDETAIL:
		dumpSpoolDetStats(fo, fs->hostname, &row, raw);
		break;
	    }
	}
    }
    xunmap(Stats, st.st_size);
    close(FSSFd);
    switch (stype) {
    case FSTATS_IN:
	dumpInStats(fo, "TOTAL", &ts, raw);
	break;
    case FSTATS_INDETAIL:
	dumpInDetStats(fo, "TOTAL", &ts, raw);
	break;
    case FSTATS_OUT:
	dumpOutStats(fo, "TOTAL", &ts, raw);
	break;
    case FSTATS_SPOOL:
	dumpSpoolStats(fo, "TOTAL", &ts, raw);
	break;
    case FSTATS_SPOOLDETAIL:
	dumpSpoolDetStats(fo, "TOTAL", &ts, raw);
	break;
    }
}

void
dumpInStats(FILE *fo, char *hostname, FeedSums *fs, int raw)
{
    if (fs->RecStats.TimeStart == 0)
	return;
    if (raw)
	fprintf(fo, "INFEED %-20s secs=%u con=%llu off=%llu rec=%llu acc=%llu ref=%llu rej=%llu recbytes=%.0f accbytes=%.0f rejbytes=%.0f\n",
				hostname,
				(int)(time(NULL) - fs->RecStats.TimeStart),
				fs->RecStats.ConnectCnt,
				fs->RecStats.Stats[STATS_OFFERED],
				fs->RecStats.Stats[STATS_RECEIVED],
				fs->RecStats.Stats[STATS_ACCEPTED],
				fs->RecStats.Stats[STATS_REFUSED],
				fs->RecStats.Stats[STATS_REJECTED],
				fs->RecStats.ReceivedBytes,
				fs->RecStats.AcceptedBytes,
				fs->RecStats.RejectedBytes
	);
    else
	fprintf(fo, "INFEED %-20s secs=%u con=%llu off=%llu rec=%llu acc=%llu ref=%llu rej=%llu recbytes=%s accbytes=%s rejbytes=%s\n",
				hostname,
				(int)(time(NULL) - fs->RecStats.TimeStart),
				fs->RecStats.ConnectCnt,
				fs->RecStats.Stats[STATS_OFFERED],
				fs->RecStats.Stats[STATS_RECEIVED],
				fs->RecStats.Stats[STATS_ACCEPTED],
				fs->RecStats.Stats[STATS_REFUSED],
				fs->RecStats.Stats[STATS_REJECTED],
				ftos(fs->RecStats.ReceivedBytes),
				ftos(fs->RecStats.AcceptedBytes),
				ftos(fs->RecStats.RejectedBytes)
	);
}

void
dumpInDetStats(FILE *fo, char *hostname, FeedSums *fs, int raw)
{
    if (fs->RecStats.TimeStart == 0)
	return;
    if (raw)
	fprintf(fo, "INFEEDDETAIL %-20s secs=%u ihave=%llu chk=%llu takethis=%llu rec=%llu acc=%llu ref=%llu precom=%llu postcom=%llu his=%llu badmsgid=%llu ifilthash=%llu rej=%llu ctl=%llu failsafe=%llu misshdrs=%llu tooold=%llu grpfilt=%llu intspamfilt=%llu extspamfilt=%llu incfilter=%llu nospool=%llu ioerr=%llu notinactv=%llu pathtab=%llu ngtab=%llu posdup=%llu hdrerr=%llu toosmall=%llu incompl=%llu nul=%llu nobytes=%llu proto=%llu msgidmis=%llu err=%llu toobig=%llu recbytes=%.0f accbytes=%.0f rejbytes=%.0f\n",
				hostname,
				(int)(time(NULL) - fs->RecStats.TimeStart),
				fs->RecStats.Stats[STATS_IHAVE],
				fs->RecStats.Stats[STATS_CHECK],
				fs->RecStats.Stats[STATS_TAKETHIS],
				fs->RecStats.Stats[STATS_RECEIVED],
				fs->RecStats.Stats[STATS_ACCEPTED],
				fs->RecStats.Stats[STATS_REFUSED],
				fs->RecStats.Stats[STATS_REF_PRECOMMIT],
				fs->RecStats.Stats[STATS_REF_POSTCOMMIT],
				fs->RecStats.Stats[STATS_REF_HISTORY],
				fs->RecStats.Stats[STATS_REF_BADMSGID],
				fs->RecStats.Stats[STATS_REF_IFILTHASH],
				fs->RecStats.Stats[STATS_REJECTED],
				fs->RecStats.Stats[STATS_CONTROL],
				fs->RecStats.Stats[STATS_REJ_FAILSAFE],
				fs->RecStats.Stats[STATS_REJ_MISSHDRS],
				fs->RecStats.Stats[STATS_REJ_TOOOLD],
				fs->RecStats.Stats[STATS_REJ_GRPFILTER],
				fs->RecStats.Stats[STATS_REJ_INTSPAMFILTER],
				fs->RecStats.Stats[STATS_REJ_EXTSPAMFILTER],
				fs->RecStats.Stats[STATS_REJ_INCFILTER],
				fs->RecStats.Stats[STATS_REJ_NOSPOOL],
				fs->RecStats.Stats[STATS_REJ_IOERROR],
				fs->RecStats.Stats[STATS_REJ_NOTINACTV],
				fs->RecStats.Stats[STATS_REJ_PATHTAB],
				fs->RecStats.Stats[STATS_REJ_NGTAB],
				fs->RecStats.Stats[STATS_REJ_POSDUP],
				fs->RecStats.Stats[STATS_REJ_HDRERROR],
				fs->RecStats.Stats[STATS_REJ_TOOSMALL],
				fs->RecStats.Stats[STATS_REJ_ARTINCOMPL],
				fs->RecStats.Stats[STATS_REJ_ARTNUL],
				fs->RecStats.Stats[STATS_REJ_NOBYTES],
				fs->RecStats.Stats[STATS_REJ_PROTOERR],
				fs->RecStats.Stats[STATS_REJ_MSGIDMIS],
				fs->RecStats.Stats[STATS_REJ_ERR],
				fs->RecStats.Stats[STATS_REJ_TOOBIG],
				fs->RecStats.ReceivedBytes,
				fs->RecStats.AcceptedBytes,
				fs->RecStats.RejectedBytes
	);
    else
	fprintf(fo, "INFEEDDETAIL %-20s secs=%u ihave=%llu chk=%llu takethis=%llu rec=%llu acc=%llu ref=%llu precom=%llu postcom=%llu his=%llu badmsgid=%llu ifilthash=%llu rej=%llu ctl=%llu failsafe=%llu misshdrs=%llu tooold=%llu grpfilt=%llu intspamfilt=%llu extspamfilt=%llu incfilter=%llu nospool=%llu ioerr=%llu notinactv=%llu pathtab=%llu ngtab=%llu posdup=%llu hdrerr=%llu toosmall=%llu incompl=%llu nul=%llu nobytes=%llu proto=%llu msgidmis=%llu err=%llu toobig=%llu recbytes=%s accbytes=%s rejbytes=%s\n",
				hostname,
				(int)(time(NULL) - fs->RecStats.TimeStart),
				fs->RecStats.Stats[STATS_IHAVE],
				fs->RecStats.Stats[STATS_CHECK],
				fs->RecStats.Stats[STATS_TAKETHIS],
				fs->RecStats.Stats[STATS_RECEIVED],
				fs->RecStats.Stats[STATS_ACCEPTED],
				fs->RecStats.Stats[STATS_REFUSED],
				fs->RecStats.Stats[STATS_REF_PRECOMMIT],
				fs->RecStats.Stats[STATS_REF_POSTCOMMIT],
				fs->RecStats.Stats[STATS_REF_HISTORY],
				fs->RecStats.Stats[STATS_REF_BADMSGID],
				fs->RecStats.Stats[STATS_REF_IFILTHASH],
				fs->RecStats.Stats[STATS_REJECTED],
				fs->RecStats.Stats[STATS_CONTROL],
				fs->RecStats.Stats[STATS_REJ_FAILSAFE],
				fs->RecStats.Stats[STATS_REJ_MISSHDRS],
				fs->RecStats.Stats[STATS_REJ_TOOOLD],
				fs->RecStats.Stats[STATS_REJ_GRPFILTER],
				fs->RecStats.Stats[STATS_REJ_INTSPAMFILTER],
				fs->RecStats.Stats[STATS_REJ_EXTSPAMFILTER],
				fs->RecStats.Stats[STATS_REJ_INCFILTER],
				fs->RecStats.Stats[STATS_REJ_NOSPOOL],
				fs->RecStats.Stats[STATS_REJ_IOERROR],
				fs->RecStats.Stats[STATS_REJ_NOTINACTV],
				fs->RecStats.Stats[STATS_REJ_PATHTAB],
				fs->RecStats.Stats[STATS_REJ_NGTAB],
				fs->RecStats.Stats[STATS_REJ_POSDUP],
				fs->RecStats.Stats[STATS_REJ_HDRERROR],
				fs->RecStats.Stats[STATS_REJ_TOOSMALL],
				fs->RecStats.Stats[STATS_REJ_ARTINCOMPL],
				fs->RecStats.Stats[STATS_REJ_ARTNUL],
				fs->RecStats.Stats[STATS_REJ_NOBYTES],
				fs->RecStats.Stats[STATS_REJ_PROTOERR],
				fs->RecStats.Stats[STATS_REJ_MSGIDMIS],
				fs->RecStats.Stats[STATS_REJ_ERR],
				fs->RecStats.Stats[STATS_REJ_TOOBIG],
				ftos(fs->RecStats.ReceivedBytes),
				ftos(fs->RecStats.AcceptedBytes),
				ftos(fs->RecStats.RejectedBytes)
	);
}

void
dumpOutStats(FILE *fo, char *hostname, FeedSums *fs, int raw)
{
    if (fs->SentStats.TimeStart == 0)
	return;
    if (raw)
	fprintf(fo, "OUTFEED %-20s secs=%u con=%llu off=%llu acc=%llu ref=%llu rej=%llu deffail=%llu accbytes=%.0f rejbytes=%.0f\n",
				hostname,
				(int)(time(NULL) - fs->SentStats.TimeStart),
				fs->SentStats.ConnectCnt,
				fs->SentStats.OfferedCnt,
				fs->SentStats.AcceptedCnt,
				fs->SentStats.RefusedCnt,
				fs->SentStats.RejectedCnt,
				fs->SentStats.DeferredFailCnt,
				fs->SentStats.AcceptedBytes,
				fs->SentStats.RejectedBytes
		);
    else
	fprintf(fo, "OUTFEED %-20s secs=%u con=%llu off=%llu acc=%llu ref=%llu rej=%llu deffail=%llu accbytes=%s rejbytes=%s\n",
				hostname,
				(int)(time(NULL) - fs->SentStats.TimeStart),
				fs->SentStats.ConnectCnt,
				fs->SentStats.OfferedCnt,
				fs->SentStats.AcceptedCnt,
				fs->SentStats.RefusedCnt,
				fs->SentStats.RejectedCnt,
				fs->SentStats.DeferredFailCnt,
				ftos(fs->SentStats.AcceptedBytes),
				ftos(fs->SentStats.RejectedBytes)
	);
}

void
dumpSpoolStats(FILE *fo, char *hostname, FeedSums *fs, int raw)
{
    if (fs->SpoolStats.TimeStart == 0)
	return;
    if (raw)
	fprintf(fo, "SPOOL %-20s secs=%u con=%llu stat=%llu article=%llu head=%llu body=%llu bytes=%.0f\n",
				hostname,
				(int)(time(NULL) - fs->SpoolStats.TimeStart),
				fs->SpoolStats.ConnectCnt,
				fs->SpoolStats.Arts[STATS_S_STAT],
				fs->SpoolStats.Arts[STATS_S_ARTICLE],
				fs->SpoolStats.Arts[STATS_S_HEAD],
				fs->SpoolStats.Arts[STATS_S_BODY],
				fs->SpoolStats.ArtsBytesSent
		);
    else
	fprintf(fo, "SPOOL %-20s secs=%u con=%llu stat=%llu article=%llu head=%llu body=%llu bytes=%s\n",
				hostname,
				(int)(time(NULL) - fs->SpoolStats.TimeStart),
				fs->SpoolStats.ConnectCnt,
				fs->SpoolStats.Arts[STATS_S_STAT],
				fs->SpoolStats.Arts[STATS_S_ARTICLE],
				fs->SpoolStats.Arts[STATS_S_HEAD],
				fs->SpoolStats.Arts[STATS_S_BODY],
				ftos(fs->SpoolStats.ArtsBytesSent)
	);
}

void
dumpSpoolDetStats(FILE *fo, char *hostname, FeedSums *fs, int raw)
{
    if (fs->SpoolStats.TimeStart == 0)
	return;
    if (raw)
	fprintf(fo, "SPOOLDETAIL %-20s secs=%u con=%llu stat=%llu statmiss=%llu statexp=%llu staterr=%llu article=%llu articlemiss=%llu articleexp=%llu articleerr=%llu articlepro=%llu head=%llu headmiss=%llu headexp=%llu headerr=%llu headpro=%llu body=%llu bodymiss=%llu bodyexp=%llu bodyerr=%llu bodypro=%llu bytes=%.0f\n",
				hostname,
				(int)(time(NULL) - fs->SpoolStats.TimeStart),
				fs->SpoolStats.ConnectCnt,
				fs->SpoolStats.Arts[STATS_S_STAT],
				fs->SpoolStats.Arts[STATS_S_STATMISS],
				fs->SpoolStats.Arts[STATS_S_STATEXP],
				fs->SpoolStats.Arts[STATS_S_STATERR],
				fs->SpoolStats.Arts[STATS_S_ARTICLE],
				fs->SpoolStats.Arts[STATS_S_ARTICLEMISS],
				fs->SpoolStats.Arts[STATS_S_ARTICLEEXP],
				fs->SpoolStats.Arts[STATS_S_ARTICLEERR],
				fs->SpoolStats.Arts[STATS_S_ARTICLEPRO],
				fs->SpoolStats.Arts[STATS_S_HEAD],
				fs->SpoolStats.Arts[STATS_S_HEADMISS],
				fs->SpoolStats.Arts[STATS_S_HEADEXP],
				fs->SpoolStats.Arts[STATS_S_HEADERR],
				fs->SpoolStats.Arts[STATS_S_HEADPRO],
				fs->SpoolStats.Arts[STATS_S_BODY],
				fs->SpoolStats.Arts[STATS_S_BODYMISS],
				fs->SpoolStats.Arts[STATS_S_BODYEXP],
				fs->SpoolStats.Arts[STATS_S_BODYERR],
				fs->SpoolStats.Arts[STATS_S_BODYPRO],
				fs->SpoolStats.ArtsBytesSent
		);
    else
	fprintf(fo, "SPOOLDETAIL %-20s secs=%u con=%llu stat=%llu statmiss=%llu statexp=%llu staterr=%llu article=%llu articlemiss=%llu articleexp=%llu articleerr=%llu articlepro=%llu head=%llu headmiss=%llu headexp=%llu headerr=%llu headpro=%llu body=%llu bodymiss=%llu bodyexp=%llu bodyerr=%llu bodypro=%llu bytes=%s\n",
				hostname,
				(int)(time(NULL) - fs->SpoolStats.TimeStart),
				fs->SpoolStats.ConnectCnt,
				fs->SpoolStats.Arts[STATS_S_STAT],
				fs->SpoolStats.Arts[STATS_S_STATMISS],
				fs->SpoolStats.Arts[STATS_S_STATEXP],
				fs->SpoolStats.Arts[STATS_S_STATERR],
				fs->SpoolStats.Arts[STATS_S_ARTICLE],
				fs->SpoolStats.Arts[STATS_S_ARTICLEMISS],
				fs->SpoolStats.Arts[STATS_S_ARTICLEEXP],
				fs->SpoolStats.Arts[STATS_S_ARTICLEERR],
				fs->SpoolStats.Arts[STATS_S_ARTICLEPRO],
				fs->SpoolStats.Arts[STATS_S_HEAD],
				fs->SpoolStats.Arts[STATS_S_HEADMISS],
				fs->SpoolStats.Arts[STATS_S_HEADEXP],
				fs->SpoolStats.Arts[STATS_S_HEADERR],
				fs->SpoolStats.Arts[STATS_S_HEADPRO],
				fs->SpoolStats.Arts[STATS_S_BODY],
				fs->SpoolStats.Arts[STATS_S_BODYMISS],
				fs->SpoolStats.Arts[STATS_S_BODYEXP],
				fs->SpoolStats.Arts[STATS_S_BODYERR],
				fs->SpoolStats.Arts[STATS_S_BODYPRO],
				ftos(fs->SpoolStats.ArtsBytesSent)
	);
}

/*
 * FeedStatsSnapShot - create a snapshot of the feedstats file
 *
 *	Returns -1 when it could not be written in full; no file is left then.
 */
int
FeedStatsSnapShot(FILE *fo, char *hostname, char *ext)
{
    int oldf;
    int newf;
    char fnameout[PATH_MAX];
    char timebuf[64];
    FeedStats fs;
    int count = 0;
    int written = 0;
    int n;

    if (ext == NULL) {
	struct tm *tp;
	time_t t = time(NULL);
	tp = localtime(&t);
	strftime(timebuf, sizeof(timebuf), "%Y%m%d-%H%M%S", tp);
	ext = timebuf;
    }
    /* cut off, it could be the name of the stats file itself */
    n = snprintf(fnameout, sizeof(fnameout), "%s.%s",
					PatDbExpand(DFeedStatsPat), ext);
    if (n < 0 || (size_t)n >= sizeof(fnameout)) {
	fprintf(fo, "Name of the snapshot file is too long, no snapshot written\n");
	return(-1);
    }
    oldf = open(PatDbExpand(DFeedStatsPat), O_RDONLY);
    if (oldf == -1) {
	fprintf(fo, "Unable to open feeder stats file: %s (%s)\n",
			PatDbExpand(DFeedStatsPat), strerror(errno));
	return(-1);
    }
    newf = open(fnameout, O_WRONLY|O_CREAT|O_TRUNC, 0644);
    if (newf == -1) {
	fprintf(fo, "Unable to create snapshot feeder stats file: %s (%s)\n",
					fnameout, strerror(errno));
	close(oldf);
	return(-1);
    }
    for (;;) {
	size_t got = 0;
	ssize_t res;

	/* oldf is read-only: a shared lock (an exclusive one fails). */
	if (LockFeedRecord(oldf, count, XLOCK_SH) < 0) {
	    fprintf(fo, "Unable to lock feeder stats file: %s (%s), no snapshot written\n",
			PatDbExpand(DFeedStatsPat), strerror(errno));
	    goto failed;
	}
	while ((res = read(oldf, (char *)&fs + got, sizeof(fs) - got)) > 0 &&
						(got += res) < sizeof(fs))
	    ;
	if (res < 0 || (got > 0 && got < sizeof(fs))) {
	    fprintf(fo, "Error reading feeder stats file (%s)\n",
			res < 0 ? strerror(errno) : "incomplete record");
	    goto failed;
	}
	LockFeedRecord(oldf, count, XLOCK_UN);
	if (got == 0)
	    break;
	/* the first record has the version that -f asks for */
	if (count == 0 || hostname == NULL || strcmp(fs.hostname, hostname) == 0) {
	    fs.region = written;	/* its place, for LockFeedRegion() */
	    if (WriteAll(newf, &fs, sizeof(fs)) < 0) {
		fprintf(fo, "Error writing snapshot feeder stats file (%s)\n",
							strerror(errno));
		goto failed;
	    }
	    ++written;
	}
	++count;
    }
    n = fsync(newf);		/* before -z clears the counters */
    if (close(newf) < 0 || n < 0) {
	fprintf(fo, "Error writing snapshot feeder stats file (%s)\n",
							strerror(errno));
	newf = -1;
	goto failed;
    }
    close(oldf);
    fprintf(fo, "%d records written to snapshot file %s\n", written, fnameout);
    return(0);
failed:
    close(oldf);
    if (newf >= 0)
	close(newf);
    remove(fnameout);
    return(-1);
}
