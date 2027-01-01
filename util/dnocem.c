/*
 * UTIL/DNOCEM.C	- act on NoCeM notices (F-04)
 *
 * dnocem [-r] [-h] [-p] [-s] [-n] [-v] [-c nocem.ctl] [-k keyring]
 *	  [-G gpgv] [-C diablo.config] [-d[n]] [-V] [file ...]
 *
 * A NoCeM notice is a clear-signed article from a third party (the
 * issuer) that lists the Message-IDs of articles to hide, each with the
 * newsgroups it was seen in.  dnocem reads notices from the files named
 * on the command line, or one notice from standard input, and for each
 * notice it accepts acts on the Message-IDs it lists:
 *
 *	-r	reader: cancel the overview records of each Message-ID in
 *		every group of this reader its article is in (as dreaderd's
 *		cancel does): it is found in the groups the notice names, and
 *		its other groups are taken from its Xref: header.
 *	-h	feeder: mark each Message-ID's history entry expired (as
 *		dcancel -h does).
 *	-p	feeder: a Message-ID that is not in the history yet gets an
 *		expired history entry, so diablo refuses it when it is offered.
 *	-s	feeder: remove the articles from the spool with dcancel -s.
 *	-n	report only, change nothing.
 *
 * The behaviour is modelled on INN's perl-nocem (recognition, nocem.ctl,
 * gpgv and its GOODSIG line, Version 0.9x and Action hide only), with
 * these differences: only the Message-IDs of the one clear-signed block
 * that gpgv verified are used (text outside it is never read), the
 * Issuer of the notice must equal an issuer of nocem.ctl (ignoring case;
 * INN takes a substring), and the issuer address must be the address of
 * the user id of the good signature (UidAddress()), not just appear in it.
 *
 * (c)Copyright 2026, the diablo-nntp maintainers.  Refer to the COPYRIGHT
 *    file in the base directory of this distribution for specific rights
 *    granted.
 */

#include <dreaderd/defs.h>

#define NCM_MAXVAL	256			/* pseudo header values	*/
#define NCM_MAXSTATUS	(64 * 1024)		/* gpgv status output	*/
#define NCM_MAXHASH	8			/* Hash: armor headers	*/
#define NCM_MAXITER	64			/* over.* iterations tried */
#define NCM_MAXFOLLOW	256			/* other groups of one article */

#define OMC_MATCH	1
#define OMC_OTHER	0
#define OMC_UNKNOWN	-1
#define OMC_ERROR	-2	/* the data file cannot be opened or read */

typedef struct NcmId {
    char	*ni_Id;		/* the Message-ID			*/
    hash_t	ni_Hv;		/* msgidhash() of it			*/
    char	**ni_Groups;	/* the groups the notice names for it	*/
    int		ni_NGroups;
    int		ni_MaxGroups;
    char	**ni_Done;	/* groups where its record was cancelled */
    int		ni_NDone;
    int		ni_Chased;	/* its Xref/Newsgroups were followed	*/
} NcmId;

typedef struct NcmPair {
    const char	*np_Group;
    int		np_Idx;		/* index into the notice's ids		*/
    int		np_Found;	/* cancelled (or would be) in the group	*/
} NcmPair;

typedef struct NcmLine {
    const char	*nl_Ptr;	/* the line, dash-escaping undone	*/
    size_t	nl_Len;		/* without trailing white space (trimLen()) */
} NcmLine;

typedef struct Notice {
    char	n_ArtId[MAXMSGIDLEN + 1];	/* Message-ID of the article */
    char	n_Version[NCM_MAXVAL];
    char	n_Issuer[NCM_MAXVAL];
    char	n_IssuerAddr[NCM_MAXVAL];	/* its address (IssuerAddress()) */
    char	n_Type[NCM_MAXVAL];
    char	n_Action[NCM_MAXVAL];
    char	n_NoticeId[NCM_MAXVAL];
    size_t	n_BlockOff;	/* the clear-signed block in the buffer	*/
    size_t	n_BlockLen;
    NcmLine	*n_Lines;	/* the signed text, line by line	*/
    int		n_NLines;
    NcmId	*n_Ids;
    int		n_NIds;
    int		n_MaxIds;
    int		n_Skipped;	/* malformed Message-IDs		*/
    int		n_BadGroups;	/* invalid group names			*/
} Notice;

typedef struct NcmStats {
    int		rd_Cancelled;	/* overview records cancelled, of which	*/
    int		rd_Named;	/*  in the groups the notice names,	*/
    int		rd_ByXref;	/*  in other groups, by the Xref number,	*/
    int		rd_ByScan;	/*  in other groups, by a scan		*/
    int		rd_Already;	/* records found cancelled by a run before */
    int		rd_NotFound;	/* (id, group) pairs without a record	*/
    int		rd_Collision;	/* hash match, another Message-ID	*/
    int		rd_Unverified;	/* hash match, header not readable	*/
    int		rd_NoGroup;	/* groups not in the reader's active	*/
    int		rd_OtherNoGroup; /* Xref/Newsgroups groups not there	*/
    int		rd_Errors;
    int		hi_Expired;
    int		hi_Missing;	/* not in the history			*/
    int		hi_Refused;	/* expired entries added (-p)		*/
    int		hi_Errors;
    int		sp_Handed;	/* Message-IDs given to dcancel -s	*/
    int		sp_Failed;	/* dcancel -s failed (SpoolRemove())	*/
    int		sp_Status;	/*  its exit status, -1 if none	*/
} NcmStats;

typedef struct CtlEnt {
    char	*ce_Issuer;	/* lower case				*/
    char	*ce_Type;	/* lower case, or "*"			*/
} CtlEnt;

typedef struct NcmOver {
    const char	*ov_Group;
    int		ov_Fd;		/* over.* index, shared lock on byte 4	*/
    const char	*ov_Map;
    off_t	ov_Size;
    int		ov_Iter;
    int		ov_HeadSize;
    int		ov_MaxArts;
    int		ov_DataMask;
    artno_t	ov_DBase;	/* the data file open now		*/
    int		ov_DFd;
    gzFile	ov_DGz;
    int		ov_DOpen;	/* 1 open, -1 not there, -2 error	*/
    int		ov_DErrno;	/* the error, for -2			*/
    int		ov_DLogged;	/* an error of this data file was logged */
    char	ov_DErrMsg[PATH_MAX + 128]; /* the read error, for its log line
				 * (zlib's names the file: "path: text") */
} NcmOver;

static void Usage(void);
static void ncmLog(int prio, const char *fmt, ...);
static void ncmDebug(const char *fmt, ...);
static void safeCopy(char *dst, size_t dsize, const char *src, size_t len);
static int ReadCtl(const char *path);
static int ReadInput(FILE *fi, char **pbuf, size_t *plen, char *why, size_t whysz);
static void ProcessNotice(char *buf, size_t len, const char *source);
static int ParseNotice(char *buf, size_t len, Notice *n, char *why, size_t whysz);
static int ParseIds(Notice *n, int first);
static int WantNotice(const Notice *n);
static int IssuerAddress(const char *issuer, char *addr, size_t size);
static int QueueRun(const char *dir);
static int CheckSignature(const char *buf, const Notice *n, char *why, size_t whysz);
static int UidAddress(const char *uid, size_t len, char *addr, size_t size);
static void MergeIds(Notice *n);
static void FreeNotice(Notice *n);
static void ReaderActions(Notice *n, NcmStats *st);
static void ReaderGroup(Notice *n, NcmPair *pairs, int np, int phase,
			NcmPair **p2, int *np2, NcmStats *st);
static void FollowOtherGroups(Notice *n, int idx, char *xref, char *ngroups,
			NcmPair **p2, int *np2, NcmStats *st);
static int IdDone(const NcmId *id, const char *group);
static void IdMarkDone(NcmId *id, const char *group);
static void RunGroups(Notice *n, NcmPair *pairs, int np, int phase,
			NcmPair **p2, int *np2, NcmStats *st);
static int OverOpen(NcmOver *ov, const char *group, int iter);
static void OverClose(NcmOver *ov);
static int OverMsgIdCheck(NcmOver *ov, artno_t artNo, int seekPos, int bytes, const char *msgid,
			  char **xref, char **ngroups);
static int HeaderMsgIdIs(const char *map, size_t n, const char *msgid);
static int CancelSlot(NcmOver *ov, artno_t artNo, hash_t hv);
static void FeederActions(Notice *n, NcmStats *st);
static int SpoolRemove(char **ids, int nids, int *handed, int *status);
static int WaitChild(pid_t pid, int *wstatus);
static const char *FindGpgv(void);
static char *xstrdup(const char *s);
static void *xrealloc(void *p, size_t n);

KPDB *KDBActive;

int ReaderOpt = 0;		/* -r */
int HistoryOpt = 0;		/* -h */
int RefuseOpt = 0;		/* -p */
int SpoolOpt = 0;		/* -s */
int DryRun = 0;			/* -n */
int VerboseOpt = 0;		/* -v */
int ExitCode = 0;
int HistoryIsOpen = 0;
const char *CtlPath = NULL;	/* -c */
const char *KeyringPath = NULL;	/* -k */
const char *GpgvPath = NULL;	/* -G */
const char *ConfigArg = NULL;	/* -C, passed on to dcancel */
const char *QueueDir = NULL;	/* -Q: process the queue in this directory */
char *DcancelPath = NULL;
CtlEnt *Ctl = NULL;
int NCtl = 0;

static void
Usage(void)
{
    printf("dnocem [-r] [-h] [-p] [-s] [-n] [-v] [-c nocem.ctl] [-k keyring]\n");
    printf("       [-G gpgv] [-C diablo.config] [-d[n]] [-V] [-Q dir | file ...]\n");
    printf("\t-r\treader: cancel the overview records (in every group of the article)\n");
    printf("\t-h\tfeeder: expire the history entries\n");
    printf("\t-p\tfeeder: add an expired history entry for a Message-ID\n");
    printf("\t\tnot in the history yet, so that it is refused\n");
    printf("\t-s\tfeeder: also remove the articles from the spool (dcancel -s)\n");
    printf("\t-n\treport only, change nothing\n");
    printf("\t-v\tprint each action\n");
    printf("\t-c file\tnocem.ctl (default %s)\n", PatLibExpand("%s/nocem.ctl"));
    printf("\t-k file\tgpgv keyring (default %s)\n", PatExpand("%s/pgp/ncmring.gpg"));
    printf("\t-G path\tgpgv program (default: gpgv2, gpgv or gpgv1 found\n");
    printf("\t\tin /usr/bin, /usr/local/bin, /opt/local/bin, /usr/pkg/bin, /opt/ooce/bin)\n");
    printf("\t-Q dir\tprocess the notices queued in dir (diablo and dreaderd start this)\n");
    printf("\t-C file\tdiablo.config to use\n");
    printf("\t-d[n]\tset debug [with optional level]\n");
    printf("\t-V\tprint version and exit\n");
    printf("Notices are read from the files named, or one from standard input.\n");
    exit(1);
}

int
main(int ac, char **av)
{
    int n;
    int nfiles = 0;
    char **files;

    /*
     * dnocem waits for its child processes (gpgv, dcancel), so it uses
     * the default SIGCHLD handling
     */
    signal(SIGCHLD, SIG_DFL);

    LoadDiabloConfig(ac, av);
    OpenLog("dnocem", LOG_PID|LOG_NDELAY);

    files = calloc(ac + 1, sizeof(char *));
    if (files == NULL) {
	fprintf(stderr, "dnocem: out of memory\n");
	exit(1);
    }
    for (n = 1; n < ac; ++n) {
	char *ptr = av[n];

	if (*ptr != '-' || ptr[1] == 0) {
	    files[nfiles++] = ptr;	/* "-" is standard input */
	    continue;
	}
	/* flags can be combined (-rhp); an argument may follow (-cfile) */
	if (ptr[1] != 'C' && strchr(ptr, 'C') != NULL &&
	    strcspn(ptr, "ckGQ") > strcspn(ptr, "C")) {
	    /* LoadDiabloConfig() sees -C only as the first letter */
	    fprintf(stderr, "dnocem: give -C on its own\n");
	    exit(1);
	}
	for (++ptr; *ptr; ) {
	    char opt = *ptr++;

	    switch(opt) {
	    case 'r':
		ReaderOpt = 1;
		break;
	    case 'h':
		HistoryOpt = 1;
		break;
	    case 'p':
		RefuseOpt = 1;
		break;
	    case 's':
		SpoolOpt = 1;
		break;
	    case 'n':
		DryRun = 1;
		break;
	    case 'v':
		VerboseOpt = isdigit((unsigned char)*ptr) ? strtol(ptr, &ptr, 10) : 1;
		break;
	    case 'd':
		if (isdigit((unsigned char)*ptr))
		    DebugOpt = strtol(ptr, &ptr, 10);
		else
		    ++DebugOpt;
		break;
	    case 'c':
	    case 'k':
	    case 'G':
	    case 'Q':
	    case 'C':
		if (*ptr == 0)
		    ptr = (n + 1 < ac) ? av[++n] : NULL;
		if (ptr == NULL || *ptr == 0) {
		    fprintf(stderr, "dnocem: -%c needs an argument\n", opt);
		    exit(1);
		}
		if (opt == 'c')
		    CtlPath = ptr;
		else if (opt == 'k')
		    KeyringPath = ptr;
		else if (opt == 'G')
		    GpgvPath = ptr;
		else if (opt == 'Q')
		    QueueDir = ptr;
		else
		    ConfigArg = ptr;	/* LoadDiabloConfig read it already */
		ptr += strlen(ptr);
		break;
	    case 'V':
		PrintVersion();
		break;
	    default:
		fprintf(stderr, "dnocem: illegal option: -%c\n", opt);
		Usage();
	    }
	}
    }
    if (ReaderOpt)
	RequireNativeOverview();
    ncmDebug("built with zlib %s (header %s)", zlibVersion(), ZLIB_VERSION);
    if (!ReaderOpt && !HistoryOpt && !RefuseOpt && !SpoolOpt) {
	fprintf(stderr, "dnocem: no action given (-r, -h, -p or -s)\n");
	Usage();
    }

    /*
     * Configuration: nocem.ctl, the keyring and gpgv must be there before
     * any notice is read.
     */
    CtlPath = xstrdup(CtlPath ? CtlPath : PatLibExpand("%s/nocem.ctl"));
    KeyringPath = xstrdup(KeyringPath ? KeyringPath : PatExpand("%s/pgp/ncmring.gpg"));
    if (KeyringPath[0] != '/') {
	/* gpgv looks for a relative --keyring in its GnuPG home, not here */
	char cwd[PATH_MAX];
	char *abs;
	size_t l;

	if (getcwd(cwd, sizeof(cwd)) == NULL) {
	    ncmLog(LOG_ERR, "cannot find the current directory for keyring %s: %s",
		KeyringPath, strerror(errno));
	    exit(1);
	}
	l = strlen(cwd) + strlen(KeyringPath) + 2;
	if ((abs = malloc(l)) == NULL) {
	    fprintf(stderr, "dnocem: out of memory\n");
	    exit(1);
	}
	snprintf(abs, l, "%s/%s", cwd, KeyringPath);
	KeyringPath = abs;
    }
    if (ReadCtl(CtlPath) < 0)
	exit(1);
    if (access(KeyringPath, R_OK) < 0) {
	ncmLog(LOG_ERR, "keyring %s is not readable: %s", KeyringPath, strerror(errno));
	exit(1);
    }
    if (GpgvPath == NULL && (GpgvPath = FindGpgv()) == NULL) {
	ncmLog(LOG_ERR, "no gpgv2, gpgv or gpgv1 found: give its path with -G");
	exit(1);
    }
    if (access(GpgvPath, X_OK) < 0) {
	ncmLog(LOG_ERR, "gpgv %s is not executable: %s", GpgvPath, strerror(errno));
	exit(1);
    }
    if (SpoolOpt) {
	DcancelPath = xstrdup(PatExpand("%s/dbin/dcancel"));
	if (access(DcancelPath, X_OK) < 0) {
	    ncmLog(LOG_ERR, "%s is not executable (needed for -s): %s",
		DcancelPath, strerror(errno));
	    exit(1);
	}
    }

    if (QueueDir != NULL) {
	if (nfiles > 0) {
	    fprintf(stderr, "dnocem: -Q takes no file\n");
	    Usage();
	}
	exit(QueueRun(QueueDir));
    }
    if (nfiles == 0)
	files[nfiles++] = "-";
    for (n = 0; n < nfiles; ++n) {
	FILE *fi;
	char *buf = NULL;
	size_t len = 0;
	char why[256];
	int isStdin = (strcmp(files[n], "-") == 0);

	fi = isStdin ? stdin : fopen(files[n], "r");
	if (fi == NULL) {
	    ncmLog(LOG_ERR, "cannot open %s: %s", files[n], strerror(errno));
	    ExitCode = 1;
	    continue;
	}
	if (ReadInput(fi, &buf, &len, why, sizeof(why)) < 0) {
	    ncmLog(LOG_NOTICE, "%s: %s", isStdin ? "standard input" : files[n], why);
	    if (strncmp(why, "read error", 10) == 0)
		ExitCode = 1;
	} else {
	    ProcessNotice(buf, len, isStdin ? "standard input" : files[n]);
	}
	free(buf);
	if (!isStdin)
	    fclose(fi);
    }
    if (HistoryIsOpen)
	HistoryClose();
    exit(ExitCode);
}

