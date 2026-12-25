
/*
 * UTIL/DKP.C
 *
 * DKP -w filename [key tok=data]
 * DKP filename [key]
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"

/*
 * Read one line of any length from fi into *pbuf (grown as needed), without
 * its newline.  Returns 0 at the end of the input, else 1 (also for a last
 * line without a newline).  A line that cannot be stored (out of memory) is
 * skipped whole and reported, so its tail is never read as a line of its own.
 */
static int
readLine(FILE *fi, char **pbuf, size_t *psize)
{
    size_t len = 0;
    int c;
    int lost = 0;

    while ((c = getc(fi)) != EOF && c != '\n') {
	if (lost)
	    continue;
	if (len + 1 >= *psize) {
	    size_t nsize = (*psize) ? *psize * 2 : 1024;
	    char *nbuf = realloc(*pbuf, nsize);

	    if (nbuf == NULL) {
		lost = 1;
		continue;
	    }
	    *pbuf = nbuf;
	    *psize = nsize;
	}
	(*pbuf)[len++] = c;
    }
    if (c == EOF && len == 0 && !lost)
	return(0);
    if (lost) {
	fprintf(stderr, "Input line too long for memory, skipped\n");
	len = 0;
    }
    if (*pbuf != NULL)
	(*pbuf)[len] = 0;
    return(1);
}

/*
 * If root runs dkp, change to the user that owns the database and to the group
 * of the database (not to group 0), so that the trimmed file keeps both.  The
 * primary group of the user is kept too: only that one may be able to write to
 * the directory.  For a symbolic link this is the owner of the link, not of the
 * file it leads to.  A database that is owned
 * by root is opened as root, but not if it has more than one hard link.  A
 * database that does not exist (-w creates it) is created as root.  Returns
 * -1 when dkp must not go on.
 */
static int
BecomeOwner(const char *fileName)
{
    struct stat st;
    struct passwd *pw;
    gid_t gids[2];

    if (geteuid() != 0 || lstat(fileName, &st) < 0)
	return(0);
    if (st.st_uid == 0) {
	if (S_ISREG(st.st_mode) && st.st_nlink > 1) {
	    fprintf(stderr, "%s is owned by root and has more than one hard link; dkp does not open it\n",
		fileName);
	    return(-1);
	}
	return(0);
    }
    gids[1] = ((pw = getpwuid(st.st_uid)) != NULL) ? pw->pw_gid : st.st_gid;
    gids[0] = (st.st_gid != 0) ? st.st_gid : gids[1];
    if (setgroups(2, gids) < 0 || setgid(gids[0]) < 0 || setuid(st.st_uid) < 0) {
	fprintf(stderr, "Unable to become uid %lu, the owner of %s: %s\n",
		(unsigned long)st.st_uid, fileName, strerror(errno));
	return(-1);
    }
    return(0);
}

