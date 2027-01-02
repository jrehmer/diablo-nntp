/*
 * UTIL/PGPVERIFY.C
 *
 * pgpverify [-d] [-C diablo.config] [-k keyring] [program [args...]] < control-news-article
 *
 * Extract the X-PGP-Sig header from a news article, rebuild the signed
 * text and check it with GnuPG's gpgv (GnuPG 1.x or 2.x): the signed text
 * and the signature are written to temporary files and verified as a
 * detached signature with "gpgv --status-fd", whose GOODSIG line gives the
 * signer's user ID and whose VALIDSIG line the fingerprint.  PGP 2.x is not
 * supported (MD5, short RSA keys): a verifier that is not GnuPG (whose name
 * does not start with "gpg") is refused with exit 2, and so is a good
 * signature by a version 3 (PGP 2.x) key, which gpgv 1.x still reads, or
 * made with MD5, which gpgv before 1.4.20 accepts (GpgvInsecure()).
 *
 * path_home comes from diablo.config, found as by the other programs
 * (-C, else DIABLO_CONFIG_PATH, else the built-in default); dreaderd
 * passes its own with -C.  The default keyring and the verifier's HOME
 * are under path_home.
 *
 * On success pgpverify exits 0 and prints the fingerprint of the signing
 * key's primary key, in upper-case hex without spaces, then one line for
 * each name a verify-<name> line of dcontrol.ctl can give that key, at most
 * two, each line the name alone, in this order:
 *
 *	the whole user ID that gpgv reports (the key's primary user ID
 *	unless that is revoked or expired), when a dcontrol.ctl line can
 *	carry it (PGPUserIdName(): printable ASCII without spaces), e.g.
 *	"news.announce.newgroups";
 *	the e-mail address between "<" and ">" at the end of that user ID
 *	(PGPUserIdAddress()), e.g. "control@eternal-september.org".
 *
 * For example:
 *
 *	8E181BEF0BE638962C1A5C98FAFE7B550C18C8B7
 *	news.announce.newgroups
 *
 * dreaderd acts on a verify-<name> line when the name is one of these
 * lines, whichever key in the keyring signed (lib/pgp.c,
 * PGPSignerMatches()), so every key in the keyring counts for the names
 * of the user ID gpgv reports for it.
 *
 * Exit status: 0 good signature, 1 no X-PGP-Sig header, 2 malformed
 * header, verifier not runnable or not GnuPG, the verifier's exit status
 * cannot be read, a good signature without a VALIDSIG line (no
 * fingerprint), a good signature by a version 3 key or made with MD5,
 * bad options, or diablo.config cannot be read, 3 bad or unverifiable
 * signature (also a VALIDSIG line whose fingerprint cannot be read, or two
 * signatures).
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"

#define PGPV_MAXSIGNED	64	/* names in the list of signed headers */

typedef struct Header {
    struct Header *he_Next;	/* next header				*/
    char	  *he_Name;	/* name of header & body, incl of newlines */
    int		  he_Flagged;
} Header;

char *FindHeader(const char *name, char *def);
static int CountHeader(const char *name);
static const char *FindGpgv(void);
static int VerifyGpgv(char **argv, const char *keyring, const char *version,
		      char *sheaders, const char *signature);
static void PutStripped(FILE *fo, const char *text);
static int GpgvFingerprint(const char *fields, char *fpr, size_t size);
static int GpgvInsecure(const char *fields);
static int WaitChild(pid_t pid, int *wstatus);
static char *ArtGets(char *buf, size_t size);
static size_t ArtRead(char *buf, size_t size);
static void ConfigExit(void);
static void sigTerm(int sigNo);

/* the temporary files of VerifyGpgv(), once they exist, for sigTerm() */
static const char *volatile TempMsg;
static const char *volatile TempSig;

/*
 * Set while diablo.config is read.  LoadDiabloConfig() exits 1 when it
 * cannot open or parse the file, and to dreaderd exit status 1 means "no
 * X-PGP-Sig header"; ConfigExit() makes that exit status 2.
 */
static int ReadingConfig = 0;

Header *HBase = NULL;
Header **PHe = &HBase;
char *argv[12];

/*
 * The article, read into memory first, and what is left of it to read.  It is read with
 * ArtGets() and ArtRead() below, not through fmemopen(): fmemopen() of illumos repeats the
 * start of the buffer once the stream is about 1 KB in, which made every real control message
 * look like it had duplicate headers.
 */
