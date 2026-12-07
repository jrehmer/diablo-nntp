/*-
 * Copyright (c) 2011 MoreUSENET, LLC
 * All rights reserved.
 *
 * Redistribution and use in source and binary forms, with or without
 * modification, are permitted provided that the following conditions
 * are met:
 * 1. Redistributions of source code must retain the above copyright
 *    notice, this list of conditions and the following disclaimer.
 * 2. Redistributions in binary form must reproduce the above copyright
 *    notice, this list of conditions and the following disclaimer in the
 *    documentation and/or other materials provided with the distribution.
 *
 * THIS SOFTWARE IS PROVIDED BY THE AUTHOR AND CONTRIBUTORS ``AS IS'' AND
 * ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
 * IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
 * ARE DISCLAIMED.  IN NO EVENT SHALL THE AUTHOR OR CONTRIBUTORS BE LIABLE
 * FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
 * DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS
 * OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION)
 * HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT
 * LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY
 * OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF
 * SUCH DAMAGE.
 *
 * $Id: dgzip.c,v 1.2 2011/05/17 04:42:55 jgreco Exp $
 */




#include "defs.h"

#include <stdio.h>
#include <string.h>
#include <sys/types.h>
#include <sys/stat.h>
#include <limits.h>
#include <fcntl.h>
#include <stdlib.h>

#define	ZBUFFER		1048576
#define	GZIP_MAGIC0	0x1F
#define	GZIP_MAGIC1	0x8B
#define	ORIG_NAME	0x08
#define	OS_TYPECODE	0x03

#define	LOWBYTE(x)	((x) & 0xff)


Prototype int diablo_minigzip(char *file);
Prototype int dominigzip(int ifd, int ofd, const char *outbase, uint32_t mtime, off_t *osize);
Prototype int SpoolGunzip(int fd, off_t off, char *buf, int len);
Prototype const char *GzErrorText(const char *msg);
Prototype int GzReadError(gzFile f, const char **msg);
Prototype int GzReadEnd(gzFile f, const char **msg);

/*
 * GzErrorText() - zlib's gzerror() text without the "<fd:N>: " that zlib
 * puts first for a gzdopen()ed descriptor; the caller names the file.
 * Other text is returned as it is.
 */
const char *
GzErrorText(const char *msg)
{
    const char *e;

    if (msg != NULL && strncmp(msg, "<fd:", 4) == 0 &&
	(e = strstr(msg, ">: ")) != NULL)
	return(e + 3);
    return(msg);
}

#ifndef USE_ZLIB

/*
 * Built without zlib (./configure --without-zlib): nothing is compressed.
 */
int
dominigzip(int ifd, int ofd, const char *outbase, uint32_t mtime, off_t *osizep)
{
	errno = ENOSYS;
	return(-1);
}

int
diablo_minigzip(char *file)
{
	errno = ENOSYS;
	return(-1);
}

int
SpoolGunzip(int fd, off_t off, char *buf, int len)
{
	errno = ENOSYS;
	return(-1);
}

#else

/*
 * GzReadError() - the error zlib recorded on f, or Z_OK (also for
 * Z_BUF_ERROR, the end of the input), with its text (GzErrorText()) in
 * *msg.  Call it after a gzread() that returned all that was asked for,
 * or after a read loop ends: zlib 1.3.2 returns the data it decoded before
 * an error and only records the error, so a bad gzip trailer (CRC32,
 * ISIZE), checked in the call that writes the last byte, leaves the full
 * length.  Only for builds with zlib.
 */
int
GzReadError(gzFile f, const char **msg)
{
    int zerr = Z_OK;
    const char *m = gzerror(f, &zerr);

    if (zerr == Z_BUF_ERROR)
	zerr = Z_OK;
    if (msg != NULL)
	*msg = (zerr == Z_OK) ? NULL : GzErrorText(m);
    return(zerr);
}