int
main(int ac, char **av)
{
    char *fileName = NULL;
    char *key = NULL;
    char *tokval = NULL;
    char *val;
    int i;
    int readMode = 0;
    int writeMode = 0;
    int forceSort = 0;
    int deleteMode = 0;
    int trimMode = 0;
    int skipBusy = 0;
    KPDB *db;

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];

	if (*ptr != '-') {
	    if (fileName == NULL)
		fileName = ptr;
	    else if (key == NULL)
		key = ptr;
	    else if (tokval == NULL)
		tokval = ptr;
	    continue;
	}
	ptr += 2;
	switch(ptr[-1]) {
	case 'd':
	    DebugOpt = 1;
	    break;
	case 'x':
	    deleteMode = 1;
	    break;
	case 'r':
	    readMode = 1;
	    break;
	case 'w':
	    readMode = 1;
	    writeMode = 1;
	    break;
	case 's':
	    forceSort = 1;
	    break;
	case 't':
	    trimMode = 1;
	    break;
	case 'B':
	    skipBusy = 1;
	    break;
	case 'V':
	    PrintVersion();
	    break;
	default:
	    break;
	}
    }

    if (skipBusy && (!trimMode || fileName == NULL)) {
	fprintf(stderr, "Usage: dkp -t -B filename\n");
	return(1);
    }
    if (fileName == NULL) {
	printf("DKP [-d] [-s] [-r] [-w] [-t [-B]] filename [key [tok=data]]\n");
	exit(0);
    }

    if (BecomeOwner(fileName) < 0)
	return(1);

    if (trimMode == 1) {
	/*
	 * trim file, remove dead entries.  Only works if there are no other
	 * users of the file.
	 */
	int fd = open(fileName, O_RDWR);

	forceSort = 1;

	if (fd >= 0) {
	    struct stat st, nst;
	    char *buf = malloc(strlen(fileName) + 32);
	    FILE *fi;
	    FILE *fo;
	    int tfd;
	    int failed = 0;

	    if (buf == NULL) {
		fprintf(stderr, "Unable to allocate temporary filename\n");
		close(fd);
		return(1);
	    }

	    if (hflock(fd, 0, XLOCK_EX|XLOCK_NB) < 0) {
		int error = errno;

		if (skipBusy && (error == EACCES || error == EAGAIN)) {
		    printf("Trim skipped: %s is busy\n", fileName);
		    close(fd);
		    free(buf);
		    return(0);
		}
		if (skipBusy) {
		    fprintf(stderr, "Unable to exclusively lock %s: %s\n",
			    fileName, strerror(error));
		    close(fd);
		    free(buf);
		    return(1);
		}
		printf("Unable to exclusively lock %s, someone else is using it\n", fileName);
		exit(1);
	    }
	    if (fstat(fd, &st) < 0 || st.st_nlink == 0) {
		printf("File was ripped out from under us, exiting\n");
		exit(1);
	    }
	    snprintf(buf, strlen(fileName) + 32, "%s.tmp%d", fileName, (int)getpid());
	    fi = fdopen(fd, "r");
	    if (fi == NULL) {
		fprintf(stderr, "Unable to read %s: %s\n", fileName, strerror(errno));
		close(fd);
		free(buf);
		return(1);
	    }
	    tfd = open(buf, O_WRONLY|O_CREAT|O_EXCL, 0640);
	    fo = (tfd >= 0) ? fdopen(tfd, "w") : NULL;
	    if (tfd >= 0 && fo == NULL) {
		int error = errno;
		close(tfd);
		unlink(buf);
		errno = error;
	    }
	    /*
	     * The new file keeps the group.  If this user cannot give it that
	     * group, the old file stays as it is; only group 0 may be lost.
	     */
	    if (fo && (fstat(tfd, &nst) < 0 || (nst.st_gid != st.st_gid &&
			fchown(tfd, (uid_t)-1, st.st_gid) < 0 && st.st_gid != 0))) {
		if (errno == EPERM)
		    fprintf(stderr, "%s was not trimmed.  Its group ID is %lu, and this user is not in that group.  To trim it, run as root: dkp -t %s\n",
			fileName, (unsigned long)st.st_gid, fileName);
		else
		    fprintf(stderr, "Unable to set the group of %s: %s\n", buf, strerror(errno));
		fclose(fo);
		unlink(buf);
		fclose(fi);
		free(buf);
		return(1);
	    }
	    if (fo) {
		int c;
		int bol = 1;	/* at the start of a record */
		int skip = 0;	/* the current record is deleted */
		int head = 1;	/* the file starts with a control line */
		off_t pos;

		/*
		 * Copy byte by byte: a record of any length is dropped up to
		 * and including its newline, and a NUL byte (a torn write)
		 * neither ends nor truncates a record, as it did with fgets()
		 * and strlen().
		 *
		 * The offsets of the sorted order (lib/kpdb.c) are those of
		 * the old file.  Until we have sorted the new one below, its
		 * control line says so in the cccccccc field: a program that
		 * opens the file before that sorts it.
		 */
		for (pos = 0; (c = getc(fi)) != EOF; ++pos) {
		    if (bol)
			skip = (c == '-');
		    if (pos < 2 && c != "$V"[pos])
			head = 0;
		    if (!skip && putc((head && pos >= 26 && pos < 34) ?
				    "0FFFFFFF"[pos - 26] : c, fo) == EOF)
			break;
		    bol = (c == '\n');
		}
		if (ferror(fi)) {
		    fprintf(stderr, "Error reading %s: %s\n", fileName, strerror(errno));
		    failed = 1;
		}
		if (ferror(fo)) {
		    fprintf(stderr, "Error writing %s\n", buf);
		    failed = 1;
		}
		if (fclose(fo) != 0) {
		    fprintf(stderr, "Error writing %s: %s\n", buf, strerror(errno));
		    failed = 1;
		}
		if (!failed && rename(buf, fileName) != 0) {
		    fprintf(stderr, "Unable to install %s: %s\n", buf, strerror(errno));
		    failed = 1;
		}
		if (failed)
		    unlink(buf);
		fclose(fi);
		free(buf);
		if (failed)
		    return(1);
	    } else {
		fprintf(stderr, "Unable to create %s: %s\n", buf, strerror(errno));
		fclose(fi);
		free(buf);
		return(1);
	    }
	} else {
	    fprintf(stderr, "Unable to open %s: %s\n", fileName, strerror(errno));
	    return(1);
	}
    }

    db = KPDBOpen(fileName, O_RDWR | ((writeMode) ? O_CREAT : 0));

    if (db == NULL) {
	fprintf(stderr, "Unable to open KPDB %s\n", fileName);
	exit(writeMode ? 1 : 0);
    }

    /* after a trim the first open has sorted, ours or another program's */
    if (forceSort)
	KPDBReSortIf(db, trimMode);

    if (key == NULL && (readMode || writeMode)) {
	char *buf = NULL;
	size_t bufSize = 0;

	/*
	 * A line of any length is one record: with fgets() into a fixed
	 * buffer the rest of a long line was taken as a record of its own.
	 */
	while (readLine(stdin, &buf, &bufSize)) {
	    char *key = (buf != NULL) ? strtok(buf, " \t\n") : NULL;
	    char *tokval = (key) ? strtok(NULL, " \t\n") : NULL;

	    if (deleteMode && key) {
		KPDBDelete(db, key);
	    } else if (writeMode && key && tokval && (val = strchr(tokval, '='))) {
		*val++ = 0;
		KPDBWrite(db, key, tokval, val, 0);
	    } else if (readMode && key) {
		const char *data;
		int dataLen;

		if ((data = KPDBReadRecord(db, key, 0, &dataLen)) == NULL) {
		    printf("key %s data <not-found>\n", key);
		} else {
		    printf("key %s data (%d) %*.*s", key, dataLen, dataLen, dataLen, data);
		}
	    }
	}
	free(buf);
    } else if (deleteMode && key) {
	KPDBDelete(db, key);
    } else if (writeMode && key && tokval && (val = strchr(tokval, '='))) {
	*val++ = 0;
	(void)KPDBWrite(db, key, tokval, val, 0);
    } else if (readMode && key) {
	const char *data;
	int dataLen;

	if ((data = KPDBReadRecord(db, key, 0, &dataLen)) == NULL) {	/* XXX not locking thru printf */
	    printf("<not found>\n");
	} else {
	    printf("key %s data (%d) %*.*s", key, dataLen, dataLen, dataLen, data);
	}
    }
    KPDBClose(db);
    return(0);
}