/*
 * ncmLog() - log a line (general log or syslog, as diablo.config says)
 *	      and print it on standard output.
 */
static void
ncmLog(int prio, const char *fmt, ...)
{
    char buf[4096];
    va_list va;

    va_start(va, fmt);
    vsnprintf(buf, sizeof(buf), fmt, va);
    va_end(va);
    logit(prio, "%s", buf);
    printf("%s\n", buf);
    fflush(stdout);
}

/*
 * ncmDebug() - with -d: a line on standard output about how an overview
 *		data file is read (for an admin, and in the e2e logs).
 */
static void
ncmDebug(const char *fmt, ...)
{
    va_list va;

    if (DebugOpt < 1)
	return;
    va_start(va, fmt);
    printf("dnocem debug: ");
    vprintf(fmt, va);
    printf("\n");
    va_end(va);
    fflush(stdout);
}

/*
 * safeCopy() - copy len bytes of src for a log line or a field: at most
 *		dsize - 1, control characters and blanks other than
 *		space replaced by '?'.
 */
static void
safeCopy(char *dst, size_t dsize, const char *src, size_t len)
{
    size_t i;

    if (dsize == 0)
	return;
    for (i = 0; i < len && i < dsize - 1; ++i) {
	unsigned char c = (unsigned char)src[i];

	dst[i] = (c < 0x20 || c == 0x7f) ? '?' : (char)c;
    }
    dst[i] = 0;
}

static char *
xstrdup(const char *s)
{
    char *r = strdup(s);

    if (r == NULL) {
	fprintf(stderr, "dnocem: out of memory\n");
	exit(1);
    }
    return(r);
}

static void *
xrealloc(void *p, size_t n)
{
    void *r = realloc(p, n);

    if (r == NULL) {
	fprintf(stderr, "dnocem: out of memory\n");
	exit(1);
    }
    return(r);
}

/*
 * ReadCtl() - read nocem.ctl, INN's format: "issuer:type[,type...]" per
 *	       line, '#' comments, "*" for any type.  Issuer and types are
 *	       compared ignoring case.  A line that cannot be parsed is
 *	       logged and skipped (as INN does).  Returns -1 if the file
 *	       cannot be read.
 */
static int
ReadCtl(const char *path)
{
    FILE *fi;
    char buf[1024];
    int lineNo = 0;
    int tooLong;

    if ((fi = fopen(path, "r")) == NULL) {
	ncmLog(LOG_ERR, "cannot open %s: %s", path, strerror(errno));
	return(-1);
    }
    while (ConfigGets(buf, sizeof(buf), fi, &tooLong) != NULL) {
	char *p = buf;
	char *e;
	char *colon;
	char *types;
	char *t;

	++lineNo;
	if (tooLong) {
	    ncmLog(LOG_ERR, "%s line %d is too long, skipped", path, lineNo);
	    continue;
	}
	while (*p == ' ' || *p == '\t')
	    ++p;
	e = p + strlen(p);
	while (e > p && isspace((unsigned char)e[-1]))
	    --e;
	*e = 0;
	if (*p == 0 || *p == '#')
	    continue;
	for (t = p; *t; ++t)
	    *t = tolower((unsigned char)*t);
	if ((colon = strchr(p, ':')) == NULL) {
	    ncmLog(LOG_ERR, "%s line %d: cannot parse \"%s\", the syntax is issuer:type",
		path, lineNo, p);
	    continue;
	}
	*colon = 0;
	e = colon;
	while (e > p && isspace((unsigned char)e[-1]))
	    *--e = 0;
	if (*p == 0) {
	    ncmLog(LOG_ERR, "%s line %d: no issuer", path, lineNo);
	    continue;
	}
	types = colon + 1;
	/* as INN: a second ':' ends the types */
	if ((t = strchr(types, ':')) != NULL)
	    *t = 0;
	for (t = strtok(types, ", \t"); t != NULL; t = strtok(NULL, ", \t")) {
	    Ctl = xrealloc(Ctl, (NCtl + 1) * sizeof(CtlEnt));
	    Ctl[NCtl].ce_Issuer = xstrdup(p);
	    Ctl[NCtl].ce_Type = xstrdup(t);
	    ++NCtl;
	}
    }
    if (ferror(fi)) {
	/* a part of the list would refuse (and -Q remove) the others' notices */
	ncmLog(LOG_ERR, "cannot read %s: %s", path, strerror(errno));
	fclose(fi);
	return(-1);
    }
    fclose(fi);
    if (NCtl == 0)
	ncmLog(LOG_NOTICE, "%s lists no issuer: every notice is refused", path);
    return(0);
}

/*
 * ReadInput() - read one article into memory, at most NocemMaxArt() bytes
 *		 (feedermaxartsize, see lib/nocem.c).
 *		 CR LF line ends become LF (and a CR at the very end goes);
 *		 an article with a NUL byte is refused.
 */
static int
ReadInput(FILE *fi, char **pbuf, size_t *plen, char *why, size_t whysz)
{
    char *buf = NULL;
    size_t len = 0;
    size_t cap = 0;
    size_t i;
    size_t o;
    long maxArt = NocemMaxArt();

    for (;;) {
	size_t r;

	if (len == cap) {
	    if (cap > (size_t)maxArt) {
		snprintf(why, whysz, "larger than %ld bytes (%s), not read",
		    maxArt, NocemMaxArtName());
		free(buf);
		return(-1);
	    }
	    cap = cap ? cap * 2 : 131072;
	    if (cap > (size_t)maxArt + 1)
		cap = (size_t)maxArt + 1;
	    buf = xrealloc(buf, cap + 1);
	}
	r = fread(buf + len, 1, cap - len, fi);
	if (r == 0)
	    break;
	len += r;
    }
    if (ferror(fi)) {
	snprintf(why, whysz, "read error: %s", strerror(errno));
	free(buf);
	return(-1);
    }
    if (len > (size_t)maxArt) {
	snprintf(why, whysz, "larger than %ld bytes (%s), not read",
	    maxArt, NocemMaxArtName());
	free(buf);
	return(-1);
    }
    if (buf == NULL)
	buf = xrealloc(NULL, 1);
    if (memchr(buf, 0, len) != NULL) {
	snprintf(why, whysz, "has a NUL byte, refused");
	free(buf);
	return(-1);
    }
    for (i = o = 0; i < len; ++i) {
	if (buf[i] == '\r' && (i + 1 == len || buf[i + 1] == '\n'))
	    continue;
	buf[o++] = buf[i];
    }
    buf[o] = 0;
    *pbuf = buf;
    *plen = o;
    return(0);
}

/*
 * Line helpers: lines of buf[0..len), without the '\n'.
 */
static int
nextLine(const char *buf, size_t len, size_t *pos, const char **line, size_t *llen)
{
    const char *nl;

    if (*pos >= len)
	return(0);
    *line = buf + *pos;
    nl = memchr(*line, '\n', len - *pos);
    if (nl == NULL) {
	*llen = len - *pos;
	*pos = len;
    } else {
	*llen = nl - *line;
	*pos += *llen + 1;
    }
    return(1);
}

/*
 * length of the line without its trailing white space: spaces, tabs and
 * CRs, which gpgv ignores at the end of each line of a clear-signed
 * block (OpenPGP cleartext signatures, RFC 4880 section 7.1; GnuPG drops
 * CRs too).  ReadInput() took the CR of each CR LF line end; a CR still
 * at the end of a line stood before that one.
 */
static size_t
trimLen(const char *l, size_t len)
{
    while (len > 0 && (l[len - 1] == ' ' || l[len - 1] == '\t' || l[len - 1] == '\r'))
	--len;
    return(len);
}

static int
lineIs(const char *l, size_t len, const char *what)
{
    size_t wl = strlen(what);

    len = trimLen(l, len);
    return(len == wl && memcmp(l, what, wl) == 0);
}

static int
linePrefix(const char *l, size_t len, const char *what)
{
    size_t wl = strlen(what);

    return(len >= wl && memcmp(l, what, wl) == 0);
}

#define BEGIN_SIGNED	"-----BEGIN PGP SIGNED MESSAGE-----"
#define BEGIN_SIG	"-----BEGIN PGP SIGNATURE-----"
#define END_SIG		"-----END PGP SIGNATURE-----"

/*
 * ParseNotice() - recognise a NoCeM notice and parse it.
 *
 *	Returns 1 for a notice that is wanted (nocem.ctl) and parsed, 0
 *	for one that is refused (why says why), with n filled as far as it
 *	got.  The signature is not checked here (CheckSignature()).
 *
 *	The pseudo headers and the Message-IDs come only from the text of
 *	the one clear-signed block of the body (between the armor headers
 *	after BEGIN PGP SIGNED MESSAGE and BEGIN PGP SIGNATURE), with the
 *	dash-escaping ("- ") undone and each line without its trailing
 *	white space (trimLen()): the text gpgv verifies.  The armor lines
 *	are read without it too, as gpgv reads them.  An article
 *	with more than one BEGIN PGP SIGNED MESSAGE line is refused.  So is
 *	a block whose armor headers are not all "Hash:" (GnuPG honours a
 *	"NotDashEscaped:" header, which would make its text differ from
 *	ours), or whose text has a line that starts with '-' but not "- ".
 */
