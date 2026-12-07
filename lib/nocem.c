/*
 * LIB/NOCEM.C	- hand NoCeM notices from diablo and dreaderd to dnocem
 *		  (F-04 part 2)
 *
 * diablo (feedernocem) and dreaderd (readernocem) look at the articles
 * of the groups that nocemgroups matches.  A candidate (Subject starts
 * with "@@" and a word character, as INN's perl-nocem wants it; no
 * References header; a body line "@@BEGIN NCM HEADERS") is written, as
 * a plain article (no dot-stuffing, no terminating "."), into the
 * queue directory of the daemon's role under path_nocem: first under a
 * temporary name, which the runner ignores, then renamed to its final
 * name.  Then dnocem -Q is started on that directory, without waiting
 * for it: it processes the queue under a lock, so only one dnocem runs
 * per queue (see util/dnocem.c, QueueRun()).
 *
 * The writer renames the file into place BEFORE it starts dnocem, and
 * dnocem unlocks the queue BEFORE it looks at it once more: so either
 * the dnocem started here gets the lock and sees the file, or the
 * runner that held the lock when it tried looks again after it has let
 * the lock go, and finds the file.  Nothing is left behind.
 *
 * (c)Copyright 2026, the diablo-nntp maintainers.  Refer to the COPYRIGHT
 *    file in the base directory of this distribution for specific rights
 *    granted.
 */

#include "defs.h"

Prototype long NocemMaxArt(void);
Prototype const char *NocemMaxArtName(void);
Prototype int NocemGroupsMatch(const char *groups);
Prototype int NocemSubjectOK(const char *subject);
Prototype int NocemBodyHasMarker(const char *body, size_t len);
Prototype int NocemQueueOpen(const char *role, char *tmp, size_t tmpSize);
Prototype int NocemQueueCommit(const char *role, const char *tmp);
Prototype void NocemQueueAbort(const char *tmp);
Prototype int NocemQueueKick(const char *role);
Prototype int NocemQueueSave(const char *role, const char *art, size_t len, int wire, char *tmp, size_t tmpSize);

/*
 * NocemMaxArt() - the largest notice queued and read, in bytes:
 * feedermaxartsize, or with feedermaxartsize 0 (no limit for diablo)
 * the bytes a queue may hold (NOCEM_QUEUE_MAXBYTES).  NocemMaxArtName()
 * names it for a log line.
 */
long
NocemMaxArt(void)
{
    return((DOpts.FeederMaxArtSize > 0) ? (long)DOpts.FeederMaxArtSize :
	(long)NOCEM_QUEUE_MAXBYTES);
}

const char *
NocemMaxArtName(void)
{
    return((DOpts.FeederMaxArtSize > 0) ? "feedermaxartsize" :
	"the NoCeM queue size, as feedermaxartsize is 0");
}

/*
 * NocemGroupMatch() - does one group match the nocemgroups list?  The list
 * is a comma list of wildcards (WildCmp()); one that starts with '!' turns
 * a match off again; the last pattern that matches decides, as in INN's
 * uwildmat.
 */
static int
NocemGroupMatch(const char *group)
{
    const char *list = DOpts.NocemGroups ? DOpts.NocemGroups : "";
    char pat[MAXGNAME + 2];
    int r = 0;

    while (*list) {
	const char *e = strchr(list, ',');
	size_t l = e ? (size_t)(e - list) : strlen(list);
	int neg = 0;
	const char *p = list;

	if (l > 0 && *p == '!') {
	    neg = 1;
	    ++p;
	    --l;
	}
	if (l > 0 && l < sizeof(pat)) {
	    memcpy(pat, p, l);
	    pat[l] = 0;
	    if (WildCmp(pat, group) == 0)
		r = !neg;
	}
	if (e == NULL)
	    break;
	list = e + 1;
    }
    return(r);
}

/*
 * NocemGroupsMatch() - does any group of a Newsgroups: value (names
 * separated by commas or white space) match nocemgroups?
 */
int
NocemGroupsMatch(const char *groups)
{
    while (*groups) {
	char g[MAXGNAME];
	size_t l;

	while (*groups == ',' || *groups == ' ' || *groups == '\t' ||
	       *groups == '\r' || *groups == '\n')
	    ++groups;
	for (l = 0; groups[l] && groups[l] != ',' && groups[l] != ' ' &&
		groups[l] != '\t' && groups[l] != '\r' && groups[l] != '\n'; ++l)
	    ;
	if (l == 0)
	    break;
	if (l < sizeof(g)) {
	    memcpy(g, groups, l);
	    g[l] = 0;
	    if (NocemGroupMatch(g))
		return(1);
	}
	groups += l;
    }
    return(0);
}