static const char *ArtPtr = NULL;
static size_t ArtLeft = 0;
/* Signed body of the article, read after the headers. */
static char *Body = NULL;
static size_t BodyLen = 0;

void
Usage(void)
{
    printf("Usage: pgpverify [-d] [-C diablo.config] [-k keyring] [program [args]]\n");
    exit(2);		/* a bad pgpverifyargs cannot verify: fail closed */
}

/*
 * ConfigExit() - atexit() handler: an exit while diablo.config is read
 *		  (ReadingConfig) becomes exit status 2, cannot verify.
 *		  _exit(), as exit() must not be called from an atexit()
 *		  handler.  Nothing is on stdout yet, and the syslog lines
 *		  are already sent.
 */
static void
ConfigExit(void)
{
    if (ReadingConfig)
	_exit(2);
}

int
main(int ac, char **av)
{
    char buf[8192];
    Header *he = NULL;
    int nl = 1;
    int r;
    char *sig;
    char *version = NULL;
    char *sheaders = NULL;
    char *signature = NULL;
    const char *keyring = NULL;
    const char *prog;
    int i;
    int argcount = 0;
    int argend = 0;
    char *config = NULL;	/* the file of the last -C */
    char *cav[4];		/* what LoadDiabloConfig() is given */
    int cac = 0;

    /*
     * The verifier's exit status is part of the result, so pgpverify uses
     * the default SIGCHLD handling, whatever it was started with
     */
    signal(SIGCHLD, SIG_DFL);

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];

	if (*ptr != '-' || argend) {
	    /*
	     * The verifier and its arguments: argv[0] is the path to exec,
	     * argv[1] the name it is run as, then its arguments.
	     */
	    argend = 1;
	    if (argcount > 9)
		break;
	    if (argcount == 0) {
		argv[argcount++] = ptr;
		argv[argcount++] = strrchr(ptr, '/') ? strrchr(ptr, '/') + 1 : ptr;
	    } else {
		argv[argcount++] = ptr;
	    }
	    argv[argcount] = NULL;
	    continue;
	}
	ptr += 2;
	switch(ptr[-1]) {
	case '-':
	    argend = 1;
	    break;
	case 'C':
	    /* the diablo.config file: LoadDiabloConfig() below reads it */
	    config = (*ptr) ? ptr : (++i < ac ? av[i] : NULL);
	    if (config == NULL)
		Usage();
	    break;
	case 'd':
	    if (*ptr)
		DebugOpt = strtol(ptr, NULL, 0);
	    else
		DebugOpt = 1;
	    break;
	case 'k':
	    keyring = (*ptr) ? ptr : (++i < ac ? av[i] : NULL);
	    if (keyring == NULL)
		Usage();
	    break;
	default:
	    /* Older setups may pass options this version doesn't know
	     * through pgpverifyargs: carry on rather than fail every check.
	     */
	    fprintf(stderr, "pgpverify: ignoring unknown option %s\n", ptr - 2);
	    break;
	}
    }

    /*
     * path_home from diablo.config: the default keyring is
     * <path_home>/pgp/trustedkeys.gpg and the verifier runs with
     * HOME=<path_home>.  dreaderd passes the diablo.config it read with -C;
     * else DIABLO_CONFIG_PATH or the default path is used, as by the other
     * programs.  LoadDiabloConfig() is given only the -C chosen above: it
     * takes any argument that starts with -C, and neither the verifier's
     * arguments nor the argument of -k (a keyring named "-Cx") are one.
     * Without a diablo.config that can be read, exit 2 (cannot verify) rather
     * than use the built-in path_home and another keyring.  The messages
     * go to standard error, which dreaderd sends to /dev/null, and to
     * syslog only (LogSyslogOnly): a log file or "|prog" of path_generallog
     * would get the file's warnings at every verification, and a log
     * program would inherit our standard output, dreaderd's answer pipe.
     */
    LogSyslogOnly = 1;
    OpenLog("pgpverify", LOG_PID);
    if (atexit(ConfigExit) != 0)
	exit(2);
    cav[cac++] = av[0];
    if (config != NULL) {
	cav[cac++] = "-C";
	cav[cac++] = config;
    }
    cav[cac] = NULL;
    ReadingConfig = 1;
    LoadDiabloConfig(cac, cav);
    ReadingConfig = 0;

    /*
     * Read the whole article first.  A NUL byte or a bare CR can make the
     * text we verify differ from what dreaderd acts on (C strings stop at a
     * NUL, the control handlers go by length), so such an article can't be
     * verified at all.  lib/pgp.c has already turned CRLF into LF.
     */

    {
	char *art = NULL;
	size_t artLen = 0;
	size_t n;
	size_t k;

	while ((n = fread(buf, 1, sizeof(buf), stdin)) > 0) {
	    if ((art = realloc(art, artLen + n + 1)) == NULL)
		exit(2);
	    memcpy(art + artLen, buf, n);
	    artLen += n;
	}
	if (art == NULL || artLen == 0)
	    exit(1);
	for (k = 0; k < artLen; ++k) {
	    if (art[k] == 0) {
		fprintf(stderr, "pgpverify: NUL byte in the article, can't verify\n");
		exit(3);
	    }
	    if (art[k] == '\r' && (k + 1 == artLen || art[k + 1] != '\n')) {
		fprintf(stderr, "pgpverify: bare CR in the article, can't verify\n");
		exit(3);
	    }
	}
	ArtPtr = art;
	ArtLeft = artLen;
    }

    /*
     * Scan headers in message
     */

    while (ArtGets(buf, sizeof(buf)) != NULL) {
	int l = strlen(buf);

	/*
	 * Blank line, end of headers: only a newline at the start of a line.
	 * A line longer than buf comes in pieces (nl is 0 until its newline),
	 * and the newline left over after a piece that filled buf ends that
	 * line, not the headers.  dreaderd (dreaderd/control.c) ends the
	 * headers at the first empty line, and both must split the article
	 * at the same place: what is verified here is what dreaderd acts on.
	 */
	if (nl && l == 1 && buf[0] == '\n')
	    break;

	/*
	 * check for end of previous header
	 */
	if (he && nl && buf[0] != ' ' && buf[0] != '\t') {
	    he = NULL;
	}

	/*
	 * create new header if necessary
	 */
	if (he == NULL) {		/* new header		      */
	    if ((he = malloc(sizeof(Header))) == NULL)
		exit(2);
	    nl = 1;
	    *PHe = he;
	    PHe = &he->he_Next;
	    he->he_Next = NULL;
	    if ((he->he_Name = malloc(1)) == NULL)
		exit(2);
	    he->he_Name[0] = 0;
	}

	/*
	 * append data buffer to header
	 */
	{
	    size_t r = strlen(he->he_Name);
	    char *name = realloc(he->he_Name, r + l + 1);

	    if (name == NULL)
		exit(2);
	    memcpy(name + r, buf, l + 1);
	    he->he_Name = name;
	}

	/*
	 * handle headers longer then our buffer size
	 */

	if (buf[l-1] != '\n')
	    nl = 0;
	else
	    nl = 1;
    }

    /*
     * Read the body: both verifiers need it after the headers.
     */

    {
	size_t n;

	while ((n = ArtRead(buf, sizeof(buf))) > 0) {
	    char *nb = realloc(Body, BodyLen + n + 1);

	    if (nb == NULL)
		exit(2);
	    Body = nb;
	    memcpy(Body + BodyLen, buf, n);
	    BodyLen += n;
	}
	if (Body == NULL && (Body = strdup("")) == NULL)
	    exit(2);
	Body[BodyLen] = 0;
    }

    /*
     * Extract X-PGP-Sig: header
     */

    if ((sig = FindHeader("X-PGP-Sig", NULL)) == NULL)
	exit(1);

    /*
     * Extract version and list of signed headers
     */

    version = strtok(sig, " \n");
    sheaders = strtok(NULL, " \n");
    signature = strtok(NULL, "");

    if (version == NULL || sheaders == NULL || signature == NULL)
	exit(2);

    /*
     * Each signed header, and X-PGP-Sig itself, must occur once.  We verify
     * the first occurrence, but dreaderd acts on the last Control:, From:
     * and Newsgroups:, so a duplicate could carry an unsigned value through
     * a good signature.  As INN's pgpverify, but case-insensitively, since
     * header names are (and dreaderd matches them that way).
     */

    if (CountHeader("X-PGP-Sig") > 1) {
	fprintf(stderr, "pgpverify: duplicate X-PGP-Sig header, can't verify\n");
	exit(3);
    }

    /*
     * The list of signed headers is the article's own, and the verifiers
     * write a header once for each time the list names it.  So a list that
     * names a header twice (compared without case, as header names are),
     * that has a name with a ':' in it, or that has more than PGPV_MAXSIGNED
     * names is refused here, before anything is written: a list that
     * repeated the name of a long header thousands of times made a temporary
     * file thousands of times the size of the article.  A header name has no
     * ':' (RFC 5322 3.6.8), and FindHeader() takes a name and the ':' after
     * it, so "X-A", "X-A:" and "X-A::" would be three names for the one
     * header line "X-A::: ...".  The check below counts the headers of the
     * article, not the names in the list.  Real signed control messages name
     * a few headers, each once (those in tests/e2e/testdata: six).
     */
    {
	char *copy = strdup(sheaders);
	char *names[PGPV_MAXSIGNED];
	char *name;
	int n = 0;
	int k;

	if (copy == NULL)
	    exit(2);
	for (name = strtok(copy, ","); name; name = strtok(NULL, ",")) {
	    if (strchr(name, ':') != NULL) {
		fprintf(stderr, "pgpverify: signed header name %s has a colon, can't verify\n", name);
		exit(3);
	    }
	    if (n == PGPV_MAXSIGNED) {
		fprintf(stderr, "pgpverify: more than %d signed headers, can't verify\n", PGPV_MAXSIGNED);
		exit(3);
	    }
	    for (k = 0; k < n; ++k) {
		if (strcasecmp(names[k], name) == 0) {
		    fprintf(stderr, "pgpverify: signed header %s listed twice, can't verify\n", name);
		    exit(3);
		}
	    }
	    names[n++] = name;
	}
	free(copy);
    }
    {
	char *copy = strdup(sheaders);
	char *name;

	if (copy == NULL)
	    exit(2);
	for (name = strtok(copy, ","); name; name = strtok(NULL, ",")) {
	    if (CountHeader(name) > 1) {
		fprintf(stderr, "pgpverify: duplicate signed header %s, can't verify\n", name);
		exit(3);
	    }
	}
	free(copy);
    }

    /*
     * Choose the verifier: the one given, else gpgv found on the system.
     */

    if (argcount == 0) {
	if ((prog = FindGpgv()) == NULL) {
	    fprintf(stderr, "pgpverify: no gpgv2, gpgv or gpgv1 found\n");
	    exit(2);
	}
	argv[argcount++] = (char *)prog;
	argv[argcount++] = (char *)strrchr(prog, '/') + 1;
	argv[argcount] = NULL;
    }

    /*
     * GnuPG only: gpgv (gpgv, gpgv1, gpgv2) or gpg, whose name starts with
     * "gpg".  gpg also trusts the keys in its own keyrings under HOME
     * (path_home/.gnupg: VerifyGpgv() runs the verifier with
     * HOME=path_home, NewsHome as read from diablo.config) and reads its
     * gpg.conf there; gpgv trusts only the keyring it is given
     * (README.PGP).  PGP 2.x ("pgp") is not supported: it signs
     * with MD5 and short RSA keys.
     */
    if (strcmp(argv[1], "pgp") == 0) {
	fprintf(stderr, "pgpverify: PGP 2.x is not supported: insecure (MD5, short RSA keys); use gpgv\n");
	exit(2);
    }
    if (strncmp(argv[1], "gpg", 3) != 0) {
	fprintf(stderr, "pgpverify: the verifier %s is not GnuPG's gpgv or gpg: not supported\n", argv[0]);
	exit(2);
    }
    r = VerifyGpgv(argv, keyring, version, sheaders, signature);
    exit(r);
}