static int
ParseNotice(char *buf, size_t len, Notice *n, char *why, size_t whysz)
{
    size_t pos = 0;
    size_t bodyOff = 0;
    const char *l;
    size_t ll;
    int inHeaders = 1;
    int haveBody = 0;
    int haveRefs = 0;
    int nSigned = 0;
    char subject[NCM_MAXVAL] = "";
    int i;
    int first;
    struct { const char *name; char *val; } pseudo[5];
    int seen[5] = { 0, 0, 0, 0, 0 };

    strcpy(n->n_ArtId, "<>");

    /*
     * The article's headers: Message-ID (for the log), Subject and
     * References.  As INN, only the first line of a header is read.
     */
    while (inHeaders && nextLine(buf, len, &pos, &l, &ll)) {
	if (ll == 0) {
	    inHeaders = 0;
	    haveBody = 1;
	    bodyOff = pos;
	    break;
	}
	if (l[0] == ' ' || l[0] == '\t')
	    continue;
	if (ll >= 11 && strncasecmp(l, "Message-ID:", 11) == 0) {
	    char tmp[MAXMSGIDLEN + 32];
	    const char *id;

	    safeCopy(tmp, sizeof(tmp), l + 11, ll - 11);
	    id = MsgId(tmp, NULL);
	    snprintf(n->n_ArtId, sizeof(n->n_ArtId), "%s", id);
	} else if (ll >= 8 && strncasecmp(l, "Subject:", 8) == 0) {
	    if (subject[0] == 0) {
		size_t s = 8;

		while (s < ll && (l[s] == ' ' || l[s] == '\t'))
		    ++s;
		safeCopy(subject, sizeof(subject), l + s, ll - s);
	    }
	} else if (ll >= 11 && strncasecmp(l, "References:", 11) == 0) {
	    haveRefs = 1;
	}
    }
    if (!haveBody) {
	snprintf(why, whysz, "no body");
	return(0);
    }

    /*
     * Exactly one clear-signed block in the body.
     */
    pos = bodyOff;
    while (nextLine(buf, len, &pos, &l, &ll)) {
	if (lineIs(l, ll, BEGIN_SIGNED)) {
	    if (nSigned++ == 0)
		n->n_BlockOff = l - buf;
	}
    }
    if (nSigned == 0) {
	snprintf(why, whysz, "not PGP-signed");
	return(0);
    }
    if (nSigned > 1) {
	snprintf(why, whysz, "%d clear-signed blocks, only one is accepted", nSigned);
	return(0);
    }

    /*
     * The block: armor headers (Hash: only), a blank line, the text,
     * BEGIN PGP SIGNATURE, the signature, END PGP SIGNATURE.
     */
    pos = n->n_BlockOff;
    nextLine(buf, len, &pos, &l, &ll);		/* BEGIN PGP SIGNED MESSAGE */
    for (i = 0; ; ++i) {
	if (!nextLine(buf, len, &pos, &l, &ll)) {
	    snprintf(why, whysz, "clear-signed block ends in its armor headers");
	    return(0);
	}
	if (trimLen(l, ll) == 0)
	    break;
	if (i >= NCM_MAXHASH || !linePrefix(l, ll, "Hash:")) {
	    char tmp[64];

	    safeCopy(tmp, sizeof(tmp), l, ll);
	    snprintf(why, whysz, "unsupported armor header in the clear-signed block: %s", tmp);
	    return(0);
	}
    }
    for (;;) {
	if (!nextLine(buf, len, &pos, &l, &ll)) {
	    snprintf(why, whysz, "clear-signed block without a signature");
	    return(0);
	}
	if (lineIs(l, ll, BEGIN_SIG))
	    break;
	if (l[0] == '-' && ll > 0) {
	    if (ll >= 2 && l[1] == ' ') {
		l += 2;
		ll -= 2;
	    } else {
		snprintf(why, whysz, "a line of the signed text starts with '-' but is not dash-escaped");
		return(0);
	    }
	}
	if (n->n_NLines % 256 == 0)
	    n->n_Lines = xrealloc(n->n_Lines, (n->n_NLines + 256) * sizeof(NcmLine));
	n->n_Lines[n->n_NLines].nl_Ptr = l;
	/* as gpgv reads it: "<id> \r" is "<id>", a line without a group */
	n->n_Lines[n->n_NLines].nl_Len = trimLen(l, ll);
	++n->n_NLines;
    }
    for (;;) {
	if (!nextLine(buf, len, &pos, &l, &ll)) {
	    snprintf(why, whysz, "clear-signed block without END PGP SIGNATURE");
	    return(0);
	}
	if (lineIs(l, ll, END_SIG))
	    break;
    }
    n->n_BlockLen = (l + ll) - (buf + n->n_BlockOff);

    /*
     * A NoCeM: @@BEGIN NCM HEADERS in the signed text, the Subject tag,
     * no References.
     */
    for (i = 0; i < n->n_NLines; ++i) {
	if (linePrefix(n->n_Lines[i].nl_Ptr, n->n_Lines[i].nl_Len, "@@BEGIN NCM HEADERS"))
	    break;
    }
    if (i == n->n_NLines) {
	snprintf(why, whysz, "not a NoCeM (no @@BEGIN NCM HEADERS in the signed text)");
	return(0);
    }
    if (!(subject[0] == '@' && subject[1] == '@' &&
	(isalnum((unsigned char)subject[2]) || subject[2] == '_'))) {
	snprintf(why, whysz, "missing tag in the Subject header field");
	return(0);
    }
    if (haveRefs) {
	snprintf(why, whysz, "has a References header field");
	return(0);
    }

    /*
     * Pseudo headers, up to @@BEGIN NCM BODY.
     */
    pseudo[0].name = "version";	pseudo[0].val = n->n_Version;
    pseudo[1].name = "issuer";	pseudo[1].val = n->n_Issuer;
    pseudo[2].name = "type";	pseudo[2].val = n->n_Type;
    pseudo[3].name = "action";	pseudo[3].val = n->n_Action;
    pseudo[4].name = "notice-id";	pseudo[4].val = n->n_NoticeId;
    for (++i; i < n->n_NLines; ++i) {
	const char *p = n->n_Lines[i].nl_Ptr;
	size_t pl = n->n_Lines[i].nl_Len;
	const char *colon;
	size_t kl;
	size_t vs;
	size_t ve;
	int k;

	if (linePrefix(p, pl, "@@BEGIN NCM BODY"))
	    break;
	if ((colon = memchr(p, ':', pl)) == NULL)
	    continue;
	kl = colon - p;
	while (kl > 0 && (p[kl - 1] == ' ' || p[kl - 1] == '\t'))
	    --kl;
	vs = colon - p + 1;
	while (vs < pl && (p[vs] == ' ' || p[vs] == '\t'))
	    ++vs;
	ve = trimLen(p, pl);
	if (ve < vs)
	    ve = vs;
	for (k = 0; k < 5; ++k) {
	    if (kl == strlen(pseudo[k].name) && strncasecmp(p, pseudo[k].name, kl) == 0)
		break;
	}
	if (k == 5)
	    continue;
	if (seen[k]++) {
	    snprintf(why, whysz, "%s pseudo header field given twice", pseudo[k].name);
	    return(0);
	}
	if (ve - vs >= NCM_MAXVAL) {
	    snprintf(why, whysz, "%s pseudo header field too long", pseudo[k].name);
	    return(0);
	}
	safeCopy(pseudo[k].val, NCM_MAXVAL, p + vs, ve - vs);
    }
    if (i == n->n_NLines) {
	snprintf(why, whysz, "no @@BEGIN NCM BODY in the signed text");
	return(0);
    }
    first = i + 1;
    for (i = 0; i < 5; ++i) {
	if (pseudo[i].val[0] == 0) {
	    snprintf(why, whysz, "missing %s pseudo header field", pseudo[i].name);
	    return(0);
	}
    }
    /* Version 0.9 or 0.9x, Action hide (INN's checks) */
    if (!(strncmp(n->n_Version, "0.9", 3) == 0 &&
	(n->n_Version[3] == 0 ||
	(isdigit((unsigned char)n->n_Version[3]) && n->n_Version[4] == 0)))) {
	snprintf(why, whysz, "version %s not supported", n->n_Version);
	return(0);
    }
    if (strcmp(n->n_Action, "hide") != 0) {
	snprintf(why, whysz, "action %s not supported", n->n_Action);
	return(0);
    }
    if (IssuerAddress(n->n_Issuer, n->n_IssuerAddr, sizeof(n->n_IssuerAddr)) < 0) {
	snprintf(why, whysz, "malformed Issuer %s", n->n_Issuer);
	return(0);
    }

    ParseIds(n, first);
    MergeIds(n);
    if (!WantNotice(n)) {
	snprintf(why, whysz, "unwanted notice %s by %s for %s (%d ids): not in nocem.ctl",
	    n->n_NoticeId, n->n_Issuer, n->n_Type, n->n_NIds);
	return(0);
    }
    return(1);
}

/*
 * addGroups() - add the groups of text (blanks or commas between them)
 *		 to id; invalid names are counted and skipped.
 */
static void
addGroups(Notice *n, NcmId *id, const char *p, size_t pl)
{
    size_t s = 0;

    while (s < pl) {
	size_t e;
	char g[MAXGNAME];

	while (s < pl && (p[s] == ' ' || p[s] == '\t' || p[s] == ','))
	    ++s;
	if (s >= pl)
	    break;
	for (e = s; e < pl && p[e] != ' ' && p[e] != '\t' && p[e] != ','; ++e)
	    ;
	if (e - s >= sizeof(g)) {
	    ++n->n_BadGroups;
	} else {
	    memcpy(g, p + s, e - s);
	    g[e - s] = 0;
	    if (ValidGroupName(g) < 0) {
		++n->n_BadGroups;
	    } else {
		if (id->ni_NGroups == id->ni_MaxGroups) {
		    id->ni_MaxGroups = id->ni_MaxGroups ? id->ni_MaxGroups * 2 : 4;
		    id->ni_Groups = xrealloc(id->ni_Groups, id->ni_MaxGroups * sizeof(char *));
		}
		id->ni_Groups[id->ni_NGroups++] = xstrdup(g);
	    }
	}
	s = e;
    }
}

/*
 * ParseIds() - the body of the notice, from line first of the signed text
 *		to @@END NCM BODY (or the end of the signed text).
 *
 *	As INN: "<msgid> group [group...]" (blanks or commas between the
 *	groups), a line that starts with a blank adds groups to the
 *	Message-ID before it, '#' starts a comment line, a line without a
 *	group after the Message-ID is skipped.  The continuation lines after
 *	such a line are ignored too: they add no groups to an earlier
 *	Message-ID.  A Message-ID must be one token "<...>" that lib's
 *	MsgId() takes whole (no blank, no '<' inside, at most MAXMSGIDLEN);
 *	one that is not is counted as skipped, and the continuation lines
 *	after it are ignored.
 */
static int
ParseIds(Notice *n, int first)
{
    int i;
    NcmId *cur = NULL;

    for (i = first; i < n->n_NLines; ++i) {
	const char *p = n->n_Lines[i].nl_Ptr;
	size_t pl = n->n_Lines[i].nl_Len;
	size_t e;
	size_t g;

	if (linePrefix(p, pl, "@@END NCM BODY"))
	    break;
	if (pl > 0 && p[0] == '#')
	    continue;
	for (e = 0; e < pl && p[e] != ' ' && p[e] != '\t'; ++e)
	    ;
	for (g = e; g < pl && (p[g] == ' ' || p[g] == '\t'); ++g)
	    ;
	if (g == e || g >= pl) {
	    /*
	     * no blank, or nothing after it: an empty line, or a line
	     * without a group, which is skipped with the continuation
	     * lines after it
	     */
	    if (e > 0)
		cur = NULL;
	    continue;
	}
	if (e == 0) {
	    if (cur != NULL)
		addGroups(n, cur, p + g, pl - g);
	    continue;
	}
	cur = NULL;
	{
	    char tmp[MAXMSGIDLEN + 1];
	    const char *ok;

	    if (e > MAXMSGIDLEN || p[0] != '<' || p[e - 1] != '>') {
		++n->n_Skipped;
		continue;
	    }
	    memcpy(tmp, p, e);
	    tmp[e] = 0;
	    ok = MsgId(tmp, NULL);
	    if (strcmp(ok, tmp) != 0) {
		++n->n_Skipped;
		continue;
	    }
	    if (n->n_NIds == n->n_MaxIds) {
		n->n_MaxIds = n->n_MaxIds ? n->n_MaxIds * 2 : 64;
		n->n_Ids = xrealloc(n->n_Ids, n->n_MaxIds * sizeof(NcmId));
	    }
	    cur = &n->n_Ids[n->n_NIds++];
	    bzero(cur, sizeof(*cur));
	    cur->ni_Id = xstrdup(tmp);
	    cur->ni_Hv = msgidhash(tmp);
	    addGroups(n, cur, p + g, pl - g);
	}
    }
    return(0);
}

static int
cmpId(const void *a, const void *b)
{
    return(strcmp(((const NcmId *)a)->ni_Id, ((const NcmId *)b)->ni_Id));
}

/*
 * MergeIds() - a Message-ID listed twice becomes one, with the groups of
 *		both.
 */
static void
MergeIds(Notice *n)
{
    int i;
    int o;

    if (n->n_NIds < 2)
	return;
    qsort(n->n_Ids, n->n_NIds, sizeof(NcmId), cmpId);
    for (i = 1, o = 0; i < n->n_NIds; ++i) {
	NcmId *d = &n->n_Ids[o];
	NcmId *s = &n->n_Ids[i];

	if (strcmp(d->ni_Id, s->ni_Id) == 0) {
	    int g;

	    for (g = 0; g < s->ni_NGroups; ++g) {
		if (d->ni_NGroups == d->ni_MaxGroups) {
		    d->ni_MaxGroups = d->ni_MaxGroups ? d->ni_MaxGroups * 2 : 4;
		    d->ni_Groups = xrealloc(d->ni_Groups, d->ni_MaxGroups * sizeof(char *));
		}
		d->ni_Groups[d->ni_NGroups++] = s->ni_Groups[g];
	    }
	    free(s->ni_Groups);
	    free(s->ni_Id);
	} else {
	    n->n_Ids[++o] = *s;
	}
    }
    n->n_NIds = o + 1;
}

/*
 * IssuerAddress() - the address of an Issuer pseudo header: the text
 *		     inside the last <...> when it has one ("Name
 *		     <address>"), else the whole value.  The address must
 *		     not be empty nor have a blank, '<' or '>' in it, and
 *		     nothing may follow the '>'.  Returns -1 if malformed.
 */
static int
IssuerAddress(const char *issuer, char *addr, size_t size)
{
    const char *lt = strrchr(issuer, '<');
    const char *s = issuer;
    size_t l = strlen(issuer);
    size_t i;

    if (lt != NULL) {
	const char *gt = strchr(lt, '>');

	if (gt == NULL || gt[1] != 0)
	    return(-1);
	s = lt + 1;
	l = gt - s;
    } else if (strchr(issuer, '>') != NULL) {
	return(-1);
    }
    if (l == 0 || l >= size)
	return(-1);
    for (i = 0; i < l; ++i) {
	if (s[i] == ' ' || s[i] == '\t' || s[i] == '<' || s[i] == '>')
	    return(-1);
    }
    memcpy(addr, s, l);
    addr[l] = 0;
    return(0);
}

/*
 * WantNotice() - is the notice's issuer and type in nocem.ctl?  The
 *		  issuer's address (IssuerAddress()) must equal the
 *		  nocem.ctl issuer, ignoring case
 *		  (INN takes a substring); the type likewise, or "*".
 */
static int
WantNotice(const Notice *n)
{
    int i;

    for (i = 0; i < NCtl; ++i) {
	if (strcasecmp(n->n_IssuerAddr, Ctl[i].ce_Issuer) != 0)
	    continue;
	if (strcmp(Ctl[i].ce_Type, "*") == 0 ||
	    strcasecmp(n->n_Type, Ctl[i].ce_Type) == 0)
	    return(1);
    }
    return(0);
}

/*
 * FindGpgv() - gpgv2, gpgv or gpgv1 in the usual binary directories, as
 *		pgpverify finds it.
 */
static const char *
FindGpgv(void)
{
    static const char *dirs[] = { "/usr/bin", "/usr/local/bin", "/opt/local/bin",
				  "/usr/pkg/bin", "/opt/ooce/bin", NULL };
    static const char *names[] = { "gpgv2", "gpgv", "gpgv1", NULL };
    static char path[PATH_MAX];
    int n;
    int d;

    for (n = 0; names[n]; ++n) {
	for (d = 0; dirs[d]; ++d) {
	    snprintf(path, sizeof(path), "%s/%s", dirs[d], names[n]);
	    if (access(path, X_OK) == 0)
		return(path);
	}
    }
    return(NULL);
}

