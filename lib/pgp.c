
/*
 * PGP.C	- run pgpverify
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 *
 */

#include "defs.h"

Prototype const char *PGPVerify(Control *ctl, const char *art, int artLen);
Prototype const char *PGPSigner(const char *art, int artLen, char *signer, int signerSize, int *pcannot);
Prototype const char *PGPSignerMatches(Control *ctl, const char *key, const char *signer, int *pcannot);
Prototype int PGPKeyIsFingerprint(const char *key);
Prototype int PGPSignerAccepted(const char *key, const char *signer);
Prototype int PGPUserIdAddress(const char *uid, char *addr, size_t size);
Prototype int PGPUserIdName(const char *uid, char *name, size_t size);

/*
 * PGPKeyIsFingerprint() - whether the <key> of a verify-<key> line of
 * dcontrol.ctl is a key fingerprint: 40 (OpenPGP v4) or 64 (v5, v6) hex
 * digits, in either case, without spaces.  32 hex digits are the fingerprint
 * of a version 3 (PGP 2.x) key, which is not supported (PGPKeyIsV3()).  Any
 * other <key> is a name: a whole user ID or the e-mail address in one
 * (PGPSignerMatches()).
 */
int
PGPKeyIsFingerprint(const char *key)
{
    size_t n = 0;

    if (key == NULL)
	return(0);
    while (isxdigit((unsigned char)key[n]))
	++n;
    return(key[n] == 0 && (n == 40 || n == 64));
}

/*
 * PGPKeyIsV3() - whether the <key> of a verify-<key> line is the fingerprint
 * of a version 3 (PGP 2.x) key: 32 hex digits.  Such keys are insecure (MD5,
 * short RSA keys); pgpverify refuses their signatures, and a line naming one
 * is refused (PGPSignerMatches()).
 */
static int
PGPKeyIsV3(const char *key)
{
    size_t n = 0;

    if (key == NULL)
	return(0);
    while (isxdigit((unsigned char)key[n]))
	++n;
    return(key[n] == 0 && n == 32);
}

/*
 * PGPNameByte() - whether c may be in a name a verify- line of dcontrol.ctl
 * gives a key by: printable ASCII other than a space, '"', "%" (gpgv writes
 * "%" and control characters in its status lines as %XX, so such a name could
 * not be compared as written), ",", ":" or "=" (a verify- line could not carry
 * them: ":" separates its fields, "," its actions, and "=" starts a log file
 * name).
 */
static int
PGPNameByte(int c)
{
    return(c > ' ' && c < 0x7f && c != '"' && c != '%' && c != ',' && c != ':' && c != '=');
}

/*
 * PGPUserIdAddress() - the e-mail address of a user ID: the text between "<"
 * and ">" when the user ID ends with it, as in "Control
 * <control@eternal-september.org>" (control@eternal-september.org).  A verify-<key>
 * line whose key is that address, byte for byte, names the key, and any other
 * key in the keyring with that name (PGPSignerMatches()).  pgpverify takes the
 * address from the user ID the verifier reports for the signing key (its
 * primary user ID unless that is revoked or expired).  Returns
 * 0 with the address in addr (size bytes), else -1 and addr "": the user ID
 * has no "<", more than one "<" or ">", text after the ">", or an address
 * that is empty, too long for addr, does not have exactly one "@" with text
 * on both sides, or has a byte a name cannot have (PGPNameByte()).  A user ID
 * that is only an address, without "<" and ">", has none here: it is a name
 * as a whole (PGPUserIdName()).
 */
int
PGPUserIdAddress(const char *uid, char *addr, size_t size)
{
    const char *lt;
    const char *gt;
    const char *p;
    int at = 0;

    if (size > 0)
	addr[0] = 0;
    if (uid == NULL || (lt = strchr(uid, '<')) == NULL || strchr(lt + 1, '<') != NULL)
	return(-1);
    if ((gt = strchr(uid, '>')) == NULL || gt < lt || gt[1] != 0)
	return(-1);
    if (gt - lt - 1 <= 0 || (size_t)(gt - lt - 1) >= size)
	return(-1);
    for (p = lt + 1; p < gt; ++p) {
	if (*p == '@')
	    ++at;
	else if (!PGPNameByte((unsigned char)*p))
	    return(-1);
    }
    if (at != 1 || lt[1] == '@' || gt[-1] == '@')
	return(-1);
    memcpy(addr, lt + 1, gt - lt - 1);
    addr[gt - lt - 1] = 0;
    return(0);
}

