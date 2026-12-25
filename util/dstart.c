
/*
 * UTIL/DSTART.C - start diablo or dreaderd
 *
 *	This is a startup program for the diablo/dreaderd daemons.
 *
 *	It opens the listen port as root, switches uid/gid and then
 *	executes diablo or dreaderd from the dbin directory. It is
 *	designed to be run suid, although there are no guarantees
 *	as to its security. It should be no worse than the current
 *	method of starting diablo as root.
 *
 *	Note that it only handles a single bind() address. It seems
 *	dreaderd allows multiple binds. Oh well, start dreaderd as
 *	root if that is needed.
 */

#include "defs.h"

/* "dstart run" passes signals on to the program */
static volatile pid_t RunPid;

static void
runSignal(int sig)
{
    if (RunPid > 0)
	kill(RunPid, sig);
}

/*
 * The program gets its output only for writing: a terminal on fd (1 or 2) is
 * as a rule open for reading too, so it is opened again.  Returns -1 when that
 * is not possible; the program is not run then.
 */
static int
outputOnly(int fd)
{
    const char *tty;
    int nfd;

    if (!isatty(fd))
	return(0);
    if ((tty = ttyname(fd)) == NULL ||
				(nfd = open(tty, O_WRONLY | O_NOCTTY)) < 0 ||
				(nfd != fd && dup2(nfd, fd) < 0)) {
	fprintf(stderr, "dstart: cannot reopen the terminal: %s.  Run the command again with 2>&1 | cat\n",
		strerror(errno));
	return(-1);
    }
    if (nfd != fd)
	close(nfd);
    return(0);
}

/*
 * Runs a program as the user and group news: "dstart run <path> [args]".
 * diablo-ctl uses it when root runs diablo-ctl.  Only root can use it, and not
 * if dstart is installed set-gid.
 * The program keeps no rights of root: no other group, no open file but its
 * output (standard input is /dev/null; a terminal is opened again for writing
 * only, see outputOnly()), and an environment of its own with a
 * fixed PATH, HOME, and of the caller's the DIABLO_* variables, DREADERD_OPTS
 * and those for the language, the time zone and the terminal type.  It runs in
 * a session of its own, so it has no controlling terminal; HUP, INT, QUIT and
 * TERM are passed on to it.  If HUP is ignored (nohup), the program ignores it
 * too.  The exit status is the program's, 128 and the signal that
 * ended it, 127 when it cannot be started, or 126 when nothing was run.
 */
static int
runAsNews(char **av)
{
    static const int sigs[] = { SIGHUP, SIGINT, SIGQUIT, SIGTERM };
    static const char *keep[] = { "DIABLO_", "DREADERD_OPTS=", "LANG=", "LC_", "TZ=", "TERM=" };
    extern char **environ;
    char *env[256];
    char home[PATH_MAX + 8];
    struct passwd *pw;
    struct group *gr;
    gid_t gid;
    long maxfd = sysconf(_SC_OPEN_MAX);
    int i, n = 0, fd, status;
    pid_t pid;
    sigset_t block, old;
    struct sigaction sa;

    if (av[0] == NULL || av[0][0] != '/') {
	fprintf(stderr, "dstart: \"run\" needs the full path of the program\n");
	return(126);
    }
    if (getuid() != 0 || geteuid() != 0 || getgid() != getegid()) {
	fprintf(stderr, "dstart: \"run\" can only be used by root, and not when dstart is installed set-gid\n");
	return(126);
    }
    if ((pw = getpwnam("news")) == NULL || (gr = getgrnam("news")) == NULL) {
	fprintf(stderr, "dstart: the user news or the group news does not exist\n");
	return(126);
    }
    fflush(stdout);
    if (outputOnly(1) < 0 || outputOnly(2) < 0)
	return(126);
    snprintf(home, sizeof(home), "HOME=%s", pw->pw_dir);
    gid = gr->gr_gid;
    if (pw->pw_uid == 0 || setgroups(1, &gid) < 0 || setgid(gid) < 0 ||
	setuid(pw->pw_uid) < 0 || getuid() != pw->pw_uid ||
	geteuid() != pw->pw_uid || getegid() != gid || setuid(0) == 0) {
	fprintf(stderr, "dstart: cannot become news: %s\n", strerror(errno));
	return(126);
    }

    env[n++] = "PATH=/usr/bin:/bin:/usr/sbin:/sbin";
    env[n++] = home;
    for (i = 0; environ[i] != NULL && n < (int)arysize(env) - 1; ++i) {
	int k;

	for (k = 0; k < (int)arysize(keep); ++k) {
	    if (strncmp(environ[i], keep[k], strlen(keep[k])) == 0) {
		env[n++] = environ[i];
		break;
	    }
	}
    }
    env[n] = NULL;

    if (maxfd < 0 || maxfd > 65536)
	maxfd = 65536;
    for (fd = 3; fd < maxfd; ++fd)
	close(fd);
    if (chdir("/") < 0 || (fd = open("/dev/null", O_RDONLY)) < 0 ||
							dup2(fd, 0) < 0) {
	fprintf(stderr, "dstart: /dev/null: %s\n", strerror(errno));
	return(126);
    }
    if (fd > 2)
	close(fd);

    /* a signal that comes before RunPid is set waits until then */
    sigemptyset(&block);
    for (i = 0; i < (int)arysize(sigs); ++i)
	sigaddset(&block, sigs[i]);
    sigprocmask(SIG_BLOCK, &block, &old);
    for (i = 0; i < (int)arysize(sigs); ++i) {
	if (sigs[i] == SIGHUP && sigaction(SIGHUP, NULL, &sa) == 0 && sa.sa_handler == SIG_IGN)
	    continue;
	rsignal(sigs[i], runSignal);
    }
    if ((pid = fork()) < 0) {
	fprintf(stderr, "dstart: fork: %s\n", strerror(errno));
	return(126);
    }
    if (pid == 0) {
	setsid();
	for (i = 0; i < (int)arysize(sigs); ++i) {
	    if (sigaction(sigs[i], NULL, &sa) == 0 && sa.sa_handler != SIG_IGN)
		signal(sigs[i], SIG_DFL);
	}
	sigprocmask(SIG_SETMASK, &old, NULL);
	execve(av[0], av, env);
	fprintf(stderr, "dstart: cannot run %s: %s\n", av[0], strerror(errno));
	_exit(127);
    }
    RunPid = pid;
    sigprocmask(SIG_SETMASK, &old, NULL);
    while (waitpid(pid, &status, 0) < 0) {
	if (errno != EINTR) {
	    fprintf(stderr, "dstart: waitpid: %s\n", strerror(errno));
	    return(126);
	}
    }
    return(WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status));
}