/*
 * FindGpgv() - locate gpgv2, gpgv (GnuPG 2.x usually, 1.x on older
 *		systems and in pkgsrc's gnupg) or gpgv1 in the usual binary
 *		directories.  gpgv2 first: where both are installed, gpgv
 *		is often 1.4, which can't check newer key types (Ed25519).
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

/*
 * PutStripped() - write text with trailing blanks removed from each line,
 *		   as signcontrol and INN's pgpverify do (PGP's clear
 *		   signatures ignore trailing whitespace).
 */

static void
PutStripped(FILE *fo, const char *text)
{
    while (*text) {
	const char *eol = strchr(text, '\n');
	const char *end = eol ? eol : text + strlen(text);
	const char *e = end;

	while (e > text && (e[-1] == ' ' || e[-1] == '\t' || e[-1] == '\r'))
	    --e;
	fwrite(text, 1, e - text, fo);
	if (eol == NULL)
	    break;
	fputc('\n', fo);
	text = eol + 1;
    }
}

static void
TempError(const char *file)
{
    int error = errno;

    fprintf(stderr, "pgpverify: cannot write %s: %s\n", file, strerror(error));
    /* dreaderd does not keep stderr */
    logit(LOG_ERR, "pgpverify: cannot write %s: %s", file, strerror(error));
}

