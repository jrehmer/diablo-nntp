
/*
 * DICMD.C	- diablo command issuer
 *
 * Issue one or more commands to the diablo parent
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 */

#include "defs.h"

static FILE *fi;
static FILE *fo;

/*
 * connectMaster() - open fi and fo on the UNIX domain socket of diablo
 */
static void
connectMaster(void)
{
    struct sockaddr_un soun;
    int ufd;
    const char *sockpath;

    memset(&soun, 0, sizeof(soun));

    if ((ufd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0) {
	perror("udom-socket");
	exit(1);
    }
    soun.sun_family = AF_UNIX;
    sockpath = PatRunExpand(DiabloSocketPat);
    if (strlen(sockpath) >= sizeof(soun.sun_path)) {
	fprintf(stderr, "socket path too long: %s\n", sockpath);
	exit(1);
    }
    snprintf(soun.sun_path, sizeof(soun.sun_path), "%s", sockpath);
    stprintf("connecting to %s", soun.sun_path);
    if (connect(ufd, (struct sockaddr *)&soun, offsetof(struct sockaddr_un, sun_path[strlen(soun.sun_path)+1])) < 0) {
	perror("udom-connect");
	exit(1);
    }
    stprintf("connected to %s", soun.sun_path);
    fo = fdopen(dup(ufd), "w");
    fi = fdopen(ufd, "r");
}

/*
 * readReply() - read a reply, close the connection, and print the reply;
 *		 the "." line that ends it only with dot.  Returns 0 when
 *		 that line came, else 1.
 */
static int
readReply(int dot)
{
    char buf[256];
    int tty = isatty(fileno(stdout));
    int bol = 1;	/* a line longer than buf comes in pieces (D-127) */
    int r = 1;
    char *reply = NULL;
    size_t len = 0;

    while (r && fgets(buf, sizeof(buf), fi) != NULL) {
	size_t n = strlen(buf);

	stprintf("received %s", buf);
	if (bol && strcmp(buf, ".\n") == 0) {
	    r = 0;
	    if (!dot)
		break;
	}
	bol = (n > 0 && buf[n - 1] == '\n');
	if (tty) {
	    printf("%s", buf);
	    continue;
	}
	/*
	 * For a pager or a file: read it all first.  diablo does nothing
	 * else until its reply is taken (D-538).
	 */
	if ((reply = realloc(reply, len + n + 1)) == NULL) {
	    perror("dicmd");
	    exit(1);
	}
	memcpy(reply + len, buf, n + 1);
	len += n;
    }
    fclose(fi);
    fclose(fo);
    fo = NULL;
    if (reply != NULL)
	printf("%s", reply);
    free(reply);
    return(r);
}

int
main(int ac, char **av)
{
    char buf[256];
    int r = 0;

    LoadDiabloConfig(ac, av);

    if (ac == 1) {
	/*
	 * A line longer than buf comes in pieces (D-127): send them all
	 * before reading the reply.
	 */
	while(fgets(buf, sizeof(buf), stdin) != NULL) {
	    size_t n = strlen(buf);

	    /* diablo gives no reply to an empty line */
	    if (fo == NULL && buf[strspn(buf, " \t\r\n")] == 0)
		continue;
	    r = 1;
	    /*
	     * A connection for each command: diablo does nothing else
	     * while it waits for the next one on an open connection, and
	     * soon closes it (D-538).
	     */
	    if (fo == NULL)
		connectMaster();
	    stprintf("sending %s", buf);
	    fprintf(fo, "%s", buf);
	    fflush(fo);
	    if (n > 0 && buf[n - 1] == '\n')
		r = readReply(1);
	}
    } else {
	int i;
	int sent = 0;

	connectMaster();
	for (i = 1; i < ac; ++i) {
	    char *ptr = av[i];
	    if (sent == 0 && *ptr == '-') {
		/* options before the command: skip -C file */
		if (ptr[1] == 'C' && ptr[2] == 0)
		    ++i;
		continue;
	    }
	    stprintf("sending %s%s", sent ? " " : "", ptr);
	    fprintf(fo, "%s%s", sent++ ? " " : "", ptr);
	}
	fprintf(fo, "\n");
	fprintf(fo, "quit\n");
	fflush(fo);
	r = readReply(0);
    }
    return(r);
}