/*
 * GzReadEnd() - GzReadError() after a gzread() that returned a whole
 * spool article from its own gzip member (opened with "rG"), once one
 * more byte was asked for.  zlib stops when the output is full and checks
 * the trailer (CRC32, ISIZE) only once it has read it: when the trailer
 * is not yet in its input (read in GZBUFSIZE, 8 KB, pieces from the start
 * of the member), the whole article comes back and a bad trailer is never
 * looked at.  The extra byte makes zlib read the rest of the member.
 * What follows it (the NUL terminator, the next article's spool header,
 * or the end of the file) is not gzip, and zlib takes it for the end of
 * the data without an error.  A byte read means that the member holds
 * more than the article: Z_DATA_ERROR.  Only for builds with zlib.
 */
int
GzReadEnd(gzFile f, const char **msg)
{
    char c;

    if (gzread(f, &c, 1) == 1) {
	if (msg != NULL)
	    *msg = "the article is longer than its header says";
	return(Z_DATA_ERROR);
    }
    return(GzReadError(f, msg));
}

static int syncDirOf(const char *path);

int
dominigzip(int ifd, int ofd, const char *outbase, uint32_t mtime, off_t *osizep)
{
	z_stream z;
	char *obuf, *ibuf;
	off_t nin = 0, nout = 0;
	ssize_t rval;
	int i, error;
	uLong crc;

	if (! ((obuf = malloc(ZBUFFER)))) {
		return(-1);
	}
	if (! ((ibuf = malloc(ZBUFFER)))) {
		free(obuf);
		return(-1);
	}

	memset((void *)&z, 0, sizeof(z));
	z.zfree = Z_NULL;
	z.zalloc = Z_NULL;
	z.opaque = 0;

	i = snprintf(obuf, ZBUFFER, "%c%c%c%c%c%c%c%c%c%c%s", 
		     GZIP_MAGIC0, GZIP_MAGIC1, Z_DEFLATED,
		     *outbase ? ORIG_NAME : 0, LOWBYTE(mtime),
		     LOWBYTE(mtime >> 8), LOWBYTE(mtime >> 16),
		     LOWBYTE(mtime >> 24), 2, OS_TYPECODE, outbase);
	i++;

	z.next_out = (unsigned char *)obuf + i;
	z.avail_out = ZBUFFER - i;

	if (((error = deflateInit2(&z, 9, Z_DEFLATED, (-MAX_WBITS), 8, Z_DEFAULT_STRATEGY))) != Z_OK) {
		free(ibuf);
		free(obuf);
		return(-1);
	}
	crc = crc32(0L, Z_NULL, 0);
	for (;;) {
		if (! z.avail_out) {
			if (write(ofd, obuf, ZBUFFER) != ZBUFFER) {
				free(ibuf);
				free(obuf);
				return(-1);
			}
			nout += ZBUFFER;
			z.next_out = (unsigned char *)obuf;
			z.avail_out = ZBUFFER;
		}

		if (! z.avail_in) {
			if (((rval = read(ifd, ibuf, ZBUFFER))) < 0) {
				free(ibuf);
				free(obuf);
				return(-1);
			}
			if (! rval) {
				break;
			}
			crc = crc32(crc, (const Bytef *)ibuf, (unsigned) rval);
			nin += rval;
			z.next_in = (unsigned char *)ibuf;
			z.avail_in = rval;
		}
		error = deflate(&z, Z_NO_FLUSH);
		if (error != Z_OK && error != Z_STREAM_END) {
			free(ibuf);
			free(obuf);
			return(-1);
		}
	}

	/* no more to read */
	for (;;) {
		size_t len;
		ssize_t w;

		error = deflate(&z, Z_FINISH);
		if (error != Z_OK && error != Z_STREAM_END) {
			free(ibuf);
			free(obuf);
			return(-1);
		}

		len = (char *)z.next_out - obuf;
		w = write(ofd, obuf, len);
		if (w < 0 || (size_t)w != len) {
			free(ibuf);
			free(obuf);
			return(-1);
		}
		nout += len;
		z.next_out = (unsigned char *)obuf;
		z.avail_out = ZBUFFER;

		if (error == Z_STREAM_END) {
			break;
		}

	}

	/* finish */
	if (deflateEnd(&z) != Z_OK) {
		free(ibuf);
		free(obuf);
		return(-1);
	}

	snprintf(obuf, ZBUFFER, "%c%c%c%c%c%c%c%c", 
		 LOWBYTE((int)crc), LOWBYTE((int)(crc >> 8)),
		 LOWBYTE((int)(crc >> 16)), LOWBYTE((int)(crc >> 24)),
		 LOWBYTE((int)nin), LOWBYTE((int)(nin >> 8)),
		 LOWBYTE((int)(nin >> 16)),
		 LOWBYTE((int)(nin >> 24)));

	if (write(ofd, obuf, 8) != 8) {
		free(ibuf);
		free(obuf);
		return(-1);
	} else {
		nout += 8;
	}

	free(ibuf);
	free(obuf);
	if (osizep) {
		*osizep = nout;
	}
	return(nin);
}