/*
 * sigTerm() - dreaderd ends a pgpverify that takes too long with SIGTERM
 *	       (lib/pgp.c, PGPSigner()): remove the temporary files, unless
 *	       -d2 keeps them, then end by the signal as without a handler.
 */
static void
sigTerm(int sigNo)
{
    if (DebugOpt < 2) {
	if (TempMsg != NULL)
	    unlink(TempMsg);
	if (TempSig != NULL)
	    unlink(TempSig);
    }
    signal(sigNo, SIG_DFL);
    raise(sigNo);
}

/* Close a temporary file.  Returns 0, with a message, when it could not be
 * written in full: the verifier would call the signature bad. */
static int
CloseTemp(FILE *fo, const char *file)
{
    int failed = ferror(fo);

    if (fclose(fo) != 0)
	failed = 1;
    if (failed)
	TempError(file);
    return(!failed);
}

/* Read one physical status line, draining it before reporting an overlong or
 * NUL-containing line.  A fragment must never be parsed as another record. */
static int
ReadGpgvStatusLine(FILE *fi, char *buf, size_t size)
{
    size_t len = 0;
    int c;
    int invalid = 0;

    while ((c = fgetc(fi)) != EOF && c != '\n') {
	if (c == '\0' || len + 1 >= size)
	    invalid = 1;
	else if (!invalid)
	    buf[len++] = c;
    }
    if (c == EOF && ferror(fi))
	return(-2);
    if (c == EOF && len == 0 && !invalid)
	return(0);
    buf[len] = '\0';
    return(invalid ? -1 : 1);
}