/* the value of a hexadecimal digit */
static int
hexValue(int c)
{
    if (c >= '0' && c <= '9')
	return(c - '0');
    return(tolower(c) - 'a' + 10);
}

/*
 * UidAddress() - the address of the user id of a GOODSIG line (len
 *		  bytes), which gpgv writes with '%', control characters
 *		  and DEL as %XX: that is decoded first.  The address is the
 *		  text inside the user id's <...> ("Name (Comment)
 *		  <address>", the form gpg makes), or, with no '<' and no
 *		  '>', the whole user id without the white space around it
 *		  ("address").  A user id with more than one '<' or '>' has
 *		  none (gpg would take the first <...>, an Issuer the last),
 *		  nor has an address that is empty or holds a blank or
 *		  control character.  Returns 0 with the address in addr
 *		  (size bytes), -1 if none.
 */
static int
UidAddress(const char *uid, size_t len, char *addr, size_t size)
{
    char *u = xrealloc(NULL, len + 1);
    size_t ul = 0;
    size_t s;
    size_t e;
    size_t i;
    size_t lt = 0;
    size_t gt = 0;
    int nlt = 0;
    int ngt = 0;
    int r = -1;

    for (i = 0; i < len; ++i) {
	int c = (unsigned char)uid[i];

	if (c == '%' && i + 2 < len && isxdigit((unsigned char)uid[i + 1]) &&
	    isxdigit((unsigned char)uid[i + 2])) {
	    c = hexValue((unsigned char)uid[i + 1]) * 16 + hexValue((unsigned char)uid[i + 2]);
	    i += 2;
	}
	u[ul++] = (char)c;
    }
    s = 0;
    e = ul;
    while (s < e && isspace((unsigned char)u[s]))
	++s;
    while (e > s && isspace((unsigned char)u[e - 1]))
	--e;
    for (i = s; i < e; ++i) {
	if (u[i] == '<') {
	    lt = i;
	    ++nlt;
	} else if (u[i] == '>') {
	    gt = i;
	    ++ngt;
	}
    }
    if (nlt == 1 && ngt == 1 && lt < gt) {
	s = lt + 1;
	e = gt;
    } else if (nlt != 0 || ngt != 0) {
	e = s;
    }
    if (e > s && e - s < size) {
	for (i = s; i < e; ++i) {
	    unsigned char c = (unsigned char)u[i];

	    if (c <= ' ' || c == 0x7f)
		break;
	}
	if (i == e) {
	    memcpy(addr, u + s, e - s);
	    addr[e - s] = 0;
	    r = 0;
	}
    }
    free(u);
    return(r);
}

/*
 * CheckSignature() - verify the clear-signed block with
 *	"gpgv --status-fd=1 --keyring=<keyring> <file>", the block alone in
 *	a temporary file, gpgv started without a shell (RunProgramPipe())
 *	with HOME set to diablo's home as for pgpverify.
 *
 *	Good only if gpgv exits 0, says GOODSIG and the address of its user
 *	id (UidAddress()) is the notice's Issuer address, ignoring case, and
 *	no signature of the block is BADSIG, ERRSIG or of a missing key.
 *	gpgv's NODATA (no OpenPGP data: a block without a signature) with
 *	no GOODSIG refuses the notice too, whatever gpgv's exit status,
 *	instead of keeping it as for a gpgv failure.
 *	Returns 1 if good.  gpgv is waited for with WaitChild(): when its
 *	exit status cannot be had, the notice is not verified (an error, as
 *	when gpgv is killed).
 */
static int
CheckSignature(const char *buf, const Notice *n, char *why, size_t whysz)
{
    const char *tmpdir = getenv("TMPDIR");
    char tmpfile[PATH_MAX];
    char keyArg[PATH_MAX + 16];
    char homeEnv[PATH_MAX + 8];
    char *argv[7];
    char *env[2];
    int fds[3] = { -1, -1, -1 };
    int fd;
    pid_t pid;
    char *out = NULL;
    size_t outLen = 0;
    int status = 0;
    int waited;
    int waitErr = 0;
    int good = 0;
    int bad = 0;
    char badWhat[128] = "";
    char noData[128] = "";
    char goodUid[128] = "";
    char uidAddr[NCM_MAXVAL];
    size_t pos;
    const char *l;
    size_t ll;

    if (tmpdir == NULL || *tmpdir == 0)
	tmpdir = "/tmp";
    if (snprintf(tmpfile, sizeof(tmpfile), "%s/dnocem.XXXXXX", tmpdir) >= (int)sizeof(tmpfile)) {
	snprintf(why, whysz, "TMPDIR too long");
	return(0);
    }
    if ((fd = mkstemp(tmpfile)) < 0) {
	snprintf(why, whysz, "cannot make a temporary file in %s: %s", tmpdir, strerror(errno));
	ExitCode = 1;
	return(0);
    }
    if (WriteAll(fd, buf + n->n_BlockOff, n->n_BlockLen) < 0 ||
	WriteAll(fd, "\n", 1) < 0) {
	snprintf(why, whysz, "cannot write the temporary file: %s", strerror(errno));
	close(fd);
	unlink(tmpfile);
	ExitCode = 1;
	return(0);
    }
    /*
     * A failed close (EIO, a deferred NFS write error) can mean that the
     * file is empty or cut.  gpgv would say NODATA then, and the notice
     * would be refused for good: keep it for the next run instead.
     */
    if (close(fd) < 0) {
	snprintf(why, whysz, "cannot write the temporary file: %s", strerror(errno));
	unlink(tmpfile);
	ExitCode = 1;
	return(0);
    }

    snprintf(keyArg, sizeof(keyArg), "--keyring=%s", KeyringPath);
    snprintf(homeEnv, sizeof(homeEnv), "HOME=%s", NewsHome);
    argv[0] = (char *)GpgvPath;
    argv[1] = "gpgv";
    argv[2] = "--status-fd=1";
    argv[3] = keyArg;
    argv[4] = tmpfile;
    argv[5] = NULL;
    env[0] = homeEnv;
    env[1] = NULL;

    pid = RunProgramPipe(fds, RPF_STDIN, argv, env);
    if (pid <= 0) {
	snprintf(why, whysz, "cannot start %s: %s", GpgvPath, strerror(errno));
	unlink(tmpfile);
	ExitCode = 1;
	return(0);
    }
    out = xrealloc(NULL, NCM_MAXSTATUS + 1);
    for (;;) {
	ssize_t r;
	char drain[4096];

	/* past the limit the rest is read and dropped, so gpgv can end */
	if (outLen == NCM_MAXSTATUS)
	    r = read(fds[0], drain, sizeof(drain));
	else
	    r = read(fds[0], out + outLen, NCM_MAXSTATUS - outLen);
	if (r < 0 && errno == EINTR)
	    continue;
	if (r <= 0)
	    break;
	if (outLen < NCM_MAXSTATUS)
	    outLen += r;
    }
    close(fds[0]);
    if ((waited = WaitChild(pid, &status)) < 0)
	waitErr = errno;
    if (DebugOpt < 2)
	unlink(tmpfile);

    /*
     * [GNUPG:] GOODSIG <keyid> <user id>
     * [GNUPG:] BADSIG <keyid> <user id>, ERRSIG ..., NO_PUBKEY <keyid>
     * [GNUPG:] NODATA <what>: no (more) OpenPGP data in the block
     */
    pos = 0;
    if (outLen == NCM_MAXSTATUS) {
	/* its last line may be cut: none is used */
	bad = 1;
	snprintf(badWhat, sizeof(badWhat), "gpgv output too long");
	outLen = 0;
    }
    while (out != NULL && nextLine(out, outLen, &pos, &l, &ll)) {
	if (DebugOpt) {
	    char tmp[256];

	    safeCopy(tmp, sizeof(tmp), l, ll);
	    printf(">> %s\n", tmp);
	}
	if (linePrefix(l, ll, "[GNUPG:] GOODSIG ")) {
	    const char *uid = memchr(l + 17, ' ', ll - 17);

	    if (uid != NULL) {
		size_t ul = ll - (uid + 1 - l);

		if (UidAddress(uid + 1, ul, uidAddr, sizeof(uidAddr)) == 0 &&
		    strcasecmp(uidAddr, n->n_IssuerAddr) == 0)
		    good = 1;
		else
		    safeCopy(goodUid, sizeof(goodUid), uid + 1, ul);
	    }
	} else if (linePrefix(l, ll, "[GNUPG:] BADSIG ") ||
		   linePrefix(l, ll, "[GNUPG:] ERRSIG ") ||
		   linePrefix(l, ll, "[GNUPG:] NO_PUBKEY ") ||
		   linePrefix(l, ll, "[GNUPG:] EXPKEYSIG ") ||
		   linePrefix(l, ll, "[GNUPG:] REVKEYSIG ") ||
		   linePrefix(l, ll, "[GNUPG:] EXPSIG ") ||
		   linePrefix(l, ll, "[GNUPG:] BADARMOR") ||
		   linePrefix(l, ll, "[GNUPG:] UNEXPECTED")) {
	    if (!bad)
		safeCopy(badWhat, sizeof(badWhat), l + 9, ll - 9);
	    bad = 1;
	} else if (linePrefix(l, ll, "[GNUPG:] NODATA") && !noData[0]) {
	    safeCopy(noData, sizeof(noData), l + 9, ll - 9);
	}
    }
    free(out);

    /*
     * gpgv's exit status is part of the verdict: without it the notice
     * is not verified, an error (-Q keeps the notice)
     */
    if (waited < 0) {
	snprintf(why, whysz, "cannot get the exit status of %s: %s",
	    GpgvPath, strerror(waitErr));
	ExitCode = 1;
	return(0);
    }
    if (WIFEXITED(status) && WEXITSTATUS(status) == 9 && !good && !bad) {
	snprintf(why, whysz, "cannot run %s", GpgvPath);
	ExitCode = 1;
	return(0);
    }
    if (bad) {
	snprintf(why, whysz, "signature not good: %s", badWhat);
	return(0);
    }
    /*
     * gpgv killed, or failing (not 0 or 1) without saying anything about
     * a signature: not the notice's fault, an error (-Q keeps the notice)
     */
    if (WIFSIGNALED(status)) {
	snprintf(why, whysz, "%s killed by signal %d", GpgvPath, WTERMSIG(status));
	ExitCode = 1;
	return(0);
    }
    /*
     * NODATA and no other signature status: the block holds no
     * signature (a blank armor, or base64 or text that is no OpenPGP
     * packet; gpgv exits 2), the notice's fault: refused.  gpgv also
     * says NODATA next to the status of a signature whose armor has no
     * CRC line: then that status and the exit status decide, as before.
     */
    if (!good && !goodUid[0] && noData[0]) {
	snprintf(why, whysz, "no signature: %s", noData);
	return(0);
    }
    if (!good && !goodUid[0] &&
	(!WIFEXITED(status) || (WEXITSTATUS(status) != 0 && WEXITSTATUS(status) != 1))) {
	snprintf(why, whysz, "%s exit status %d without a signature status",
	    GpgvPath, WIFEXITED(status) ? WEXITSTATUS(status) : -1);
	ExitCode = 1;
	return(0);
    }
    if (!good && goodUid[0]) {
	snprintf(why, whysz, "signed by %s instead of %s", goodUid, n->n_IssuerAddr);
	return(0);
    }
    if (!good) {
	snprintf(why, whysz, "no good signature (gpgv exit status %d)",
	    WIFEXITED(status) ? WEXITSTATUS(status) : -1);
	return(0);
    }
    if (!WIFEXITED(status) || WEXITSTATUS(status) != 0) {
	snprintf(why, whysz, "gpgv exit status %d",
	    WIFEXITED(status) ? WEXITSTATUS(status) : -1);
	return(0);
    }
    return(1);
}

static void
FreeNotice(Notice *n)
{
    int i;
    int g;

    for (i = 0; i < n->n_NIds; ++i) {
	for (g = 0; g < n->n_Ids[i].ni_NGroups; ++g)
	    free(n->n_Ids[i].ni_Groups[g]);
	free(n->n_Ids[i].ni_Groups);
	for (g = 0; g < n->n_Ids[i].ni_NDone; ++g)
	    free(n->n_Ids[i].ni_Done[g]);
	free(n->n_Ids[i].ni_Done);
	free(n->n_Ids[i].ni_Id);
    }
    free(n->n_Ids);
    free(n->n_Lines);
    bzero(n, sizeof(*n));
}

/*
 * ProcessNotice() - one article: recognise, check, act, log one line.
 */
static void
ProcessNotice(char *buf, size_t len, const char *source)
{
    Notice n;
    NcmStats st;
    char why[1024];
    char line[2048];
    size_t l;

    bzero(&n, sizeof(n));
    bzero(&st, sizeof(st));
    if (!ParseNotice(buf, len, &n, why, sizeof(why))) {
	/* the article is named by its Message-ID, by the file without one */
	if (strcmp(n.n_ArtId, "<>") == 0)
	    ncmLog(LOG_NOTICE, "%s: no Message-ID: %s", source, why);
	else
	    ncmLog(LOG_NOTICE, "article %s: %s", n.n_ArtId, why);
	FreeNotice(&n);
	return;
    }
    {
	int saved = ExitCode;
	int ok;

	ExitCode = 0;
	ok = CheckSignature(buf, &n, why, sizeof(why));
	if (!ok && ExitCode) {
	    /* gpgv or its file failed: no verdict on the notice */
	    ncmLog(LOG_ERR, "article %s: notice %s by %s for %s not checked: %s",
		n.n_ArtId, n.n_NoticeId, n.n_Issuer, n.n_Type, why);
	} else if (!ok) {
	    ncmLog(LOG_NOTICE, "article %s: notice %s by %s for %s refused: %s",
		n.n_ArtId, n.n_NoticeId, n.n_Issuer, n.n_Type, why);
	}
	ExitCode |= saved;
	if (!ok) {
	    FreeNotice(&n);
	    return;
	}
    }

    if (HistoryOpt || RefuseOpt || SpoolOpt)
	FeederActions(&n, &st);
    if (ReaderOpt)
	ReaderActions(&n, &st);

    l = snprintf(line, sizeof(line), "%sarticle %s: notice %s by %s for %s: %d ids, %d skipped",
	DryRun ? "dry run: " : "", n.n_ArtId, n.n_NoticeId, n.n_Issuer, n.n_Type,
	n.n_NIds, n.n_Skipped);
    if (n.n_BadGroups && l < sizeof(line))
	l += snprintf(line + l, sizeof(line) - l, ", %d invalid groups", n.n_BadGroups);
    if (ReaderOpt && l < sizeof(line))
	l += snprintf(line + l, sizeof(line) - l,
	    "; reader: %d cancelled (%d in the groups named, %d by Xref number, %d by scan of other groups), "
	    "%d not found, %d other Message-ID, %d unverified, %d groups not here, %d other groups not here, "
	    "%d cancelled before%s",
	    st.rd_Cancelled, st.rd_Named, st.rd_ByXref, st.rd_ByScan,
	    st.rd_NotFound, st.rd_Collision, st.rd_Unverified,
	    st.rd_NoGroup, st.rd_OtherNoGroup, st.rd_Already, st.rd_Errors ? ", errors" : "");
    if ((HistoryOpt || RefuseOpt) && l < sizeof(line))
	l += snprintf(line + l, sizeof(line) - l,
	    "; history: %d expired, %d not in history, %d refused ahead%s",
	    st.hi_Expired, st.hi_Missing, st.hi_Refused, st.hi_Errors ? ", errors" : "");
    if (SpoolOpt && l < sizeof(line))
	l += snprintf(line + l, sizeof(line) - l, "; spool: %d to dcancel -s", st.sp_Handed);
    if (st.sp_Failed && l < sizeof(line)) {
	if (st.sp_Status > 0)
	    l += snprintf(line + l, sizeof(line) - l, ", which failed (exit %d)", st.sp_Status);
	else
	    l += snprintf(line + l, sizeof(line) - l, ", which failed");
    }
    ncmLog((st.rd_Errors || st.hi_Errors || st.sp_Failed) ? LOG_ERR : LOG_NOTICE, "%s", line);
    FreeNotice(&n);
}