/*
 * PGPUserIdName() - the user ID uid as a whole, when a verify- line can name
 * a key by it: not empty, shorter than size, and every byte one a name can
 * have (PGPNameByte(): no spaces), as "news.announce.newgroups" or
 * "control@usenet-fr.news.eu.org".  Returns 0 with it in name (size bytes),
 * else -1 and name "".  A user ID with a space, such as "Control
 * <control@eternal-september.org>", is named by its address (PGPUserIdAddress())
 * or by the key's fingerprint.
 */
int
PGPUserIdName(const char *uid, char *name, size_t size)
{
    size_t n = 0;

    if (size > 0)
	name[0] = 0;
    if (uid == NULL)
	return(-1);
    while (uid[n] && PGPNameByte((unsigned char)uid[n]))
	++n;
    if (n == 0 || uid[n] != 0 || n >= size)
	return(-1);
    memcpy(name, uid, n + 1);
    return(0);
}

/*
 * PGPSignerParse() - split pgpverify's answer (see PGPSignerMatches()),
 * copied into buf (cut to size bytes) and cut there into its lines: *pfpr is
 * the first line, the fingerprint, names[] the lines after it, *pn of them.
 * Returns 0 for an answer as pgpverify gives it: a fingerprint
 * (PGPKeyIsFingerprint()), then at most two lines, each a name
 * (PGPUserIdName()).  -1 when the first line is no fingerprint, -2 when
 * another line is not a name, or there are more lines; *pn is then 0.
 */
static int
PGPSignerParse(const char *signer, char *buf, size_t size, const char **pfpr,
    const char *names[2], int *pn)
{
    char *line[4];		/* fingerprint, two names, and one too many */
    char name[PGP_ADDR_MAX];
    char *p;
    int n = 0;
    int i;

    snprintf(buf, size, "%s", signer);
    line[n++] = buf;
    while (n < 4 && (p = strchr(line[n - 1], '\n')) != NULL) {
	*p = 0;
	line[n++] = p + 1;
    }
    *pfpr = line[0];
    *pn = 0;
    if (!PGPKeyIsFingerprint(line[0]))
	return(-1);
    if (n == 4)
	return(-2);
    for (i = 1; i < n; ++i) {
	if (PGPUserIdName(line[i], name, sizeof(name)) < 0) {
	    *pn = 0;
	    return(-2);
	}
	names[(*pn)++] = line[i];
    }
    return(0);
}

/*
 * PGPSignerAccepted() - whether a verify-<key> line accepts the signer
 * (pgpverify's answer), by the rules of PGPSignerMatches(), but without
 * logging anything: 1 when it does, else 0.  A checkgroups uses it to decide
 * whether the newgroup or rmgroup line of a group would accept the key that
 * signed the checkgroups, so lines naming that key by its fingerprint, by
 * its whole user ID or by the address in it count as the same key.
 */
int
PGPSignerAccepted(const char *key, const char *signer)
{
    char buf[PGP_SIGNER_MAX];
    const char *fpr;
    const char *names[2];
    int n;
    int i;

    if (key == NULL || signer == NULL || PGPKeyIsV3(key))
	return(0);
    if (PGPSignerParse(signer, buf, sizeof(buf), &fpr, names, &n) < 0)
	return(0);
    if (PGPKeyIsFingerprint(key))
	return(strcasecmp(fpr, key) == 0);
    for (i = 0; i < n; ++i) {
	if (strcmp(names[i], key) == 0)
	    return(1);
    }
    return(0);
}

/*
 * PGPVerify()
 *
 * cat article | pgpverify.  If the output of the program is non-null it
 * names the key that made the good signature, which we compare against the
 * control verification string (PGPSignerMatches()).
 *
 * Return:
 *	NULL	success
 *	string	failure (return error template)
 */

#if DIABLO_PGP_SUPPORT

#define PGP_TIMEOUT	30	/* seconds for one run of pgpverify */
#define PGP_KILLWAIT	2	/* then seconds from SIGTERM to SIGKILL */

static int WaitChild(pid_t pid, int *wstatus);
static int PgpLimitReached(void);
static void sigAlrmPgp(int sigNo);

static volatile pid_t PgpPid;			/* pgpverify, and its process group */
static volatile sig_atomic_t PgpTimedOut;	/* the time limit was reached */

const char *
PGPVerify(Control *ctl, const char *art, int artLen)
{
    char signer[PGP_SIGNER_MAX];
    const char *badCmd = PGPSigner(art, artLen, signer, sizeof(signer), NULL);

    if (badCmd == NULL)
	badCmd = PGPSignerMatches(ctl, ctl->ct_Verify, signer, NULL);
    return(badCmd);
}