/*
 * VerifyGpgv() - verify with gpgv as a detached signature.
 *
 * The signed text is X-Signed-Headers, the signed headers, a blank line
 * and the body.  It goes into one temporary file, the ASCII-armored
 * signature into another, and gpgv reports the result on its status fd.
 * Only options gpgv 1.x and 2.x both understand are used.
 */

static int
VerifyGpgv(char **argv, const char *keyring, const char *version,
	   char *sheaders, const char *signature)
{
    const char *tmpdir = getenv("TMPDIR");
    static char msgfile[PATH_MAX];	/* static: sigTerm() has them too */
    static char sigfile[PATH_MAX];
    char homeenv[PATH_MAX];
    char defring[PATH_MAX];
    char *gargv[20];	/* up to 10 from argv, 6 of ours, NULL */
    char *env[2];
    char buf[4096];	/* at most 4095 status bytes per physical line */
    char whole[PGP_ADDR_MAX];	/* the signer's whole user ID, when it is a name, or "" */
    char addr[PGP_ADDR_MAX];	/* the address of the signer's user ID, or "" */
    char fpr[65];	/* the primary key's fingerprint, from VALIDSIG */
    int mfd;
    int sfd;
    int n;
    int fds[3] = { -1, -1, -1 };
    int r = 3;
    int line;
    int invalid = 0;
    int goodsigs = 0;
    int validsigs = 0;
    int insecure = 0;		/* GpgvInsecure() of the VALIDSIG line */
    pid_t pid;
    FILE *fo;
    FILE *fi;
    const char *name;
    sigset_t term;

    if (tmpdir == NULL || *tmpdir == 0)
	tmpdir = "/tmp";
    snprintf(msgfile, sizeof(msgfile), "%s/pgpverify.msg.XXXXXX", tmpdir);
    snprintf(sigfile, sizeof(sigfile), "%s/pgpverify.sig.XXXXXX", tmpdir);
    /*
     * SIGTERM waits until sigTerm() knows both files, and then comes
     * through, also when what started us had it blocked
     */
    sigemptyset(&term);
    sigaddset(&term, SIGTERM);
    sigprocmask(SIG_BLOCK, &term, NULL);
    rsignal(SIGTERM, sigTerm);
    if ((mfd = mkstemp(msgfile)) < 0) {
	TempError(msgfile);
	return(2);
    }
    TempMsg = msgfile;
    if ((sfd = mkstemp(sigfile)) < 0) {
	TempError(sigfile);
	close(mfd);
	unlink(msgfile);
	return(2);
    }
    TempSig = sigfile;
    sigprocmask(SIG_UNBLOCK, &term, NULL);

    /*
     * signed text
     */

    if ((fo = fdopen(mfd, "w")) == NULL) {
	close(mfd);
	close(sfd);
	unlink(msgfile);
	unlink(sigfile);
	return(2);
    }
    fprintf(fo, "X-Signed-Headers: %s\n", sheaders);
    for (name = strtok(sheaders, ","); name; name = strtok(NULL, ",")) {
	fprintf(fo, "%s:", name);
	PutStripped(fo, FindHeader(name, "\n"));
    }
    fprintf(fo, "\n");
    PutStripped(fo, Body);	/* including its final newline, as signed */
    if (!CloseTemp(fo, msgfile)) {
	close(sfd);
	unlink(msgfile);
	unlink(sigfile);
	return(2);
    }

    /*
     * ASCII-armored signature
     */

    if ((fo = fdopen(sfd, "w")) == NULL) {
	close(sfd);
	unlink(msgfile);
	unlink(sigfile);
	return(2);
    }
    fprintf(fo, "-----BEGIN PGP SIGNATURE-----\n");
    fprintf(fo, "Version: %s\n", version);
    fprintf(fo, "\n");
    for (name = signature; *name; ++name) {
	if (*name == ' ' || *name == '\t' || *name == '\r')
	    continue;
	fputc(*name, fo);
    }
    if (name > signature && name[-1] != '\n')
	fputc('\n', fo);
    fprintf(fo, "-----END PGP SIGNATURE-----\n");
    if (!CloseTemp(fo, sigfile)) {
	unlink(msgfile);
	unlink(sigfile);
	return(2);
    }

    /*
     * gpgv --status-fd 1 [--keyring K] sigfile msgfile
     *
     * Without -k, use <path_home>/pgp/trustedkeys.gpg when it exists, else
     * gpgv's default keyring under HOME (<path_home>/.gnupg/trustedkeys.*).
     */

    if (keyring == NULL) {
	snprintf(defring, sizeof(defring), "%s/pgp/trustedkeys.gpg", NewsHome);
	if (access(defring, R_OK) == 0)
	    keyring = defring;
    } else if (keyring[0] != '/') {
	/* gpgv looks for a relative --keyring in its GnuPG home, not here */
	char cwd[PATH_MAX];

	if (getcwd(cwd, sizeof(cwd)) != NULL) {
	    int n = snprintf(defring, sizeof(defring), "%s/%s", cwd, keyring);

	    if (n > 0 && (size_t)n < sizeof(defring))
		keyring = defring;
	}
    }
    n = 0;
    while (n < 10 && argv[n] != NULL) {
	gargv[n] = argv[n];
	++n;
    }
    gargv[n++] = "--status-fd";
    gargv[n++] = "1";
    if (keyring) {
	gargv[n++] = "--keyring";
	gargv[n++] = (char *)keyring;
    }
    gargv[n++] = sigfile;
    gargv[n++] = msgfile;
    gargv[n] = NULL;

    snprintf(homeenv, sizeof(homeenv), "HOME=%s", NewsHome);	/* path_home */
    env[0] = homeenv;
    env[1] = NULL;

    if (DebugOpt) {
	for (n = 0; gargv[n]; ++n)
	    fprintf(stderr, "gpgv argv[%d]=%s\n", n, gargv[n]);
    }

    pid = RunProgramPipe(fds, RPF_STDIN, gargv, env);
    if (pid <= 0) {
	unlink(msgfile);
	unlink(sigfile);
	return(2);
    }

    /*
     * [GNUPG:] GOODSIG <keyid> <user id>
     * [GNUPG:] VALIDSIG <fingerprint> ... [<primary key fingerprint>]
     */

    fpr[0] = 0;
    whole[0] = 0;
    addr[0] = 0;

    if ((fi = fdopen(fds[0], "r")) == NULL) {
	close(fds[0]);
	r = 2;		/* gpgv's answer cannot be read */
    }
    while (fi != NULL && (line = ReadGpgvStatusLine(fi, buf, sizeof(buf))) != 0) {
	if (line == -2) {
	    r = 2;		/* verifier output cannot be read */
	    break;
	}
	if (line == -1) {
	    invalid = 1;	/* reject an incomplete status record */
	    continue;
	}
	if (DebugOpt)
	    fprintf(stderr, ">> %s\n", buf);
	if (strncmp(buf, "[GNUPG:] GOODSIG ", 17) == 0 && ++goodsigs == 1 && r == 3) {
	    char *uid = strchr(buf + 17, ' ');

	    /*
	     * The user ID follows the key ID and one space, as gpgv writes it:
	     * "%" and control characters as %XX, which no name has.  Its names
	     * are the whole user ID and its address, when a verify- line can
	     * carry them.
	     */
	    if (uid && uid[1]) {
		PGPUserIdName(uid + 1, whole, sizeof(whole));
		PGPUserIdAddress(uid + 1, addr, sizeof(addr));
		r = 0;
	    }
	} else if (strncmp(buf, "[GNUPG:] VALIDSIG ", 18) == 0 && ++validsigs == 1) {
	    if (GpgvFingerprint(buf + 18, fpr, sizeof(fpr)) < 0)
		invalid = 1;	/* a key we can't name */
	    else
		insecure = GpgvInsecure(buf + 18);
	}
    }
    if (fi != NULL)
	fclose(fi);
    /*
     * One X-PGP-Sig carries one signature.  With more, the user ID and the
     * fingerprint could come from different keys.
     */
    if (goodsigs > 1 || validsigs > 1) {
	fprintf(stderr, "pgpverify: more than one signature, can't verify\n");
	invalid = 1;
    }
    {
	int status = 0;

	if (WaitChild(pid, &status) < 0) {
	    fprintf(stderr, "pgpverify: cannot get the exit status of %s: %s\n",
		argv[0], strerror(errno));
	    r = 2;		/* not verified without gpgv's exit status */
	} else {
	    if (r == 0 && !(WIFEXITED(status) && WEXITSTATUS(status) == 0))
		r = 3;
	    if (WIFEXITED(status) && WEXITSTATUS(status) == 9)
		r = 2;		/* RunProgramPipe could not exec it */
	}
    }
    if (invalid && r == 0)
	r = 3;
    if (r == 0 && fpr[0] == 0) {
	/* the answer starts with it, and a verify-<fingerprint> line compares it */
	fprintf(stderr, "pgpverify: %s reported a good signature but no key fingerprint (VALIDSIG): can't verify\n",
	    argv[0]);
	r = 2;
    }
    if (r == 0 && insecure) {
	/* not verified, as with PGP 2.x itself: whatever the verifier, never acted on */
	if (insecure == 1)
	    fprintf(stderr, "pgpverify: v3 key not supported: insecure (PGP 2.x: MD5, short RSA keys); "
		"the signing key %s is a version 3 key: can't verify\n", fpr);
	else if (insecure == 2)
	    fprintf(stderr, "pgpverify: MD5 signature not supported: insecure; the signature uses "
		"hash algorithm 1 (MD5): can't verify\n");
	else
	    fprintf(stderr, "pgpverify: %s gave no hash algorithm in its VALIDSIG line, so MD5 "
		"signatures cannot be refused: can't verify\n", argv[0]);
	r = 2;
    }
    if (r == 0) {
	/* the result is final: the fingerprint, then the names (see the top) */
	printf("%s\n", fpr);
	if (whole[0])
	    printf("%s\n", whole);
	if (addr[0])
	    printf("%s\n", addr);
    }
    if (DebugOpt < 2) {
	unlink(msgfile);
	unlink(sigfile);
    }
    return(r);
}