int
diablo_minigzip(char *file)
{
	char outtmp[PATH_MAX + 1], outname[PATH_MAX + 1];
	char outbase[PATH_MAX + 1], *ptr;
	int ifd, ofd, n;
	struct stat sb, isb;
	off_t osize;
	struct timeval tv[2];

	/* Final output file filename */
	n = snprintf(outname, sizeof(outname), "%s.gz", file);
	if (n < 0 || (size_t)n >= sizeof(outname))
		return(-1);

	/* Figure output tmp filename */
	if ((ptr = strrchr(outname, '/'))) {
		*ptr = '\0';
		n = snprintf(outtmp, sizeof(outtmp), "%s/.%s", outname, ptr + 1);
		*ptr = '/';
	} else {
		n = snprintf(outtmp, sizeof(outtmp), ".%s", file);
	}
	if (n < 0 || (size_t)n >= sizeof(outtmp))
		return(-1);

	/* Base name of input filename (gzip likes this) */
	if ((ptr = strrchr(file, '/'))) {
		n = snprintf(outbase, sizeof(outbase), "%s", ptr + 1);
	} else {
		n = snprintf(outbase, sizeof(outbase), "%s", file);
	}
	if (n < 0 || (size_t)n >= sizeof(outbase))
		return(-1);

	/* Output file exists - do not proceed */
	if (! stat(outname, &sb)) {
		return(-1);
	}

	/* Input file error - do not proceed; its stat() from the open file */
	if ((ifd = open(file, O_RDONLY)) < 0) {
		return(-1);
	}
	if (fstat(ifd, &isb) < 0) {
		close(ifd);
		return(-1);
	}

	/* Output tmp file exists (O_EXCL) - do not proceed */
	if ((ofd = open(outtmp, O_WRONLY | O_CREAT | O_EXCL, 0600)) < 0) {
		close(ifd);
		return(-1);
	}

	if (dominigzip(ifd, ofd, outbase, (uint32_t)isb.st_mtime, &osize) < 0) {
		close(ofd);
		close(ifd);
		unlink(outtmp);
		return(-1);
	}

	close(ifd);

	if (fstat(ofd, &sb)) {
		close(ofd);
		unlink(outtmp);
		return(-1);
	}

	if (osize != sb.st_size) {
		close(ofd);
		unlink(outtmp);
		return(-1);
	}

	sb = isb;
	sb.st_mode &= S_IRWXU | S_IRWXG | S_IRWXO;

	if (fchmod(ofd, sb.st_mode) < 0) {
		close(ofd);
		unlink(outtmp);
		return(-1);
	}

	memset((void *)&tv, 0, sizeof(tv));
	tv[0].tv_sec = sb.st_atime;
	tv[1].tv_sec = sb.st_mtime;

	if (futimes(ofd, tv) < 0) {
		close(ofd);
		unlink(outtmp);
		return(-1);
	}
	/*
	 * The original is removed below: the compressed copy has to be on
	 * disk first, or a crash leaves neither.
	 */
	if (fsync(ofd) < 0) {
		close(ofd);
		unlink(outtmp);
		return(-1);
	}
	if (close(ofd) < 0) {
		unlink(outtmp);
		return(-1);
	}

	if (rename(outtmp, outname)) {
		unlink(outtmp);
		return(-1);
	}

	/*
	 * And the new name too, before the old file goes: after a crash
	 * the directory could have the unlink and not the rename.  If it
	 * cannot be synced, the .gz goes again and the original stays.  A
	 * file system that cannot sync a directory (EINVAL) has nothing
	 * to wait for.
	 */
	if (syncDirOf(outname) < 0) {
		unlink(outname);
		return(-1);
	}

	if (unlink(file) != 0)
		return(-1);

	return(0);
}