/*
 * PGPSignerMatches() - whether the signer that PGPSigner() returned is the
 * key that a verify-<key> line names.  signer is pgpverify's answer: the
 * fingerprint of the signing key's primary key, then a line for each name a
 * verify- line can give the key: its whole user ID as gpgv reports it (the
 * key's primary user ID unless that is revoked or expired), when that has
 * no space (PGPUserIdName()), and the e-mail address between "<" and ">" at
 * its end (PGPUserIdAddress()).  An answer with anything else is refused
 * (PGPSignerParse()).
 *
 *	verify-<fingerprint>	the signer's fingerprint must be that one
 *				(letter case does not matter): one key.  A line
 *				with 32 hex digits names a version 3 (PGP 2.x)
 *				key and is always refused, with a log line
 *				(PGPKeyIsV3()).
 *	verify-<name>		the name must be one of the signer's, compared
 *				whole, byte for byte (upper and lower case
 *				differ), whichever key in the keyring signed:
 *				every key in the keyring is trusted for the
 *				names of the user ID gpgv reports for it, so an
 *				old and a new key of a hierarchy both work while
 *				it changes keys.  A part of a user ID, such as
 *				its first word, is no name.
 *
 * Returns NULL when it matches, else why not.  *pcannot (if not NULL) is set
 * when the line cannot be checked at all (a version 3 key fingerprint, an
 * answer without a fingerprint or with lines pgpverify does not print), as
 * opposed to a different signer: a checkgroups line then leaves its groups
 * alone.
 */
const char *
PGPSignerMatches(Control *ctl, const char *key, const char *signer, int *pcannot)
{
    char buf[PGP_SIGNER_MAX];
    const char *fpr;
    const char *names[2];
    int n;
    int i;
    int parsed;
    FILE *fo = ctl ? ctl->ct_LogFo : NULL;

    if (pcannot)
	*pcannot = 0;
    if (key == NULL)
	key = "";
    /* the same parsing and decisions as PGPSignerAccepted() */
    parsed = PGPSignerParse(signer, buf, sizeof(buf), &fpr, names, &n);
    if (DebugOpt)
	printf("pgp signer:%s:%d:%d names: verify-%s\n", fpr, parsed, n, key);

    if (PGPKeyIsV3(key)) {
	const char *shown = PGPKeyIsFingerprint(fpr) ? fpr : "(no fingerprint reported)";

	logit(LOG_NOTICE, "dcontrol.ctl: verify-%s names a version 3 (PGP 2.x) key fingerprint "
	    "(32 hex digits): not supported, insecure (MD5, short RSA keys), control message "
	    "refused.  It was signed by key %s", key, shown);
	if (fo)
	    fprintf(fo, ">> verify-%s names a version 3 (PGP 2.x) key fingerprint (32 hex "
		"digits): not supported, insecure (MD5, short RSA keys): refused.  Signed by "
		"key %s\n", key, shown);
	if (pcannot)
	    *pcannot = 1;
	return("verify- line names a version 3 (PGP 2.x) key: not supported\n");
    }
    if (parsed == -1) {
	/* pgpverify always gives it with a good signature: an answer without it is not one */
	if (pcannot)
	    *pcannot = 1;
	return("pgp verification gave no key fingerprint\n");
    }
    if (parsed < 0) {
	if (pcannot)
	    *pcannot = 1;
	return("pgp verification gave lines that are no names\n");
    }
    if (PGPKeyIsFingerprint(key)) {
	if (strcasecmp(fpr, key) != 0)
	    return("pgp parsed ok, but key fingerprint did not match\n");
	return(NULL);
    }
    for (i = 0; i < n; ++i) {
	if (strcmp(names[i], key) == 0)
	    return(NULL);	/* a key with that name signed */
    }
    return("pgp parsed ok, but label did not match\n");
}

/*
 * PGPSigner() - run pgpverify on the article once: NULL and pgpverify's answer
 * in signer (see PGPSignerMatches()), or the failure.  An answer that does not
 * fit into signer is a failure, it is not cut.  *pcannot (if not
 * NULL) is set when the signature could not be checked at all (pgpverify not
 * runnable, its exit status 2, its exit status cannot be read, or it took too
 * long), as opposed to a missing or bad signature.  pgpverify is waited for
 * with WaitChild(): a run whose exit status cannot be read is not verified.
 *
 * pgpverify has PGP_TIMEOUT seconds, from its start to its exit status: the
 * caller's other connections wait meanwhile.  Then sigAlrmPgp(), or
 * WaitChild(), ends it and what it started (they have a process group of their
 * own), which also ends the write, read or wait here, and the signature could
 * not be checked (*pcannot).
 *
 * pgpverify is given "-C <file>", the diablo.config this program read
 * (DiabloConfigFile, an absolute path), before the pgpverifyargs: it takes
 * path_home from it, for the default keyring and the verifier's HOME.  It
 * would get DIABLO_CONFIG_PATH from our environment, but not a -C given to
 * dreaderd (dstart starts dreaderd with an empty environment and -C).
 */