/*
 * GpgvFingerprint() - the fingerprint of the primary key from the fields of a
 *		       VALIDSIG status line: the tenth field when gpgv gives it
 *		       (the signature was made by a subkey, or any gpgv since
 *		       1.4), else the first (the signing key's).  Upper case,
 *		       32, 40 or 64 hex digits (32: a version 3 key, which
 *		       GpgvInsecure() refuses).  -1 when it has no such field.
 */
static int
GpgvFingerprint(const char *fields, char *fpr, size_t size)
{
    char copy[4096];
    char *f[10];
    char *tok;
    int nf = 0;
    const char *use;
    size_t n;
    size_t i;

    snprintf(copy, sizeof(copy), "%s", fields);
    for (tok = strtok(copy, " \t\r\n"); tok && nf < 10; tok = strtok(NULL, " \t\r\n"))
	f[nf++] = tok;
    if (nf == 0)
	return(-1);
    use = (nf == 10) ? f[9] : f[0];
    n = strspn(use, "0123456789ABCDEFabcdef");
    if (use[n] != 0 || (n != 32 && n != 40 && n != 64) || n >= size)
	return(-1);
    for (i = 0; i < n; ++i)
	fpr[i] = toupper((unsigned char)use[i]);
    fpr[n] = 0;
    return(0);
}