/*
 * NocemSubjectOK() - INN's rule: the Subject (blanks before it skipped)
 * starts with "@@" and a letter, digit or underscore.
 */
int
NocemSubjectOK(const char *s)
{
    while (*s == ' ' || *s == '\t')
	++s;
    return(s[0] == '@' && s[1] == '@' &&
	(isalnum((unsigned char)s[2]) || s[2] == '_'));
}

/*
 * NocemBodyHasMarker() - has the body a line that starts with
 * "@@BEGIN NCM HEADERS" (or "- @@BEGIN NCM HEADERS", dash-escaped)?
 */
int
NocemBodyHasMarker(const char *b, size_t len)
{
    static const char m[] = "@@BEGIN NCM HEADERS";
    size_t ml = sizeof(m) - 1;
    size_t i = 0;

    while (i < len) {
	size_t s = i;

	if (len - s >= 2 && b[s] == '-' && b[s + 1] == ' ')
	    s += 2;
	if (len - s >= ml && memcmp(b + s, m, ml) == 0)
	    return(1);
	while (i < len && b[i] != '\n')
	    ++i;
	++i;
    }
    return(0);
}

static int nocemRunner(const char *role, const char *dir);

/* the queue directory of a role ("feeder", "reader"), made if missing */
static const char *
queueDir(const char *role, char *buf, size_t size)
{
    const char *home = PatExpand(NocemHomePat);

    if (snprintf(buf, size, "%s/%s", home, role) >= (int)size)
	return(NULL);
    if (mkdir(home, 0755) < 0 && errno != EEXIST)
	return(NULL);
    if (mkdir(buf, 0755) < 0 && errno != EEXIST)
	return(NULL);
    return(buf);
}

/*
 * NocemQueueOpen() - a new temporary file in the queue of role, when the
 * queue has room (fewer than NOCEM_QUEUE_MAXFILES files and
 * NOCEM_QUEUE_MAXBYTES bytes waiting).  Its name goes to tmp.  Returns
 * the descriptor, or -1 (logged) when the notice is dropped; for a full
 * queue dnocem is started on it all the same.
 */
int
NocemQueueOpen(const char *role, char *tmp, size_t tmpSize)
{
    static int seq;
    char dir[PATH_MAX];
    DIR *d;
    struct dirent *de;
    int files = 0;
    off_t bytes = 0;
    int fd;

    if (queueDir(role, dir, sizeof(dir)) == NULL) {
	logit(LOG_ERR, "nocem: cannot make the %s queue under %s: %s",
	    role, PatExpand(NocemHomePat), strerror(errno));
	return(-1);
    }
    if ((d = opendir(dir)) == NULL) {
	logit(LOG_ERR, "nocem: cannot read %s: %s", dir, strerror(errno));
	return(-1);
    }
    while ((de = readdir(d)) != NULL) {
	char path[PATH_MAX];
	struct stat st;

	if (de->d_name[0] == '.')
	    continue;
	++files;
	if (snprintf(path, sizeof(path), "%s/%s", dir, de->d_name) < (int)sizeof(path) &&
	    stat(path, &st) == 0)
	    bytes += st.st_size;
    }
    closedir(d);
    if (files >= NOCEM_QUEUE_MAXFILES || bytes >= NOCEM_QUEUE_MAXBYTES) {
	logit(LOG_NOTICE, "nocem: %s queue full (%d files, %lld bytes): notice dropped",
	    dir, files, (long long)bytes);
	/*
	 * dnocem is started all the same (it exits at once when one runs):
	 * a queue that filled up while it could not run drains
	 */
	(void)nocemRunner(role, dir);
	return(-1);
    }
    if (snprintf(tmp, tmpSize, "%s/.tmp.%d.%d", dir, (int)getpid(), ++seq) >= (int)tmpSize)
	return(-1);
    if ((fd = open(tmp, O_WRONLY|O_CREAT|O_EXCL|O_TRUNC, 0640)) < 0) {
	logit(LOG_ERR, "nocem: cannot create %s: %s", tmp, strerror(errno));
	return(-1);
    }
    return(fd);
}

/*
 * NocemQueueKick() - a daemon's master at its start: when the queue of role
 * holds a notice (one left after an error, or by a daemon that stopped),
 * start dnocem -Q on it, as for a new notice.  Returns 1 if started.
 */