const char *
PGPSigner(const char *art, int artLen, char *signer, int signerSize, int *pcannot)
{
    const char *badCmd = "Unable to exec pgp verification program\n";
    char *pargv[13];	/* PgpVerifyArgs (10 at most), -C, the file, NULL */
    int pac = 0;
    int k;
    int cannot = 1;
    int fds[3];
    pid_t pid;

    if (DebugOpt) {
	int i = 0;
	while (i < 10 && DOpts.PgpVerifyArgs[i] != NULL) {
	    printf("PgpverifyArg[%d]=%s\n", i, DOpts.PgpVerifyArgs[i]);
	    i++;
	}
    }

    /* pargv[0] is the path to exec, pargv[1] the name it runs as */
    for (k = 0; k < 10 && DOpts.PgpVerifyArgs[k] != NULL; ++k) {
	pargv[pac++] = DOpts.PgpVerifyArgs[k];
	if (k == 1 && DiabloConfigFile != NULL) {
	    pargv[pac++] = "-C";
	    pargv[pac++] = (char *)DiabloConfigFile;
	}
    }
    pargv[pac] = NULL;

    if ((pid = RunProgramPipe(fds, RPF_STDIN|RPF_STDOUT|RPF_PGROUP,
					pargv, NULL)) > 0) {
	/*
	 * write article to pgpverify, result answer
	 */
	char buf[PGP_SIGNER_MAX];
	int n;
	int lcr = 0;
	FILE *fo = fdopen(fds[1], "w");
	struct sigaction sa;
	struct sigaction osa;
	sigset_t alrm;
	sigset_t omask;

	PgpPid = pid;
	PgpTimedOut = 0;
	memset(&sa, 0, sizeof(sa));
	sa.sa_handler = sigAlrmPgp;
	sa.sa_flags = SA_RESTART;
	sigemptyset(&sa.sa_mask);
	sigaction(SIGALRM, &sa, &osa);
	/* what started dreaderd can have left it blocked */
	sigemptyset(&alrm);
	sigaddset(&alrm, SIGALRM);
	sigprocmask(SIG_UNBLOCK, &alrm, &omask);
	alarm(PGP_TIMEOUT);

	for (n = 0; n < artLen; ++n) {
	    if (lcr == 0 && art[n] == '\r') {
		lcr = 1;
		continue;
	    }
	    if (art[n] == '\n')
		lcr = 0;
	    if (lcr) {
		fputc('\r', fo);
	    }
	    fputc((int)(uint8)art[n], fo);
	    lcr = 0;
	}
	fflush(fo);
	if (ferror(fo) && !PgpTimedOut)
	    logit(LOG_ERR, "write error sending article to pgpverify");
	fclose(fo);

	{
	    int v = 0;
	    int full;
	    for (n = 0; n < sizeof(buf); n += v) {
		v = read(fds[0], buf + n, sizeof(buf) - n);
		if (v <= 0)
		    break;
	    }
	    full = (n == sizeof(buf));	/* the answer may go on: too long */

	    if (n > 0 && buf[n-1] == '\n')
		--n;
	    if (n > 0 && buf[n-1] == '\r')
		--n;
	    if (n == sizeof(buf))
		--n;
	    buf[n] = 0;

	    /*
	     * pgpverify's exit status says whether the answer is a signer,
	     * or why there is none.
	     */
	    close(fds[0]);
	    fds[0] = -1;
	    {
		int status = 0;
		int waited;
		int err;

		/*
		 * No handler from here on: WaitChild() looks for the
		 * alarm itself.  One that is still to come is dropped
		 * (SIG_IGN) before the old handling is back.
		 */
		sigprocmask(SIG_BLOCK, &alrm, NULL);
		waited = WaitChild(pid, &status);
		err = errno;
		alarm(0);
		signal(SIGALRM, SIG_IGN);
		sigaction(SIGALRM, &osa, NULL);
		sigprocmask(SIG_SETMASK, &omask, NULL);

		pid = -1;
		if (PgpTimedOut) {
		    char id[1024];
		    char what[256];

		    if (CanLockFindHeader(art, artLen, "Message-ID", id, sizeof(id)) <= 0)
			snprintf(id, sizeof(id), "(no Message-ID)");
		    /* an article with only a Supersedes: header has none */
		    if (CanLockFindHeader(art, artLen, "Control", what, sizeof(what)) <= 0)
			snprintf(what, sizeof(what), "not shown");
		    logit(LOG_ERR, "pgpverify was not done within %d seconds: "
			"%s (Control: %s) is not verified", PGP_TIMEOUT, id + strspn(id, " \t"),
			what + strspn(what, " \t"));
		    badCmd = "pgp verification program took too long\n";
		} else if (waited < 0) {
		    logit(LOG_ERR, "cannot get the exit status of %s: %s",
			DOpts.PgpVerifyArgs[0], strerror(err));
		    badCmd = "cannot get the exit status of the pgp verification program\n";
		} else if (!WIFEXITED(status)) {
		    ;			/* killed: "Unable to exec" stands */
		} else if (WEXITSTATUS(status) == 0 && n && (full || n >= signerSize)) {
		    badCmd = "pgp verification gave a signer too long to compare\n";
		} else if (WEXITSTATUS(status) == 0 && n) {
		    /*
		     * a good signature: the answer is the signer
		     */
		    snprintf(signer, signerSize, "%s", buf);
		    badCmd = NULL;
		    cannot = 0;
		} else {
		    switch (WEXITSTATUS(status)) {
		    case 0:
			badCmd = "pgp verification gave no signer\n";
			break;
		    case 1:
			badCmd = "pgp signature header (X-PGP-Sig) missing\n";
			cannot = 0;
			break;
		    case 3:
			badCmd = "pgp signature bad, or signer key not in keyring\n";
			cannot = 0;
			break;
		    default:
			badCmd = "pgp header parsing failed, or verifier not runnable\n";
			break;
		    }
		}
	    }
	}
	if (fds[0] >= 0)
	    close(fds[0]);
	if (pid > 0) {
	    int status;

	    WaitChild(pid, &status);
	}
    } else {
	logit(LOG_ERR, "Unable to run %s", DOpts.PgpVerifyArgs[0]);
    }
    if (pcannot)
	*pcannot = (badCmd != NULL && cannot);
    return(badCmd);
}