/*
 * GpgvInsecure() - whether gpgv reported a good signature that pgpverify
 *		    refuses as insecure, from the fields of its VALIDSIG
 *		    status line (GnuPG doc/DETAILS, the same in GnuPG 1.4
 *		    and 2.x): <signing key fingerprint> <date> <timestamp>
 *		    <expire> <sig version> <reserved> <pubkey algo> <hash
 *		    algo> <sig class> [<primary key fingerprint>].  Returns 1
 *		    for a version 3 (PGP 2.x) key, whose fingerprint has 32
 *		    hex digits (the signing key's or the primary key's), 2
 *		    for a signature made with MD5 (hash algorithm 1, RFC 4880
 *		    9.4), 3 when there is no hash algorithm field to tell,
 *		    else 0.  gpgv 2.1 and later read no version 3 keys and
 *		    reject MD5 by default.  gpgv 1.x still reads version 3
 *		    keys, and before 1.4.20 it accepts MD5 too.
 */
static int
GpgvInsecure(const char *fields)
{
    char copy[4096];
    char *f[10];
    char *tok;
    char *end;
    int nf = 0;
    int i;

    snprintf(copy, sizeof(copy), "%s", fields);
    for (tok = strtok(copy, " \t\r\n"); tok && nf < 10; tok = strtok(NULL, " \t\r\n"))
	f[nf++] = tok;
    for (i = 0; i < nf; i += 9) {	/* the first field and the tenth */
	if (strlen(f[i]) == 32 && strspn(f[i], "0123456789ABCDEFabcdef") == 32)
	    return(1);
    }
    if (nf < 8 || !isdigit((unsigned char)f[7][0]))
	return(3);
    if (strtol(f[7], &end, 10) == 1 && *end == 0)
	return(2);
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

/*
 * FindHeader() - header body (after the colon), matched case-insensitively
 *		  as header names are.
 */

/*
 * CountHeader() - how many headers called name (case-insensitive) the
 *		   article has.
 */
/*
 * fgets() and fread() on the article in memory: a line of at most size-1 bytes with its
 * newline, NULL at the end; up to size bytes.
 */
static char *
ArtGets(char *buf, size_t size)
{
    size_t n = 0;

    if (ArtLeft == 0)
	return(NULL);
    while (n + 1 < size && ArtLeft > 0) {
	char c = *ArtPtr++;

	--ArtLeft;
	buf[n++] = c;
	if (c == '\n')
	    break;
    }
    buf[n] = 0;
    return(buf);
}

static size_t
ArtRead(char *buf, size_t size)
{
    size_t n = ArtLeft < size ? ArtLeft : size;

    memcpy(buf, ArtPtr, n);
    ArtPtr += n;
    ArtLeft -= n;
    return(n);
}

static int
CountHeader(const char *name)
{
    Header *he;
    int l = strlen(name);
    int n = 0;

    for (he = HBase; he; he = he->he_Next) {
	if (strncasecmp(he->he_Name, name, l) == 0 && he->he_Name[l] == ':')
	    ++n;
    }
    return(n);
}

char *
FindHeader(const char *name, char *def)
{
    Header *he;
    int l = strlen(name);

    for (he = HBase; he; he = he->he_Next) {
	if (strncasecmp(he->he_Name, name, l) == 0 && he->he_Name[l] == ':')
	    break;
    }
    if (he)
	return(he->he_Name + l + 1);
    return(def);
}