int
NocemQueueKick(const char *role)
{
    char dir[PATH_MAX];
    DIR *d;
    struct dirent *de;
    int waiting = 0;

    if (snprintf(dir, sizeof(dir), "%s/%s", PatExpand(NocemHomePat), role) >= (int)sizeof(dir) ||
	(d = opendir(dir)) == NULL)
	return(0);		/* no queue yet: nothing waits */
    while ((de = readdir(d)) != NULL) {
	if (de->d_name[0] != '.') {
	    waiting = 1;
	    break;
	}
    }
    closedir(d);
    if (!waiting)
	return(0);
    logit(LOG_NOTICE, "nocem: notices wait in %s: starting dnocem", dir);
    return(nocemRunner(role, dir) == 0);
}

void
NocemQueueAbort(const char *tmp)
{
    if (tmp != NULL && tmp[0])
	unlink(tmp);
}

/*
 * NocemQueueCommit() - rename the temporary file tmp of role to its final
 * name (time, pid, sequence: the runner takes them in name order), then
 * start "dbin/dnocem -Q <queue> <actions> -C <diablo.config>" in diablo's
 * home without waiting for it: a child forks dnocem and exits at once, and
 * is reaped here, so dnocem is no child of the daemon (dreaderd's master
 * stops on a child it does not know).  dnocem runs as the daemon's user
 * with its environment.  Waits only until dnocem's exec is done.  Returns
 * 0 if dnocem was started; when dbin/dnocem is not executable, the second
 * fork fails or the exec does, that is logged and the notice stays queued.
 */
int
NocemQueueCommit(const char *role, const char *tmp)
{
    static unsigned seq;
    char dir[PATH_MAX];
    char final[PATH_MAX];

    if (queueDir(role, dir, sizeof(dir)) == NULL ||
	/*
	 * all three fields of a fixed width, so that name order is time
	 * order, and within one second and one process the queue order
	 * (pid_t and the sequence fit 10 digits)
	 */
	snprintf(final, sizeof(final), "%s/%010lu.%010lu.%010u", dir,
	    (unsigned long)time(NULL), (unsigned long)getpid(), ++seq) >= (int)sizeof(final) ||
	rename(tmp, final) < 0) {
	logit(LOG_ERR, "nocem: cannot queue %s: %s", tmp, strerror(errno));
	unlink(tmp);
	return(-1);
    }
    return(nocemRunner(role, dir));
}

/*
 * nocemRunner() - start dbin/dnocem -Q on the queue dir of role, as
 * NocemQueueCommit() describes.  Returns 0 if it was started.
 */