/*
 * sigAlrmPgp() - pgpverify took too long while the article is written or the
 *		  answer read: SIGTERM to its process group (it removes its
 *		  temporary files), and SIGKILL if it is still there PGP_KILLWAIT
 *		  seconds later.  WaitChild() does the rest.
 */
static void
sigAlrmPgp(int sigNo)
{
    int e = errno;

    kill(-PgpPid, PgpTimedOut ? SIGKILL : SIGTERM);
    PgpTimedOut = 1;
    alarm(PGP_KILLWAIT);
    errno = e;
}

/*
 * WaitChild() - wait for pgpverify (pid) to end, again after EINTR.  Its answer
 *		 is read, so it ends within a moment; when the time limit is
 *		 reached, before or here (SIGALRM is blocked and then pending),
 *		 SIGKILL ends it and what it started.  Its process group is only
 *		 signalled while it has not been waited for: until then the
 *		 number cannot belong to another one.
 *		 Returns 0 with its wait status in *wstatus, or -1 with
 *		 errno set when waitpid() gives no status for it (for
 *		 example ECHILD when the process runs with SIGCHLD ignored:
 *		 the system then keeps no status).  *wstatus is not to be
 *		 used then.
 */
static int
WaitChild(pid_t pid, int *wstatus)
{
    pid_t r;
    int err;

    for (;;) {
	if (PgpLimitReached())
	    kill(-pid, SIGKILL);
	r = waitpid(pid, wstatus, WNOHANG);
	if (r == pid || (r < 0 && errno != EINTR))
	    break;
	usleep(1000);
    }
    /*
     * An alarm up to here counts, also one that came just after the status:
     * a message is rather not verified than verified too late.  pgpverify
     * has ended by itself then, and no signal is sent any more.
     */
    err = errno;
    PgpLimitReached();
    errno = err;
    return(r == pid ? 0 : -1);
}

/*
 * PgpLimitReached() - whether the time limit was reached: sigAlrmPgp() has run,
 *		       or SIGALRM, which WaitChild()'s caller blocks, is pending.
 */
static int
PgpLimitReached(void)
{
    sigset_t pend;

    sigemptyset(&pend);
    if (sigpending(&pend) == 0 && sigismember(&pend, SIGALRM) == 1)
	PgpTimedOut = 1;
    return(PgpTimedOut);
}

#endif