/*
 * FeederActions() - -h, -p and -s for each Message-ID (the groups play
 *		     no part): -h marks the history entry expired
 *		     (HistoryExpire(), as dcancel -h); -p adds an expired
 *		     entry for a Message-ID not in the history (HistoryAdd(),
 *		     the entry diablo itself adds for an article it rejects:
 *		     iter -1, no location, gmt now), so diablo refuses the
 *		     article when it is offered, until dhisexpire drops the
 *		     entry after "remember" days; -s hands the Message-IDs
 *		     whose entry has a spool location to dcancel -s.
 *		     -h can wait for a dhisexpire, so the Message-IDs not in
 *		     the history come first: -p for them does not wait.
 */
static void
FeederActions(Notice *n, NcmStats *st)
{
    int i;
    int k;
    char *known = NULL;		/* -h: those in the history, for the second pass */
    char **spool = NULL;
    int nspool = 0;

    if (!HistoryIsOpen) {
	struct stat sb;
	const char *path = PatDbExpand(DHistoryPat);

	/* HistoryOpen() would make a new history (a reader-only host) */
	if (stat(path, &sb) < 0) {
	    ncmLog(LOG_ERR, "no history %s: %s", path, strerror(errno));
	    ++st->hi_Errors;
	    ExitCode = 1;
	    return;
	}
	HistoryOpen(NULL, DryRun ? HGF_READONLY : 0);
	HistoryIsOpen = 1;
    }
    if (HistoryOpt && !DryRun && n->n_NIds > 0)
	known = xrealloc(NULL, n->n_NIds);
    for (k = 0; k < (known ? 2 : 1) * n->n_NIds; ++k) {
	const char *id;
	History h = { 0 };
	int found;

	i = k % n->n_NIds;
	id = n->n_Ids[i].ni_Id;
	if (known && k < n->n_NIds) {
	    if ((known[i] = (HistoryLookup(id, &h) == 0)))
		continue;
	} else if (known && !known[i]) {
	    continue;
	}
	if (DryRun || !HistoryOpt) {
	    found = (HistoryLookup(id, &h) == 0);
	    if (found && HistoryOpt) {
		++st->hi_Expired;
		if (VerboseOpt)
		    printf("would expire history entry: %s\n", id);
	    }
	} else if (!known[i]) {
	    found = 0;
	} else {
	    int r = HistoryExpire(id, &h, 0);

	    if (r < 0) {
		ncmLog(LOG_ERR, "cannot update the history entry of %s: %s", id, strerror(errno));
		++st->hi_Errors;
		ExitCode = 1;
		continue;
	    }
	    found = (r == 1);
	    if (found) {
		++st->hi_Expired;
		if (VerboseOpt)
		    printf("expired history entry: %s\n", id);
	    }
	}
	if (!found) {
	    ++st->hi_Missing;
	    if (RefuseOpt) {
		if (DryRun) {
		    ++st->hi_Refused;
		    if (VerboseOpt)
			printf("would add an expired history entry: %s\n", id);
		} else {
		    int r;

		    bzero(&h, sizeof(h));
		    h.hv = msgidhash(id);
		    h.gmt = time(NULL) / 60;
		    h.iter = (uint16)-1;
		    h.exp = EXPF_EXPIRED;
		    r = HistoryAdd(id, &h);
		    if (r == RCOK) {
			++st->hi_Refused;
			if (VerboseOpt)
			    printf("added an expired history entry: %s\n", id);
		    } else if (r == RCALREADY) {
			/*
			 * it came in meanwhile: as found above, so that -s
			 * gets it too when it has a spool location
			 */
			--st->hi_Missing;
			if (known && k < n->n_NIds) {
			    known[i] = 1;	/* -h in the second pass */
			    continue;
			}
			if (HistoryOpt) {
			    int r2 = HistoryExpire(id, &h, 0);

			    if (r2 < 0) {
				/* as for the first try above; no spool step */
				ncmLog(LOG_ERR, "cannot update the history entry of %s: %s",
				    id, strerror(errno));
				++st->hi_Errors;
				ExitCode = 1;
			    } else if (r2 == 1) {
				found = 1;
				++st->hi_Expired;
				if (VerboseOpt)
				    printf("expired history entry: %s\n", id);
			    }
			} else {
			    found = (HistoryLookup(id, &h) == 0);
			}
		    } else {
			ncmLog(LOG_ERR, "cannot add a history entry for %s", id);
			++st->hi_Errors;
			ExitCode = 1;
		    }
		}
	    }
	    if (!found)
		continue;
	}
	if (SpoolOpt && h.iter != (uint16)-1 && h.bsize > 0) {
	    if (DryRun) {
		if (VerboseOpt)
		    printf("would remove from the spool: %s\n", id);
		++st->sp_Handed;
	    } else {
		spool = xrealloc(spool, (nspool + 1) * sizeof(char *));
		spool[nspool++] = n->n_Ids[i].ni_Id;
	    }
	}
    }
    if (nspool > 0 && SpoolRemove(spool, nspool, &st->sp_Handed, &st->sp_Status) < 0)
	st->sp_Failed = 1;
    free(spool);
    free(known);
}

/*
 * SpoolRemove() - run "dcancel -s" (diablo's home dbin/dcancel, with -C
 *		   if dnocem got one) with the Message-IDs on its standard
 *		   input; its output goes to dnocem's.  Returns 0 if it
 *		   exited 0, or with -h 2 (it left articles in the spool,
 *		   see below).  *handed is set to the number of Message-IDs
 *		   written to its input (0 if it was not started), *status
 *		   to its exit status (-1 if it was not started, did not
 *		   exit, or its status could not be had: a failure too).
 */
static int
SpoolRemove(char **ids, int nids, int *handed, int *status)
{
    int pfd[2];
    pid_t pid;
    int wstatus = 0;
    int i;
    char *argv[5];
    int ac = 0;

    argv[ac++] = "dcancel";
    argv[ac++] = "-s";
    if (ConfigArg != NULL) {
	argv[ac++] = "-C";
	argv[ac++] = (char *)ConfigArg;
    }
    argv[ac] = NULL;

    *handed = 0;
    *status = -1;
    if (pipe(pfd) < 0) {
	ncmLog(LOG_ERR, "dcancel -s: pipe: %s", strerror(errno));
	ExitCode = 1;
	return(-1);
    }
    fflush(stdout);
    fflush(stderr);
    if ((pid = fork()) == 0) {
	dup2(pfd[0], 0);
	close(pfd[0]);
	close(pfd[1]);
	execv(DcancelPath, argv);
	_exit(127);
    }
    close(pfd[0]);
    if (pid < 0) {
	close(pfd[1]);
	ncmLog(LOG_ERR, "dcancel -s: fork: %s", strerror(errno));
	ExitCode = 1;
	return(-1);
    }
    {
	void (*osig)(int) = signal(SIGPIPE, SIG_IGN);

	for (i = 0; i < nids; ++i) {
	    if (WriteAll(pfd[1], ids[i], strlen(ids[i])) < 0 ||
		WriteAll(pfd[1], "\n", 1) < 0)
		break;
	}
	close(pfd[1]);
	signal(SIGPIPE, osig);
	*handed = i;
    }
    if (WaitChild(pid, &wstatus) < 0) {
	ncmLog(LOG_ERR, "%s -s: cannot get its exit status: %s", DcancelPath,
	    strerror(errno));
	ExitCode = 1;
	return(-1);
    }
    if (WIFEXITED(wstatus))
	*status = WEXITSTATUS(wstatus);
    if (*status == 2 && HistoryOpt) {
	/*
	 * No error, but dcancel left at least one spool file as it was:
	 * diablo still writes to it, or a kept article would have moved in
	 * it, and queued feeds hold its offset.  For the second, trying again
	 * helps only once the articles after it are gone.
	 * FeederActions() has expired the history entries of all these
	 * Message-IDs, so diablo serves none of the articles (a copy queued
	 * for another server may still be sent), and dexpire removes them
	 * with their spool directory: done.  Without -h (by hand only, diablo
	 * gives -h with -s) they would still be served: an error, below.
	 */
	ncmLog(LOG_NOTICE, "%s -s left one or more articles in the spool until they expire there",
	    DcancelPath);
	return(0);
    }
    if (*status != 0) {
	ncmLog(LOG_ERR, "%s -s exited with status %d", DcancelPath, *status);
	ExitCode = 1;
	return(-1);
    }
    return(0);
}

/*
 * WaitChild() - wait for the child pid to end, again after EINTR.
 *		 Returns 0 with its wait status in *wstatus, or -1 with
 *		 errno set when waitpid() gives no status for it.
 *		 *wstatus is not to be used then.  main() sets the default
 *		 SIGCHLD handling, so the system keeps a child's status
 *		 until it is waited for.
 */
static int
WaitChild(pid_t pid, int *wstatus)
{
    pid_t r;

    while ((r = waitpid(pid, wstatus, 0)) < 0 && errno == EINTR)
	;
    if (r == pid)
	return(0);
    if (r >= 0)
	errno = ECHILD;
    return(-1);
}

static int
cmpPair(const void *a, const void *b)
{
    const NcmPair *pa = a;
    const NcmPair *pb = b;
    int r = strcmp(pa->np_Group, pb->np_Group);

    if (r == 0)
	r = pa->np_Idx - pb->np_Idx;
    return(r);
}

/*
 * ReaderActions() - -r: hide each Message-ID in every group of this reader
 *		     its article is in.
 *
 *	Phase 1: one pass over the overview index of each group the notice
 *	names, for all the Message-IDs named for it (ReaderGroup()).  When
 *	a record is confirmed (its Message-ID: header holds the Message-ID),
 *	the other groups of the article are taken from that same header
 *	(FollowOtherGroups()): each group:number of its Xref: is checked at
 *	that number and cancelled there if it is the article; a group whose
 *	slot is not the article, and a group of its Newsgroups: that the
 *	Xref does not list (all of them without an Xref), go to phase 2.
 *	Phase 2: one pass over the index of each such group, for all the
 *	Message-IDs queued for it.  Groups are not followed further in
 *	phase 2.  A group where a Message-ID was cancelled is not looked at
 *	again for it.
 */
static void
ReaderActions(Notice *n, NcmStats *st)
{
    NcmPair *pairs = NULL;
    NcmPair *p2 = NULL;
    int np = 0;
    int np2 = 0;
    int i;
    int g;

    if (KDBActive == NULL &&
	(KDBActive = KPDBOpen(PatDbExpand(ReaderDActivePat), O_RDWR)) == NULL) {
	ncmLog(LOG_ERR, "cannot open the reader active file %s: %s",
	    PatDbExpand(ReaderDActivePat), strerror(errno));
	++st->rd_Errors;
	ExitCode = 1;
	return;
    }
    for (i = 0; i < n->n_NIds; ++i) {
	for (g = 0; g < n->n_Ids[i].ni_NGroups; ++g) {
	    if (np % 256 == 0)
		pairs = xrealloc(pairs, (np + 256) * sizeof(NcmPair));
	    pairs[np].np_Group = n->n_Ids[i].ni_Groups[g];
	    pairs[np].np_Idx = i;
	    pairs[np].np_Found = 0;
	    ++np;
	}
    }
    RunGroups(n, pairs, np, 1, &p2, &np2, st);
    RunGroups(n, p2, np2, 2, NULL, NULL, st);
    for (i = 0; i < np2; ++i)
	free((char *)p2[i].np_Group);
    free(p2);
    free(pairs);
}

/*
 * RunGroups() - sort the (group, Message-ID) pairs by group, drop the
 *		 doubles, and run ReaderGroup() once per group.
 *
 *	The doubles are moved behind the pairs kept, not overwritten: all
 *	np entries stay in pairs[], each with its own np_Group.  The caller
 *	frees the strings of phase 2 (each queuePhase2() made one) over its
 *	own count, so each is freed once; in phase 1 they are the notice's.
 */
static void
RunGroups(Notice *n, NcmPair *pairs, int np, int phase, NcmPair **p2, int *np2, NcmStats *st)
{
    int i;
    int g;
    int o;

    if (np == 0)
	return;
    qsort(pairs, np, sizeof(NcmPair), cmpPair);
    /* a group named twice for a Message-ID counts once */
    for (i = 1, o = 0; i < np; ++i) {
	NcmPair keep;

	if (strcmp(pairs[i].np_Group, pairs[o].np_Group) == 0 &&
	    pairs[i].np_Idx == pairs[o].np_Idx)
	    continue;
	/* swapped: a double at o goes to i, after the kept ones */
	++o;
	keep = pairs[i];
	pairs[i] = pairs[o];
	pairs[o] = keep;
    }
    np = o + 1;
    for (i = 0; i < np; i = g) {
	for (g = i + 1; g < np && strcmp(pairs[g].np_Group, pairs[i].np_Group) == 0; ++g)
	    ;
	ReaderGroup(n, pairs + i, g - i, phase, p2, np2, st);
    }
}