int	TxBufSize;
int	RxBufSize;
char	*NewsBindHost = NULL;
char	*NewsService = "nntp";

int
main(int ac, char **av)
{
    char *argv[257];
    char *env[1];
    char buf[64];
    int i;
    int n;
    int lfd;
    int configOpt = 0;		/* -C on the command line */
    /*
     * 1 when started set-id (dstart(8) says not to install it so), taken
     * before the identity change below; see where -C is added for the
     * daemon.
     */
    int setId = (getuid() != geteuid() || getgid() != getegid());

    if (ac >= 2 && strcmp(av[1], "run") == 0)
	return(runAsNews(av + 2));

    if (ac < 2 || (strcmp(av[1], "diablo") != 0 &&
					strcmp(av[1], "dreaderd") != 0)) {
	fprintf(stderr, "Usage: %s diablo|dreaderd [options]\n", av[0]);
	fprintf(stderr, "       %s run /path/of/program [arguments]\n", av[0]);
	exit(1);
    }

    /*
     * argv[] below takes the program, "-b<fd>", "-C" and a file name when
     * dstart adds them, av[2..ac-1] and a NULL.
     */
    if (ac + 2 >= (int)arysize(argv)) {
	fprintf(stderr, "%s: too many arguments (%d, at most %d)\n",
		av[0], ac - 1, (int)arysize(argv) - 4);
	exit(1);
    }

    LoadDiabloConfig(ac, av);

    /*
     * Options
     */

    {
	int i;
	char *p;

	for (i = 2; i < ac; ++i) {
	    char *ptr = av[i];

	    if (*ptr != '-')
		continue;
	    ptr += 2;
	    switch(ptr[-1]) {
	    case 'B':
		if (*ptr == 0)
		    ptr = av[++i];
		if ((p = strrchr(ptr, ':')) != NULL) {
		    *p++ = 0;
		    NewsService = p;
		    NewsBindHost = strdup(SanitiseAddr(ptr));
		} else { 
		    NewsBindHost = strdup(SanitiseAddr(ptr));
		}
		break;
	    case 'C':
		configOpt = 1;
		if (*ptr == 0)
		    ++i;
		break;
	    case 'P':
		if (*ptr == 0)
		    ptr = av[++i];
		if ((p = strrchr(ptr, ':')) != NULL) {
		    *p++ = 0;
		    NewsService = p;
		    NewsBindHost = strdup(SanitiseAddr(ptr));
		} else { 
		    NewsService = ptr;
		}
		break;
	    case 'R':
		RxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		if (RxBufSize < 4096)
		    RxBufSize = 4096;
		break;
	    case 'T':
		TxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		break;
	    case 'V':
		PrintVersion();
		break;
	    }
	}
    }

    {
	struct sockaddr_in sin;
	/*
	 * listen socket for news
	 */
	memset(&sin, 0, sizeof(sin));
	lfd = socket(AF_INET, SOCK_STREAM, 0);

	if (lfd < 0) {
	    perror("socket");
	    exit(1);
	}

	{
	    int on = 1;
	    setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, (void *)&on, sizeof(on));
	    setsockopt(lfd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on));
	}
	if (TxBufSize) {
	    setsockopt(lfd, SOL_SOCKET, SO_SNDBUF, (void *)&TxBufSize, sizeof(int));
	}
	if (RxBufSize) {
	    setsockopt(lfd, SOL_SOCKET, SO_RCVBUF, (void *)&RxBufSize, sizeof(int));
	}

	if (NewsBindHost == NULL)
	    sin.sin_addr.s_addr = INADDR_ANY;
	else if (strtol(NewsBindHost, NULL, 0) > 0) {
	    sin.sin_addr.s_addr = inet_addr(NewsBindHost);
	} else {
	    struct hostent *he;

	    if ((he = gethostbyname(NewsBindHost)) != NULL) {
		sin.sin_addr = *(struct in_addr *)he->h_addr;
	    } else {
		fprintf(stderr, "Unknown host for bindhost option: %s\n",
								NewsBindHost);
		exit(1);
	    }
	}
        sin.sin_port = strtol(NewsService, NULL, 0);
	if (sin.sin_port == 0) {
	    struct servent *se;
	    se = getservbyname(NewsService, NULL);
	    if (se == NULL) {
		fprintf(stderr, "Unknown service name: %s\n", NewsService);
		exit(1);
	    }
	    sin.sin_port = se->s_port;
	} else {
	    sin.sin_port = htons(sin.sin_port);
	}
	sin.sin_family = AF_INET;
	if (bind(lfd, (struct sockaddr *)&sin, sizeof(sin)) < 0) {
	    perror("bind");
	    exit(1);
	}
    }
    printf("Listening on %s:%s\n",
			NewsBindHost ? NewsBindHost : "ALL", NewsService);