/*
 * syncDirOf() - fsync the directory that holds path.  Returns -1 on
 * failure; EINVAL (no sync for directories there) is not a failure.
 */
static int
syncDirOf(const char *path)
{
	char dir[PATH_MAX + 1];
	char *p;
	int dfd, r;

	snprintf(dir, sizeof(dir), "%s", path);
	if ((p = strrchr(dir, '/')) == NULL)
		snprintf(dir, sizeof(dir), ".");
	else if (p == dir)
		p[1] = '\0';
	else
		*p = '\0';
	if ((dfd = open(dir, O_RDONLY)) < 0)
		return(-1);
	r = fsync(dfd);
	if (r < 0 && errno == EINVAL)
		r = 0;
	close(dfd);
	return(r);
}

/*
 * SpoolGunzip() - inflate the gzip member at off in fd into buf, which it
 * must fill exactly: len bytes, ending with the member's trailer (CRC and
 * length checked by zlib).  Anything else (bad data or checksum, a member
 * longer or shorter than len, a truncated member) is an error.  What
 * follows the member (the terminator, the next article) is not read
 * beyond the input buffer and not looked at.
 *
 * It reads with pread(), leaving fd and its offset alone: gzdopen(dup(fd))
 * would close a descriptor for the file at gzclose(), and that drops our
 * lock on it when it is the spool file we are appending to.  Used by
 * diablo (serving an article) and dcancel (rewriting a spool file).
 */
int
SpoolGunzip(int fd, off_t off, char *buf, int len)
{
    z_stream z;
    char ibuf[16384];
    int zr;

    bzero(&z, sizeof(z));
    if (inflateInit2(&z, MAX_WBITS + 16) != Z_OK)
	return(-1);
    z.next_out = (Bytef *)buf;
    z.avail_out = len;
    for (;;) {
	if (z.avail_in == 0) {
	    ssize_t n = pread(fd, ibuf, sizeof(ibuf), off);

	    if (n < 0 && errno == EINTR)
		continue;
	    if (n <= 0) {
		zr = Z_BUF_ERROR;	/* read error or truncated member */
		break;
	    }
	    off += n;
	    z.next_in = (Bytef *)ibuf;
	    z.avail_in = n;
	}
	zr = inflate(&z, Z_NO_FLUSH);
	if (zr == Z_STREAM_END)
	    break;
	if (zr == Z_OK || (zr == Z_BUF_ERROR && z.avail_in == 0))
	    continue;		/* progress, or it needs more input */
	/*
	 * Z_DATA_ERROR (bad data, CRC or length), Z_MEM_ERROR, Z_NEED_DICT,
	 * or Z_BUF_ERROR with input left: buf is full but the member is not
	 * done (it is longer than len).
	 */
	break;
    }
    inflateEnd(&z);
    if (zr != Z_STREAM_END || z.avail_out != 0)
	return(-1);
    return(0);
}

#endif /* USE_ZLIB */