static int
IdDone(const NcmId *id, const char *group)
{
    int i;

    for (i = 0; i < id->ni_NDone; ++i) {
	if (strcmp(id->ni_Done[i], group) == 0)
	    return(1);
    }
    return(0);
}

static void
IdMarkDone(NcmId *id, const char *group)
{
    if (IdDone(id, group))
	return;
    id->ni_Done = xrealloc(id->ni_Done, (id->ni_NDone + 1) * sizeof(char *));
    id->ni_Done[id->ni_NDone++] = xstrdup(group);
}

/* queue (group, idx) for phase 2 */
static void
queuePhase2(NcmPair **p2, int *np2, const char *group, int idx)
{
    if (*np2 % 64 == 0)
	*p2 = xrealloc(*p2, (*np2 + 64) * sizeof(NcmPair));
    (*p2)[*np2].np_Group = xstrdup(group);
    (*p2)[*np2].np_Idx = idx;
    (*p2)[*np2].np_Found = 0;
    ++*np2;
}

/* a group name from an article's header: ValidGroupName(), shorter than MAXGNAME */
static int
headerGroup(const char *p, size_t len, char *g, size_t gsize)
{
    if (len == 0 || len >= gsize || len >= MAXGNAME)
	return(0);
    memcpy(g, p, len);
    g[len] = 0;
    return(ValidGroupName(g) == 0);
}

/*
 * FollowOtherGroups() - the groups of a confirmed article besides the one
 *			 it was found in, from its stored header.
 *
 *	xref is the value of its last Xref: header (NULL if none): the first
 *	word is the server name (taken as a group:number word if it has a
 *	':', as dreaderd writes "Xref:  group:number" with an empty xref
 *	host), then group:number words, separated by any white space (RFC
 *	5536 3.2.14).  A group not yet done for the
 *	Message-ID, and in the active file, is checked at that number: the
 *	slot must hold that article number (OA_ARTNOEQ), the Message-ID's
 *	hash, and a header with the Message-ID (OverMsgIdCheck()); then it
 *	is cancelled there.  Otherwise (an Xref written by another server,
 *	whose numbers are not ours) the group goes to phase 2.  ngroups is
 *	the value of its last Newsgroups: header: a group of it that the
 *	Xref does not list goes to phase 2.  The names and numbers come from
 *	the article: a name must pass ValidGroupName(), a number must be a
 *	whole decimal number from 1 that strtoll() takes without ERANGE, and
 *	at most NCM_MAXFOLLOW groups are taken from each of the two headers.
 *	A slot whose header cannot be read is left alone (a scan would meet
 *	the same record).
 */