static int
nocemRunner(const char *role, const char *dir)
{
    char prog[PATH_MAX];
    char *argv[12];
    int ac = 0;
    pid_t pid;
    int st[2];
    int status = 0;
    int reader = (strcmp(role, "reader") == 0);

    snprintf(prog, sizeof(prog), "%s/dbin/dnocem", NewsHome);
    argv[ac++] = "dnocem";
    argv[ac++] = "-Q";
    argv[ac++] = (char *)dir;
    if (reader) {
	argv[ac++] = "-r";
    } else {
	argv[ac++] = "-h";
	argv[ac++] = "-p";
	if (DOpts.FeederNocemSpool)
	    argv[ac++] = "-s";
    }
    if (DiabloConfigFile != NULL) {
	argv[ac++] = "-C";
	argv[ac++] = (char *)DiabloConfigFile;
    }
    argv[ac] = NULL;

    /*
     * dnocem must be there: else the notice stays queued, and the next
     * one (or dnocem -Q by hand) takes it.
     */
    if (access(prog, X_OK) < 0) {
	logit(LOG_ERR, "nocem: %s is not executable (%s): the notice stays in %s",
	    prog, strerror(errno), dir);
	return(-1);
    }
    /*
     * The grandchild reports a failed exec through st (closed at a good
     * exec, as openProg() in lib/log.c does): it cannot log itself, as it
     * has closed the daemon's descriptors, the log's among them.
     */
    if (pipe(st) < 0) {
	logit(LOG_ERR, "nocem: cannot start %s: pipe: %s", prog, strerror(errno));
	return(-1);
    }
    fflush(stdout);
    fflush(stderr);
    if ((pid = fork()) == 0) {
	pid_t pid2;

	close(st[0]);
	if ((pid2 = fork()) != 0)
	    _exit(pid2 < 0 ? 2 : 0);
	{
	    long maxfd = sysconf(_SC_OPEN_MAX);
	    int fd;
	    int rep = st[1];

	    /* the report pipe out of the way of 0, 1 and 2 */
	    if (rep < 3 && (rep = fcntl(st[1], F_DUPFD, 3)) < 0)
		_exit(127);
	    if (maxfd < 0 || maxfd > 65536)
		maxfd = 65536;
	    for (fd = 0; fd < maxfd; ++fd) {
		if (fd != rep)
		    close(fd);
	    }
	    (void)fcntl(rep, F_SETFD, FD_CLOEXEC);
	    {
		/* diablo may hold SIGHUP and SIGALRM while it commits */
		sigset_t none;

		sigemptyset(&none);
		sigprocmask(SIG_SETMASK, &none, NULL);
	    }
	    if ((fd = open("/dev/null", O_RDWR)) >= 0) {
		if (fd != 0)
		    dup2(fd, 0);
		dup2(0, 1);
		dup2(0, 2);
	    }
	    setsid();
	    execv(prog, argv);
	    {
		int cerr = errno;

		if (write(rep, &cerr, sizeof(cerr)) < 0)
		    ;	/* nothing more it can do */
	    }
	    _exit(127);
	}
    }
    close(st[1]);
    if (pid < 0) {
	logit(LOG_ERR, "nocem: cannot start %s: fork: %s", prog, strerror(errno));
	close(st[0]);
	return(-1);
    }
    while (waitpid(pid, &status, 0) < 0 && errno == EINTR)
	;
    if (!WIFEXITED(status) || WEXITSTATUS(status) != 0) {
	logit(LOG_ERR, "nocem: cannot start %s: the second fork failed: the notice stays in %s",
	    prog, dir);
	close(st[0]);
	return(-1);
    }
    /* end of file at the exec, or the errno of a failed one */
    {
	int cerr = 0;
	ssize_t n;

	do {
	    n = read(st[0], &cerr, sizeof(cerr));
	} while (n < 0 && errno == EINTR);
	close(st[0]);
	if (n == sizeof(cerr)) {
	    logit(LOG_ERR, "nocem: cannot start %s: exec: %s: the notice stays in %s",
		prog, strerror(cerr), dir);
	    return(-1);
	}
    }
    return(0);
}

/*
 * NocemQueueSave() - write the article art (len bytes) of role into a new
 * temporary file of its queue (its name to tmp); NocemQueueCommit() queues
 * it, NocemQueueAbort() drops it.  With wire set the article is in wire
 * format (CR LF, dot-stuffed, maybe with its terminating "." line): the
 * dots are taken off and the terminator left out.  Returns 0 if saved.
 */
int
NocemQueueSave(const char *role, const char *art, size_t len, int wire, char *tmp, size_t tmpSize)
{
    FILE *fo;
    int fd;
    size_t i = 0;

    tmp[0] = 0;
    if (len > (size_t)NocemMaxArt()) {
	logit(LOG_NOTICE, "nocem: notice of %lu bytes dropped: more than %ld bytes (%s)",
	    (unsigned long)len, NocemMaxArt(), NocemMaxArtName());
	return(-1);
    }
    if ((fd = NocemQueueOpen(role, tmp, tmpSize)) < 0) {
	tmp[0] = 0;
	return(-1);
    }
    if ((fo = fdopen(fd, "w")) == NULL) {
	close(fd);
	NocemQueueAbort(tmp);
	tmp[0] = 0;
	return(-1);
    }
    while (i < len) {
	size_t e = i;

	while (e < len && art[e] != '\n')
	    ++e;
	if (e < len)
	    ++e;		/* with its LF */
	if (wire) {
	    /* the terminator: "." CR LF as the last line */
	    if (e == len && e - i == 3 && memcmp(art + i, ".\r\n", 3) == 0)
		break;
	    if (art[i] == '.')
		++i;
	}
	fwrite(art + i, 1, e - i, fo);
	i = e;
    }
    if (fflush(fo) != 0 || ferror(fo)) {
	logit(LOG_ERR, "nocem: cannot write %s: %s", tmp, strerror(errno));
	fclose(fo);
	NocemQueueAbort(tmp);
	tmp[0] = 0;
	return(-1);
    }
    /* a failed fclose (EIO, a deferred NFS write error) loses the copy too */
    if (fclose(fo) != 0) {
	logit(LOG_ERR, "nocem: cannot write %s: %s", tmp, strerror(errno));
	NocemQueueAbort(tmp);
	tmp[0] = 0;
	return(-1);
    }
    return(0);
}