#if NONBLK_ACCEPT_BROKEN
    /* HPUX is broken, see lib/config.h */
#else
    fcntl(lfd, F_SETFL, O_NONBLOCK);
#endif

    /*
     * change my uid/gid
     */
 
    {
        struct passwd *pw = getpwnam("news");
        struct group *gr = getgrnam("news");
        gid_t gid;
 
        if (pw == NULL) {
            perror("getpwnam('news')");
            exit(1);
        }
        if (gr == NULL) {
            perror("getgrnam('news')");
            exit(1);
        }
        gid = gr->gr_gid;
        /*
         * Only root can change identity.  A non-root start keeps running
         * as the invoking user, as it always has; a failure while root
         * must not leave the daemon running with root privileges.
         */
        if (geteuid() == 0) {
            if (setgroups(1, &gid) < 0) {
                perror("dstart: setgroups(news)");
                exit(1);
            }
            if (setgid(gr->gr_gid) < 0) {
                perror("dstart: setgid(news)");
                exit(1);
            }
            if (setuid(pw->pw_uid) < 0) {
                perror("dstart: setuid(news)");
                exit(1);
            }
        }
    }

    if (strcmp(av[1], "diablo") == 0)
	argv[0] = strdup(PatExpand("%s/dbin/diablo"));
    else
	argv[0] = strdup(PatExpand("%s/dbin/dreaderd"));
    sprintf(buf, "-b%d", lfd);
    argv[1] = buf;
    n = 2;
    /*
     * The daemon gets an empty environment, so a DIABLO_CONFIG_PATH does
     * not reach it, and it would read the default diablo.config.  The file
     * dstart read through DIABLO_CONFIG_PATH is passed on as -C instead.
     * With a -C on the command line nothing is added: that one is passed
     * on below, as before.  Nor in a set-id dstart: there the environment
     * is the invoking user's, and the daemon gets only what is on the
     * command line, as before.
     */
    if (!configOpt && !setId && getenv("DIABLO_CONFIG_PATH") != NULL &&
	DiabloConfigFile != NULL) {
	argv[n++] = "-C";
	argv[n++] = (char *)DiabloConfigFile;
    }
    av += 2;
    for (i=2; i<ac; i++)
	argv[n++] = *av++;
    argv[n] = NULL;
    env[0] = NULL;
    execve(argv[0], argv, env);
    fprintf(stderr, "diablostart cant exec %s: %s\n", argv[0], strerror(errno));
    _exit(1);
    return(0);
}