static void
FollowOtherGroups(Notice *n, int idx, char *xref, char *ngroups, NcmPair **p2, int *np2, NcmStats *st)
{
    NcmId *id = &n->n_Ids[idx];
    char **seen = NULL;		/* the groups of the Xref */
    int nseen = 0;
    int followed;
    char *p;
    int first = 1;
    int i;

    for (p = xref; p != NULL && *p; ) {
	char g[MAXGNAME];
	char *w;
	char *colon;
	char *end;
	size_t wl;
	artno_t num;
	const char *rec;
	int recLen;
	int iter;
	NcmOver ov;
	int r;

	while (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n')
	    ++p;
	if (*p == 0)
	    break;
	for (w = p; *p && *p != ' ' && *p != '\t' && *p != '\r' && *p != '\n'; ++p)
	    ;
	wl = p - w;
	if (first) {
	    first = 0;
	    if (memchr(w, ':', wl) == NULL)
		continue;	/* the server name (an empty one is left out) */
	}
	if ((colon = memchr(w, ':', wl)) == NULL ||
	    !headerGroup(w, colon - w, g, sizeof(g)))
	    continue;
	if (colon + 1 == w + wl || !isdigit((unsigned char)colon[1]))
	    continue;
	errno = 0;
	num = strtoll(colon + 1, &end, 10);
	if (errno == ERANGE || end != w + wl || num < 1)
	    continue;
	for (i = 0; i < nseen; ++i) {
	    if (strcmp(seen[i], g) == 0)
		break;
	}
	if (i < nseen)
	    continue;		/* the first word of a group counts */
	if (nseen >= NCM_MAXFOLLOW)
	    break;
	seen = xrealloc(seen, (nseen + 1) * sizeof(char *));
	seen[nseen++] = xstrdup(g);
	if (IdDone(id, g))
	    continue;
	if ((rec = KPDBReadRecord(KDBActive, g, KP_LOCK_RO, &recLen)) == NULL) {
	    ++st->rd_OtherNoGroup;
	    if (VerboseOpt)
		printf("Xref group %s of %s is not in the active file\n", g, id->ni_Id);
	    continue;
	}
	iter = strtol(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
	KPDBUnlock(KDBActive, rec);
	if ((r = OverOpen(&ov, seen[nseen - 1], iter)) <= 0) {
	    if (r < 0) {
		++st->rd_Errors;
		ExitCode = 1;
	    }
	    continue;		/* no index: no article there */
	}
	{
	    const OverArt *oa = (const OverArt *)(ov.ov_Map + ov.ov_HeadSize +
		((num & 0x7FFFFFFFFFFFFFFFLL) % ov.ov_MaxArts) * sizeof(OverArt));
	    OverArt copy = *oa;
	    int c = OMC_OTHER;

	    /* a slot cancelled before (oa_ArtNo -1) is checked too */
	    int gone = (copy.oa_ArtNo == -1);

	    if ((OA_ARTNOEQ(num, copy.oa_ArtNo) || gone) &&
		copy.oa_MsgHash.h1 == id->ni_Hv.h1 && copy.oa_MsgHash.h2 == id->ni_Hv.h2) {
		c = OverMsgIdCheck(&ov, num, copy.oa_SeekPos, copy.oa_Bytes, id->ni_Id, NULL, NULL);
		if (c == OMC_OTHER)
		    ++st->rd_Collision;
		else if (c == OMC_UNKNOWN)
		    ++st->rd_Unverified;
		else if (c == OMC_ERROR) {
		    /* logged; the notice is kept for another run */
		    ++st->rd_Errors;
		    ExitCode = 1;
		}
	    }
	    if (c == OMC_MATCH && gone) {
		/* cancelled by an earlier run: done, not a new cancel */
		++st->rd_Already;
		IdMarkDone(id, g);
		if (VerboseOpt)
		    printf("%s:%lld %s was cancelled before (Xref)\n", g, (long long)num, id->ni_Id);
	    } else if (c == OMC_MATCH && (DryRun || CancelSlot(&ov, num, id->ni_Hv))) {
		++st->rd_Cancelled;
		++st->rd_ByXref;
		IdMarkDone(id, g);
		if (VerboseOpt)
		    printf("%s %s:%lld %s (Xref)\n", DryRun ? "would cancel" : "cancelled",
			g, (long long)num, id->ni_Id);
	    } else if (c != OMC_UNKNOWN && c != OMC_ERROR) {
		if (VerboseOpt)
		    printf("%s:%lld of the Xref of %s is not that article: %s goes to a scan\n",
			g, (long long)num, id->ni_Id, g);
		queuePhase2(p2, np2, g, idx);
	    }
	}
	OverClose(&ov);
    }

    followed = 0;
    for (p = ngroups; p != NULL && *p && followed < NCM_MAXFOLLOW; ) {
	char g[MAXGNAME];
	char *w;

	while (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n' || *p == ',')
	    ++p;
	if (*p == 0)
	    break;
	for (w = p; *p && *p != ' ' && *p != '\t' && *p != '\r' && *p != '\n' && *p != ','; ++p)
	    ;
	if (!headerGroup(w, p - w, g, sizeof(g)) || IdDone(id, g))
	    continue;
	for (i = 0; i < nseen; ++i) {
	    if (strcmp(seen[i], g) == 0)
		break;
	}
	if (i < nseen)
	    continue;		/* done by its Xref number above */
	++followed;
	if (VerboseOpt)
	    printf("Newsgroups group %s of %s goes to a scan\n", g, id->ni_Id);
	queuePhase2(p2, np2, g, idx);
    }
    for (i = 0; i < nseen; ++i)
	free(seen[i]);
    free(seen);
}

/*
 * ReaderGroup() - cancel the overview records of the Message-IDs of pairs
 *		   (all of one group) in that group.
 *
 *	As FindCanceledMsg() (dreaderd/group.c): NB and NE are read under
 *	the active record's read lock, which is let go before the index is
 *	walked, from NE down to NB (at most the index size).  The walk is
 *	one pass for all the Message-IDs of the group, looked up in a hash
 *	table of their msgidhash() values (as dgrpctl masscancel).  A
 *	record whose hash matches is cancelled only if the article's own
 *	Message-ID: header, kept in the overview data, is the Message-ID
 *	(OverMsgIdCheck()): one with another Message-ID (a hash collision)
 *	or whose header cannot be read is left alone.  The cancel is
 *	CancelOverArt()'s: oa_ArtNo -1 written under the index lock
 *	(CancelSlot()).  In phase 1 the first confirmed record of a
 *	Message-ID leads to its other groups (FollowOtherGroups()).
 */
static void
ReaderGroup(Notice *n, NcmPair *pairs, int np, int phase, NcmPair **p2, int *np2, NcmStats *st)
{
    const char *group = pairs[0].np_Group;
    const char *rec;
    int recLen;
    int iter;
    NcmOver ov;
    artno_t artBeg;
    artno_t artEnd;
    int hsize;
    int *head;
    int *next;
    int i;
    int r;
    int left = 0;

    /* done already (by an Xref number): not looked for again */
    for (i = 0; i < np; ++i) {
	if (IdDone(&n->n_Ids[pairs[i].np_Idx], group))
	    pairs[i].np_Found = 1;
	else
	    ++left;
    }
    if (left == 0)
	return;
    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL) {
	if (phase == 1)
	    ++st->rd_NoGroup;
	else
	    ++st->rd_OtherNoGroup;
	if (VerboseOpt)
	    printf("group %s is not in the active file\n", group);
	return;
    }
    iter = strtol(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    if ((r = OverOpen(&ov, group, iter)) <= 0) {
	if (r < 0) {
	    ++st->rd_Errors;
	    ExitCode = 1;
	}
	if (phase == 1)
	    st->rd_NotFound += left;
	return;
    }
    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL) {
	OverClose(&ov);
	if (phase == 1)
	    st->rd_NotFound += left;
	return;
    }
    artBeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL, 10);
    artEnd = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    if (artEnd - artBeg > ov.ov_MaxArts)
	artBeg = artEnd - ov.ov_MaxArts;

    for (hsize = 16; hsize < np * 2; hsize <<= 1)
	;
    head = malloc(hsize * sizeof(int));
    next = malloc(np * sizeof(int));
    if (head == NULL || next == NULL) {
	fprintf(stderr, "dnocem: out of memory\n");
	exit(1);
    }
    for (i = 0; i < hsize; ++i)
	head[i] = -1;
    for (i = 0; i < np; ++i) {
	hash_t hv = n->n_Ids[pairs[i].np_Idx].ni_Hv;
	int b = (int)(((uint32)hv.h1 ^ (uint32)hv.h2) & (uint32)(hsize - 1));

	next[i] = -1;
	if (pairs[i].np_Found)
	    continue;
	next[i] = head[b];
	head[b] = i;
    }

    for (; artEnd >= artBeg && artEnd >= 0; --artEnd) {
	const OverArt *oa = (const OverArt *)(ov.ov_Map + ov.ov_HeadSize +
	    ((artEnd & 0x7FFFFFFFFFFFFFFFLL) % ov.ov_MaxArts) * sizeof(OverArt));
	OverArt copy;
	int b;
	int gone;

	copy = *oa;
	/*
	 * A slot cancelled before (oa_ArtNo -1, by an earlier run that met
	 * an error further on) still counts when its hash and header are
	 * the Message-ID's: found, not cancelled again, and its Xref is
	 * followed again for the groups that run missed.
	 */
	gone = (copy.oa_ArtNo == -1);
	if (!gone && !OA_ARTNOEQ(artEnd, copy.oa_ArtNo))
	    continue;
	b = (int)(((uint32)copy.oa_MsgHash.h1 ^ (uint32)copy.oa_MsgHash.h2) &
	    (uint32)(hsize - 1));
	for (i = head[b]; i >= 0; i = next[i]) {
	    NcmId *id = &n->n_Ids[pairs[i].np_Idx];
	    char *xref = NULL;
	    char *ngroups = NULL;
	    int follow;
	    int c;

	    if (id->ni_Hv.h1 != copy.oa_MsgHash.h1 || id->ni_Hv.h2 != copy.oa_MsgHash.h2)
		continue;
	    if (gone && IdDone(id, group))
		continue;	/* the slot comes twice in a full index */
	    follow = (phase == 1 && !id->ni_Chased);
	    c = OverMsgIdCheck(&ov, artEnd, copy.oa_SeekPos, copy.oa_Bytes, id->ni_Id,
		follow ? &xref : NULL, follow ? &ngroups : NULL);
	    if (c == OMC_ERROR) {
		/* logged; the notice is kept for another run */
		++st->rd_Errors;
		ExitCode = 1;
		free(xref);
		free(ngroups);
		continue;
	    }
	    if (gone) {
		/* only a confirmed one counts; another one is gone anyway */
		if (c == OMC_MATCH) {
		    pairs[i].np_Found = 1;
		    ++st->rd_Already;
		    IdMarkDone(id, group);
		    if (VerboseOpt)
			printf("%s:%lld %s was cancelled before\n",
			    group, (long long)artEnd, id->ni_Id);
		    if (follow) {
			id->ni_Chased = 1;
			FollowOtherGroups(n, pairs[i].np_Idx, xref, ngroups, p2, np2, st);
		    }
		}
		free(xref);
		free(ngroups);
		continue;
	    }
	    if (c == OMC_OTHER) {
		++st->rd_Collision;
		if (VerboseOpt)
		    printf("%s:%lld has the hash of %s but another Message-ID: left alone\n",
			group, (long long)artEnd, id->ni_Id);
		continue;
	    }
	    if (c == OMC_UNKNOWN) {
		++st->rd_Unverified;
		if (VerboseOpt)
		    printf("%s:%lld has the hash of %s, its header cannot be read: left alone\n",
			group, (long long)artEnd, id->ni_Id);
		continue;
	    }
	    if (DryRun || CancelSlot(&ov, artEnd, id->ni_Hv)) {
		pairs[i].np_Found = 1;
		++st->rd_Cancelled;
		if (phase == 1)
		    ++st->rd_Named;
		else
		    ++st->rd_ByScan;
		IdMarkDone(id, group);
		if (VerboseOpt)
		    printf("%s %s:%lld %s%s\n", DryRun ? "would cancel" : "cancelled",
			group, (long long)artEnd, id->ni_Id, phase == 2 ? " (scan)" : "");
		if (follow) {
		    id->ni_Chased = 1;
		    FollowOtherGroups(n, pairs[i].np_Idx, xref, ngroups, p2, np2, st);
		}
	    }
	    free(xref);
	    free(ngroups);
	}
    }
    if (phase == 1) {
	for (i = 0; i < np; ++i) {
	    if (!pairs[i].np_Found)
		++st->rd_NotFound;
	}
    }
    free(head);
    free(next);
    OverClose(&ov);
}

/*
 * OverOpen() - open the overview index of group read-write without
 *		creating or fixing anything: no index (or an empty one) is
 *		no article.  As OpenOverInfo() (dreaderd/group.c): a shared
 *		lock on byte 4 while it is open (dexpireover resizes only
 *		without one), reopened if it was renamed over, and a file of
 *		another group (oh_Gname) means the next iteration.  Unlike
 *		dreaderd it does not write the iteration to the active file.
 *		Returns 1 open, 0 no index, -1 error.
 */
static int
OverOpen(NcmOver *ov, const char *group, int iter)
{
    const char *home = PatExpand(GroupHomePat);
    char path[PATH_MAX];
    int tries = 0;
    int last = iter + NCM_MAXITER;

    bzero(ov, sizeof(*ov));
    ov->ov_Fd = -1;
    ov->ov_DFd = -1;
    ov->ov_Group = group;
    while (iter < last) {
	const char *gfname = GFName(group, GRPFTYPE_OVER, 0, 1, iter,
					&DOpts.ReaderGroupHashMethod);
	struct stat st;
	OverHead oh;
	char gname[sizeof(oh.oh_Gname) + 1];
	int fd;

	if (snprintf(path, sizeof(path), "%s/%s", home, gfname) >= (int)sizeof(path)) {
	    ncmLog(LOG_ERR, "overview path too long for group %s", group);
	    return(-1);
	}
	if ((fd = open(path, O_RDWR)) < 0) {
	    if (errno == ENOENT)
		return(0);
	    ncmLog(LOG_ERR, "cannot open %s: %s", path, strerror(errno));
	    return(-1);
	}
	if (hflock(fd, 4, XLOCK_SH) < 0) {
	    ncmLog(LOG_ERR, "cannot lock %s: %s", path, strerror(errno));
	    close(fd);
	    return(-1);
	}
	if (fstat(fd, &st) < 0) {
	    ncmLog(LOG_ERR, "cannot stat %s: %s", path, strerror(errno));
	    hflock(fd, 4, XLOCK_UN);
	    close(fd);
	    return(-1);
	}
	if (st.st_nlink == 0) {
	    hflock(fd, 4, XLOCK_UN);
	    close(fd);
	    if (++tries > 10) {
		ncmLog(LOG_ERR, "%s keeps being replaced", path);
		return(-1);
	    }
	    continue;
	}
	{
	    ssize_t r;

	    while ((r = pread(fd, &oh, sizeof(oh), 0)) < 0 && errno == EINTR)
		;
	    if (r < 0) {
		/* an error, not an empty index: the notice is kept */
		ncmLog(LOG_ERR, "cannot read %s: %s", path, strerror(errno));
		hflock(fd, 4, XLOCK_UN);
		close(fd);
		return(-1);
	    }
	    if (r != sizeof(oh))
		oh.oh_ByteOrder = 0;	/* short: new or empty, below */
	}
	if (oh.oh_ByteOrder != OH_BYTEORDER ||
	    oh.oh_HeadSize <= 0 ||
	    (off_t)st.st_size - (off_t)oh.oh_HeadSize < (off_t)sizeof(OverArt)) {
	    /* new or empty: no article in it */
	    hflock(fd, 4, XLOCK_UN);
	    close(fd);
	    return(0);
	}
	if (oh.oh_Version > OH_VERSION) {
	    ncmLog(LOG_ERR, "incorrect overview version in %s", path);
	    hflock(fd, 4, XLOCK_UN);
	    close(fd);
	    return(-1);
	}
	memcpy(gname, oh.oh_Gname, sizeof(oh.oh_Gname));
	gname[sizeof(oh.oh_Gname)] = 0;
	if (oh.oh_Version > 1 && strcmp(gname, group) != 0) {
	    hflock(fd, 4, XLOCK_UN);
	    close(fd);
	    ++iter;
	    continue;
	}
	if (oh.oh_Version < 3)
	    oh.oh_DataEntries = OD_HARTS;
	if (oh.oh_DataEntries <= 0 ||
	    (oh.oh_DataEntries & (oh.oh_DataEntries - 1)) != 0)
	    oh.oh_DataEntries = OD_HARTS;
	ov->ov_Fd = fd;
	ov->ov_Iter = iter;
	ov->ov_Size = st.st_size;
	ov->ov_HeadSize = oh.oh_HeadSize;
	ov->ov_MaxArts = (st.st_size - oh.oh_HeadSize) / sizeof(OverArt);
	ov->ov_DataMask = oh.oh_DataEntries - 1;
	ov->ov_Map = xmap(NULL, ov->ov_Size, PROT_READ, MAP_SHARED, fd, 0);
	if (ov->ov_Map == NULL) {
	    ncmLog(LOG_ERR, "cannot map %s: %s", path, strerror(errno));
	    hflock(fd, 4, XLOCK_UN);
	    close(fd);
	    ov->ov_Fd = -1;
	    return(-1);
	}
	return(1);
    }
    return(0);
}

static void
OverDataClose(NcmOver *ov)
{
    if (ov->ov_DOpen == 1) {
	if (ov->ov_DFd >= 0)
	    close(ov->ov_DFd);
	if (ov->ov_DGz != NULL)
	    gzclose(ov->ov_DGz);
	ov->ov_DGz = NULL;
    }
    ov->ov_DFd = -1;
    ov->ov_DOpen = 0;
    ov->ov_DLogged = 0;
}

static void
OverClose(NcmOver *ov)
{
    OverDataClose(ov);
    if (ov->ov_Map != NULL)
	xunmap((void *)ov->ov_Map, ov->ov_Size);
    if (ov->ov_Fd >= 0) {
	hflock(ov->ov_Fd, 4, XLOCK_UN);
	close(ov->ov_Fd);
    }
    ov->ov_Map = NULL;
    ov->ov_Fd = -1;
}

/*
 * gzFailed() - a gzseek() or gzread() of a .gz data file came short: -2
 *		(its text in ov_DErrMsg) when zlib has an error state (a
 *		data error, Z_ERRNO, memory), -1 when it only met the end of
 *		the data (Z_OK or Z_BUF_ERROR: a record cut short).  Asked
 *		of gzerror(), not of the return value alone: a zlib may give
 *		0, not -1, for a read that met a data error.  zlib sets errno
 *		only for Z_ERRNO.
 */
static int
gzFailed(NcmOver *ov)
{
    int zerr = Z_OK;
    const char *m = gzerror(ov->ov_DGz, &zerr);

    if (zerr == Z_OK || zerr == Z_BUF_ERROR)
	return(-1);
    snprintf(ov->ov_DErrMsg, sizeof(ov->ov_DErrMsg), "%s",
	(zerr == Z_ERRNO) ? strerror(errno) : (m ? m : "zlib error"));
    return(-2);
}

/*
 * read exactly len bytes at off of the open data file: 0 if done, -1 at
 * the end of the file (a short record), -2 on a read error (its text in
 * ov_DErrMsg)
 */
static int
overDataRead(NcmOver *ov, char *buf, size_t len, off_t off)
{
    if (ov->ov_DGz != NULL) {
	size_t got = 0;

	off_t s = gzseek(ov->ov_DGz, off, SEEK_SET);

	if (DebugOpt >= 1) {
	    int e = errno;	/* for gzFailed() */
	    int zerr = Z_OK;
	    const char *m = gzerror(ov->ov_DGz, &zerr);

	    ncmDebug("gzseek(%lld) = %lld, gzerror %d \"%s\"",
		(long long)off, (long long)s, zerr, m ? m : "");
	    errno = e;
	}
	if (s != off)
	    return(gzFailed(ov));
	while (got < len) {
	    int r = gzread(ov->ov_DGz, buf + got, (unsigned)(len - got));

	    if (DebugOpt >= 1) {
		int e = errno;	/* for gzFailed() */
		int zerr = Z_OK;
		const char *m = gzerror(ov->ov_DGz, &zerr);

		ncmDebug("gzread(%lu) = %d, gzerror %d \"%s\"",
		    (unsigned long)(len - got), r, zerr, m ? m : "");
		errno = e;
	    }
	    if (r <= 0)
		return(gzFailed(ov));	/* an error, or the end: a short record */
	    got += r;
	}
	return(0);
    }
    while (len > 0) {
	ssize_t r = pread(ov->ov_DFd, buf, len, off);

	if (r < 0 && errno == EINTR)
	    continue;
	if (r < 0) {
	    snprintf(ov->ov_DErrMsg, sizeof(ov->ov_DErrMsg), "%s", strerror(errno));
	    return(-2);		/* a read error */
	}
	if (r == 0)
	    return(-1);		/* the end: a short record */
	buf += r;
	len -= r;
	off += r;
    }
    return(0);
}

/* the value of the header field at off (name nameLen bytes long), malloc'd */
static char *
fieldValue(const char *data, size_t bytes, long off, size_t nameLen)
{
    size_t s = (size_t)off + nameLen;
    size_t e = s;
    char *r;

    if (off < 0)
	return(NULL);
    /* the line and the folded lines after it, up to the blank line */
    for (;;) {
	while (e < bytes && data[e] != '\n')
	    ++e;
	if (e + 1 < bytes && (data[e + 1] == ' ' || data[e + 1] == '\t')) {
	    ++e;
	    continue;
	}
	break;
    }
    r = xrealloc(NULL, e - s + 1);
    memcpy(r, data + s, e - s);
    r[e - s] = 0;
    return(r);
}

/*
 * OverMsgIdCheck() - is the article artNo (its record's seekPos and bytes)
 *		      the article msgid?  As OverMsgIdCheck() and
 *		      GetOverRecord() of dreaderd/group.c: the header kept
 *		      in the overview data file (d.*, or d.*.gz written by
 *		      dexpireover -z), with its guard NULs checked; the last
 *		      Message-ID: header before the blank line (the one the
 *		      index hash is made from) is compared byte for byte.
 *		      OMC_MATCH, OMC_OTHER, OMC_UNKNOWN when there is no
 *		      header (seekPos -1: readerxover trackonly, no data
 *		      file, bad bounds or guard NULs, a record cut short), or
 *		      OMC_ERROR (logged once per data file) when the data
 *		      file cannot be opened (an errno other than ENOENT) or
 *		      a read of it fails: the callers count that as an error
 *		      so the notice is kept and tried again.  For a match, if xref and ngroups are not
 *		      NULL, they get a copy (malloc) of the value of the
 *		      last Xref: and Newsgroups: header (with its folded
 *		      lines), or NULL when there is none.
 */
static int
OverMsgIdCheck(NcmOver *ov, artno_t artNo, int seekPos, int bytes, const char *msgid,
	       char **xref, char **ngroups)
{
    static char *hbuf = NULL;
    static size_t hcap = 0;
    artno_t base = artNo & ~(artno_t)ov->ov_DataMask;
    size_t want;
    off_t off;
    const char *data;
    size_t off2;
    size_t nl;
    long last = -1;
    long lastX = -1;
    long lastN = -1;

    if (xref != NULL)
	*xref = NULL;
    if (ngroups != NULL)
	*ngroups = NULL;
    if (seekPos < 0 || bytes <= 0 || bytes > OVER_HMAPSIZE / 2) {
	ncmDebug("%s:%lld: no header kept (seekPos %d, bytes %d): unknown",
	    ov->ov_Group, (long long)artNo, seekPos, bytes);
	return(OMC_UNKNOWN);
    }
    if (ov->ov_DOpen == 0 || ov->ov_DBase != base) {
	const char *gfname;
	char path[PATH_MAX];

	OverDataClose(ov);
	ov->ov_DBase = base;
	ov->ov_DOpen = -1;
	gfname = GFName(ov->ov_Group, GRPFTYPE_DATA, base, 1, ov->ov_Iter,
			&DOpts.ReaderGroupHashMethod);
	if (snprintf(path, sizeof(path), "%s/%s", PatExpand(GroupHomePat), gfname) <
	    (int)sizeof(path) - 3) {
	    int oerr;

	    ov->ov_DFd = open(path, O_RDONLY);
	    oerr = errno;
	    ncmDebug("data file %s: open %s", path,
		ov->ov_DFd >= 0 ? "ok" : strerror(oerr));
	    if (ov->ov_DFd >= 0) {
		ov->ov_DOpen = 1;
	    } else if (oerr != ENOENT) {
		ov->ov_DOpen = -2;
		ov->ov_DErrno = oerr;
	    }
	    else {
		strcat(path, ".gz");
		errno = 0;
		/*
		 * "G": no transparent reading.  In that auto-detect mode
		 * zlib 1.3.2 reports a data error in the first block as
		 * the end of an empty file; older zlibs ignore the letter.
		 */
		ov->ov_DGz = gzopen(path, "rG");
		oerr = errno;
		ncmDebug("data file %s: gzopen %s (errno %d), zlib %s", path,
		    ov->ov_DGz != NULL ? "ok" : "failed", oerr, zlibVersion());
		if (ov->ov_DGz != NULL) {
		    ov->ov_DOpen = 1;
		} else if (oerr != ENOENT) {
		    ov->ov_DOpen = -2;
		    ov->ov_DErrno = oerr;
		}
	    }
	}
    }
    if (ov->ov_DOpen == -2) {
	/* not a missing header: an error, the notice is to be tried again */
	if (!ov->ov_DLogged) {
	    ov->ov_DLogged = 1;
	    ncmLog(LOG_ERR, "cannot open the overview data of %s for article %lld: %s",
		ov->ov_Group, (long long)artNo,
		ov->ov_DErrno ? strerror(ov->ov_DErrno) : "unknown error");
	}
	return(OMC_ERROR);
    }
    if (ov->ov_DOpen != 1) {
	ncmDebug("%s:%lld: no data file open: unknown", ov->ov_Group, (long long)artNo);
	return(OMC_UNKNOWN);
    }

    /* the record and its guard NULs: one before (unless at 0), one after */
    want = (size_t)bytes + 1 + (seekPos > 0 ? 1 : 0);
    off = (seekPos > 0) ? (off_t)seekPos - 1 : 0;
    if (want > hcap) {
	hbuf = xrealloc(hbuf, want);
	hcap = want;
    }
    {
	int r = overDataRead(ov, hbuf, want, off);

	if (r == -2) {
	    if (!ov->ov_DLogged) {
		ov->ov_DLogged = 1;
		ncmLog(LOG_ERR, "cannot read the overview data of %s for article %lld: %s",
		    ov->ov_Group, (long long)artNo, ov->ov_DErrMsg);
	    }
	    return(OMC_ERROR);
	}
	if (r < 0) {
	    ncmDebug("%s:%lld: short read (seekPos %d, bytes %d, want %lu): unknown",
		ov->ov_Group, (long long)artNo, seekPos, bytes, (unsigned long)want);
	    return(OMC_UNKNOWN);
	}
    }
    data = hbuf + (seekPos > 0 ? 1 : 0);
    if ((seekPos > 0 && hbuf[0] != 0) || data[0] == 0 || data[bytes] != 0) {
	ncmDebug("%s:%lld: guard NULs wrong (seekPos %d, bytes %d, want %lu; "
	    "before %d, first %d, after %d): unknown",
	    ov->ov_Group, (long long)artNo, seekPos, bytes, (unsigned long)want,
	    seekPos > 0 ? (unsigned char)hbuf[0] : -1,
	    (unsigned char)data[0], (unsigned char)data[bytes]);
	return(OMC_UNKNOWN);
    }

    for (off2 = 0; off2 < (size_t)bytes; off2 = nl + 1) {
	for (nl = off2; nl < (size_t)bytes && data[nl] != '\n'; ++nl)
	    ;
	if (nl == off2 || (nl == off2 + 1 && data[off2] == '\r'))
	    break;
	if (nl - off2 >= 11 && strncasecmp(data + off2, "Message-ID:", 11) == 0)
	    last = (long)off2;
	else if (nl - off2 >= 5 && strncasecmp(data + off2, "Xref:", 5) == 0)
	    lastX = (long)off2;
	else if (nl - off2 >= 11 && strncasecmp(data + off2, "Newsgroups:", 11) == 0)
	    lastN = (long)off2;
    }
    if (last >= 0 && HeaderMsgIdIs(data + last, (size_t)bytes - last, msgid)) {
	if (xref != NULL)
	    *xref = fieldValue(data, (size_t)bytes, lastX, 5);
	if (ngroups != NULL)
	    *ngroups = fieldValue(data, (size_t)bytes, lastN, 11);
	return(OMC_MATCH);
    }
    return(OMC_OTHER);
}

#define CMI_SKIP(c)	((c) == ' ' || (c) == '\t' || (c) == '\r')

/*
 * HeaderMsgIdIs() - does the first Message-ID: header of map[0..n) have
 *		     the value msgid?  The same rules as CacheMsgIdMatches()
 *		     (dreaderd/cache.c): blanks and CRs before '<' skipped,
 *		     a folded value followed, the value from '<' to '>' with
 *		     no '<', blank or CR inside, then the end of the line, a
 *		     blank or a CR; compared byte for byte.
 */
static int
HeaderMsgIdIs(const char *map, size_t n, const char *msgid)
{
    size_t idlen = strlen(msgid);
    size_t b = 0;

    while (b < n) {
	size_t i;
	size_t e;

	for (i = b; i < n && map[i] != '\n'; ++i)
	    ;
	e = i;
	if (e > b && map[e - 1] == '\r')
	    --e;
	if (e == b)
	    return(0);
	if (e - b >= 11 && strncasecmp(map + b, "Message-ID:", 11) == 0) {
	    size_t p = b + 11;
	    size_t q;

	    for (;;) {
		while (p < e && CMI_SKIP(map[p]))
		    ++p;
		if (p < e)
		    break;
		if (i < n && i + 1 < n &&
		    (map[i + 1] == ' ' || map[i + 1] == '\t')) {
		    p = b = i + 1;
		    for (i = b; i < n && map[i] != '\n'; ++i)
			;
		    e = i;
		    if (e > b && map[e - 1] == '\r')
			--e;
		    continue;
		}
		return(0);
	    }
	    if (map[p] != '<')
		return(0);
	    for (q = p + 1; q < e && map[q] != '>'; ++q) {
		if (map[q] == '<' || CMI_SKIP(map[q]))
		    return(0);
	    }
	    if (q >= e)
		return(0);
	    ++q;
	    if (q < e && !CMI_SKIP(map[q]))
		return(0);
	    return(q - p == idlen && memcmp(map + p, msgid, idlen) == 0);
	}
	if (i >= n)
	    break;
	b = i + 1;
    }
    return(0);
}

/*
 * CancelSlot() - CancelOverArt() of dreaderd/group.c: under the index's
 *		  exclusive lock, if the slot still holds article artNo with
 *		  the hash hv (it may have been reused while its header was
 *		  read), write it back with oa_ArtNo -1.  Returns 1 if done.
 */
static int
CancelSlot(NcmOver *ov, artno_t artNo, hash_t hv)
{
    off_t ovpos = ov->ov_HeadSize +
	((artNo & 0x7FFFFFFFFFFFFFFFLL) % ov->ov_MaxArts) * sizeof(OverArt);
    const OverArt *oa = (const OverArt *)(ov->ov_Map + ovpos);
    int r = 0;

    if (hflock(ov->ov_Fd, 0, XLOCK_EX) < 0) {
	ncmLog(LOG_ERR, "cannot lock the overview index of %s: %s",
	    ov->ov_Group, strerror(errno));
	ExitCode = 1;
	return(0);
    }
    if (OA_ARTNOEQ(artNo, oa->oa_ArtNo) &&
	oa->oa_MsgHash.h1 == hv.h1 && oa->oa_MsgHash.h2 == hv.h2) {
	OverArt copy = *oa;
	const char *p = (const char *)&copy;
	size_t left = sizeof(copy);
	off_t pos = ovpos;

	copy.oa_ArtNo = -1;		/* CANCELED! */
	while (left > 0) {
	    ssize_t w = pwrite(ov->ov_Fd, p, left, pos);

	    if (w < 0 && errno == EINTR)
		continue;
	    if (w <= 0)
		break;
	    p += w;
	    left -= w;
	    pos += w;
	}
	if (left == 0) {
	    r = 1;
	} else {
	    ncmLog(LOG_ERR, "cannot cancel the overview record %s:%lld: %s",
		ov->ov_Group, (long long)artNo, strerror(errno));
	    ExitCode = 1;
	}
    }
    hflock(ov->ov_Fd, 0, XLOCK_UN);
    return(r);
}

static int
cmpName(const void *a, const void *b)
{
    return(strcmp(*(char * const *)a, *(char * const *)b));
}

static int
inList(char **list, int n, const char *name)
{
    int i;

    for (i = 0; i < n; ++i) {
	if (strcmp(list[i], name) == 0)
	    return(1);
    }
    return(0);
}

/*
 * queueNames() - the queued notices in dir (names not starting with '.'),
 * in name order (the time they were queued), less those in skip; a
 * temporary file (a regular file .tmp.*) a writer left more than an hour
 * ago is removed.  *pn is -1 (logged) when dir cannot be read.
 */
static char **
queueNames(const char *dir, char **skip, int nskip, int *pn)
{
    DIR *d;
    struct dirent *de;
    char **names = NULL;
    int n = 0;
    time_t now = time(NULL);

    *pn = 0;
    if ((d = opendir(dir)) == NULL) {
	ncmLog(LOG_ERR, "queue %s: cannot read it: %s", dir, strerror(errno));
	*pn = -1;
	return(NULL);
    }
    for (;;) {
	errno = 0;
	if ((de = readdir(d)) == NULL) {
	    if (errno != 0) {
		/* an error, not the end of the queue */
		int i;

		ncmLog(LOG_ERR, "queue %s: cannot read it: %s", dir, strerror(errno));
		closedir(d);
		for (i = 0; i < n; ++i)
		    free(names[i]);
		free(names);
		*pn = -1;
		return(NULL);
	    }
	    break;
	}
	if (strncmp(de->d_name, ".tmp.", 5) == 0) {
	    struct stat st;

	    /*
	     * Relative to the open directory, not followed if a link: only
	     * a regular file of its own is removed.
	     */
	    if (!DryRun &&
		fstatat(dirfd(d), de->d_name, &st, AT_SYMLINK_NOFOLLOW) == 0 &&
		S_ISREG(st.st_mode) && st.st_mtime < now - 3600)
		unlinkat(dirfd(d), de->d_name, 0);
	    continue;
	}
	if (de->d_name[0] == '.' || inList(skip, nskip, de->d_name))
	    continue;
	names = xrealloc(names, (n + 1) * sizeof(char *));
	names[n++] = xstrdup(de->d_name);
    }
    closedir(d);
    if (n > 1)
	qsort(names, n, sizeof(char *), cmpName);
    *pn = n;
    return(names);
}

/*
 * QueueRun() - -Q: process the notices queued in dir by diablo or dreaderd
 *		(lib/nocem.c), one dnocem at a time.
 *
 *	The run takes a lock on dir/.lock without waiting: when another
 *	dnocem holds it, this one exits 0 at once, as that one will see the
 *	notice.  The runner handles every queued file once, in name order,
 *	and removes it when it was handled, accepted or refused.  A notice
 *	that met an error (gpgv not runnable, the history or an overview
 *	index not updated) is left in the queue, logged, and not tried again
 *	in this run (the next one tries it).  Then the runner lets the lock
 *	go and only THEN looks at the queue again: a writer renames its file
 *	into the queue before it starts dnocem, so a notice whose dnocem
 *	found the lock held was in the queue before that unlock and is seen
 *	by this look; if there is one, the runner takes the lock again (or,
 *	when a new dnocem has it now, leaves the notice to that one).
 *	Returns the exit status.
 */
static int
QueueRun(const char *dir)
{
    char lockPath[PATH_MAX];
    char **skip = NULL;
    int nskip = 0;
    int lockFd = -1;
    int status = 0;

    if (snprintf(lockPath, sizeof(lockPath), "%s/.lock", dir) >= (int)sizeof(lockPath)) {
	ncmLog(LOG_ERR, "queue %s: path too long", dir);
	return(1);
    }
    /*
     * -n only looks: no lock (a real runner is not kept waiting), no
     * file made, each queued notice once, no second look
     */
    if (!DryRun && (lockFd = open(lockPath, O_RDWR|O_CREAT, 0644)) < 0) {
	ncmLog(LOG_ERR, "queue %s: cannot open %s: %s", dir, lockPath, strerror(errno));
	return(1);
    }
    for (;;) {
	char **names;
	int n;
	int i;
	int done = 0;
	int left = 0;

	if (!DryRun && hflock(lockFd, 0, XLOCK_EX|XLOCK_NB) < 0) {
	    if (errno == EAGAIN || errno == EACCES)
		break;		/* the runner that has it sees our notice */
	    ncmLog(LOG_ERR, "queue %s: cannot lock %s: %s", dir, lockPath, strerror(errno));
	    status = 1;
	    break;
	}
	logit(LOG_INFO, "queue %s: run started", dir);
	names = queueNames(dir, skip, nskip, &n);
	if (n < 0) {
	    /* not an empty queue: an error */
	    status = 1;
	    n = 0;
	}
	for (i = 0; i < n; ++i) {
	    char path[PATH_MAX];
	    FILE *fi;
	    char *buf = NULL;
	    size_t len = 0;
	    char why[256];
	    int saved = ExitCode;

	    ExitCode = 0;
	    if (snprintf(path, sizeof(path), "%s/%s", dir, names[i]) >= (int)sizeof(path) ||
		(fi = fopen(path, "r")) == NULL) {
		if (errno != ENOENT)
		    ExitCode = 1;
	    } else {
		if (ReadInput(fi, &buf, &len, why, sizeof(why)) < 0) {
		    ncmLog(LOG_NOTICE, "%s: %s", path, why);
		    if (strncmp(why, "read error", 10) == 0)
			ExitCode = 1;
		} else {
		    ProcessNotice(buf, len, path);
		}
		free(buf);
		fclose(fi);
	    }
	    if (ExitCode) {
		/* an error, not the notice's fault: tried again next run */
		ncmLog(LOG_ERR, "queue %s: %s left in the queue after an error", dir, names[i]);
		skip = xrealloc(skip, (nskip + 1) * sizeof(char *));
		skip[nskip++] = xstrdup(names[i]);
		++left;
		status = 1;
	    } else if (DryRun) {
		/* -n: reported only; the file stays, not looked at again */
		skip = xrealloc(skip, (nskip + 1) * sizeof(char *));
		skip[nskip++] = xstrdup(names[i]);
		++done;
	    } else if (unlink(path) < 0 && errno != ENOENT) {
		/* as an error: the rescan would find it again without end */
		ncmLog(LOG_ERR, "queue %s: cannot remove %s, left in the queue: %s",
		    dir, names[i], strerror(errno));
		skip = xrealloc(skip, (nskip + 1) * sizeof(char *));
		skip[nskip++] = xstrdup(names[i]);
		++left;
		status = 1;
	    } else {
		++done;
	    }
	    ExitCode = saved;
	    free(names[i]);
	}
	free(names);
	logit(LOG_INFO, "queue %s: run done, %d notices, %d left", dir, done, left);
	if (HistoryIsOpen) {
	    HistoryClose();
	    HistoryIsOpen = 0;
	}
	if (DryRun)
	    break;
	hflock(lockFd, 0, XLOCK_UN);
	/* after the unlock: a notice queued meanwhile is seen here */
	names = queueNames(dir, skip, nskip, &n);
	if (n < 0) {
	    status = 1;
	    break;
	}
	for (i = 0; i < n; ++i)
	    free(names[i]);
	free(names);
	if (n == 0)
	    break;
    }
    if (lockFd >= 0)
	close(lockFd);
    for (; nskip > 0; --nskip)
	free(skip[nskip - 1]);
    free(skip);
    return(status);
}
