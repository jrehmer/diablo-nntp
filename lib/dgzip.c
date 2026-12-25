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
Prototype int gzipNameFree(const char *outname, int ifd, off_t size);
Prototype int RestoreOverviewData(const char *file);
Prototype int dominigzip(int ifd, int ofd, const char *outbase, uint32_t mtime, off_t *osize);
Prototype int SpoolGunzip(int fd, off_t off, const SpoolArtHdr *ah, char *buf, const char **msg);
Prototype char *SpoolRead(int fd, off_t off, size_t len);
Prototype int SpoolReadBuf(int fd, off_t off, char *buf, size_t len);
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

/*
 * GzReadError() - the error zlib recorded on f, or Z_OK (also for
 * Z_BUF_ERROR, the end of the input), with its text (GzErrorText()) in
 * *msg.  Call it after a gzread() that returned all that was asked for,
 * or after a read loop ends: zlib 1.3.2 returns the data it decoded before
 * an error and only records the error, so a bad gzip trailer (CRC32,
 * ISIZE), checked in the call that writes the last byte, leaves the full
 * length.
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
 * GzReadEnd() - GzReadError() after a gzread() that returned all the data
 * of a gzip file (opened with "rG"), once one more byte was asked for.
 * zlib stops when the output is full and checks the trailer (CRC32, ISIZE)
 * only once it has read it: when the trailer is not yet in its input (read
 * in GZBUFSIZE, 8 KB, pieces), all the data come back and a bad trailer is
 * never looked at.  The extra byte makes zlib read the rest of the member.
 * A byte read means that the member holds more: Z_DATA_ERROR.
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
static int compressOverviewData(const char *file, int ifd, const struct stat *input);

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





/*
 * diablo_minigzip() - replace file by its compressed copy, file.gz.  Returns
 *		       0, -1 on an error, or when there is nothing to do: 1
 *		       for a file that is too large, 2 for one that is gone or
 *		       new, as another run was here first.
 */
int
diablo_minigzip(char *file)
{
    struct stat input, named;
    int fd, result = -1, error;

    if ((fd = open(file, O_RDWR)) < 0)
	return(errno == ENOENT ? 2 : -1);
    /* The feed takes this lock through the append and index write. Keep the
     * input descriptor open until the compressed name has replaced it. */
    if (hflock(fd, 0, XLOCK_EX) == 0 && fstat(fd, &input) == 0) {
	if (stat(file, &named) < 0)
	    result = (errno == ENOENT) ? 2 : -1;
	else if (input.st_dev != named.st_dev || input.st_ino != named.st_ino)
	    result = 2;
	else if (input.st_size > 64 * 1048576)
	    result = 1;		/* a late article: too large for a reader now */
	else
	    result = compressOverviewData(file, fd, &input);
    }
    error = errno;
    close(fd);
    errno = error;
    return(result);
}

/*
 * gzipNameFree() - 0 if the compressed name outname can be used: nothing is
 * there, or the gzip copy of the whole plain file ifd (size bytes) that a
 * run left which was stopped before it removed the plain file (D-594).
 * Else -1, with errno EEXIST or the errno of stat().
 */
int
gzipNameFree(const char *outname, int ifd, off_t size)
{
	char data[32768], plain[32768];
	struct stat sb;
	gzFile gz;
	off_t off = 0;
	int n, same, zerr = Z_OK;

	if (stat(outname, &sb) < 0)
		return(errno == ENOENT ? 0 : -1);
	if (S_ISREG(sb.st_mode) && (gz = gzopen(outname, "rb")) != NULL) {
		/*
		 * zlib 1.3.2 takes a whole file for a cut one when it ends
		 * just where zlib's buffer is full, and forgets that a file
		 * is cut at the next gzread().
		 */
		gzbuffer(gz, sb.st_size % 8192 ? 8192 : 8193);
		while ((n = gzread(gz, data, sizeof(data))) > 0) {
			gzerror(gz, &zerr);
			if (zerr != Z_OK ||
			    SpoolReadBuf(ifd, off, plain, n) < 0 ||
			    memcmp(data, plain, n) != 0)
				break;
			off += n;
		}
		/* gzdirect(): no gzip file; gzclose(): it ends too early */
		same = n == 0 && off == size && !gzdirect(gz) &&
			GzReadError(gz, NULL) == Z_OK;
		if (gzclose(gz) == Z_OK && same)
			return(0);
	}
	errno = EEXIST;
	return(-1);
}

static int
compressOverviewData(const char *file, int ifd, const struct stat *input)
{
	char outtmp[PATH_MAX + 1], outname[PATH_MAX + 1];
	char outbase[PATH_MAX + 1], *ptr;
	int ofd, n;
	struct stat sb;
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

	/*
	 * The destination may have appeared while we waited for the input.
	 * A copy of the same data is replaced by the rename() below.
	 */
	if (gzipNameFree(outname, ifd, input->st_size) < 0)
		return(-1);

	/* Output tmp file exists (O_EXCL) - do not proceed */
	if ((ofd = open(outtmp, O_WRONLY | O_CREAT | O_EXCL, 0600)) < 0)
		return(-1);

	if (dominigzip(ifd, ofd, outbase, (uint32_t)input->st_mtime, &osize) < 0) {
		close(ofd);
		unlink(outtmp);
		return(-1);
	}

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

	sb = *input;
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
 * Inflate a complete gzip file, including its checksum and size trailer.
 * Reject truncated input, concatenated members and trailing bytes.
 */
static int
inflateOverviewData(int fd, int out)
{
    unsigned char input[32768], output[32768];
    z_stream stream = { 0 };
    int status, result = -1, error;
    ssize_t n;

    status = inflateInit2(&stream, MAX_WBITS + 16);
    if (status != Z_OK) {
	errno = status == Z_MEM_ERROR ? ENOMEM : EIO;
	return(-1);
    }
    for (;;) {
	do {
	    n = read(fd, input, sizeof(input));
	} while (n < 0 && errno == EINTR);
	if (n < 0)
	    break;
	if (status == Z_STREAM_END && n == 0) {
	    result = 0;
	    break;
	}
	if (status == Z_STREAM_END || n == 0) {
	    errno = EIO;
	    break;
	}
	stream.next_in = input;
	stream.avail_in = n;
	do {
	    stream.next_out = output;
	    stream.avail_out = sizeof(output);
	    status = inflate(&stream, Z_NO_FLUSH);
	    if (status == Z_BUF_ERROR && stream.avail_in == 0)
		break;
	    if (status != Z_OK && status != Z_STREAM_END) {
		errno = status == Z_MEM_ERROR ? ENOMEM : EIO;
		goto done;
	    }
	    if (WriteAll(out, output, sizeof(output) - stream.avail_out) < 0)
		goto done;
	} while (status == Z_OK && (stream.avail_in > 0 || stream.avail_out == 0));
	if (status == Z_STREAM_END && stream.avail_in != 0) {
	    errno = EIO;
	    break;
	}
    }

done:
    error = errno;
    inflateEnd(&stream);
    errno = error;
    return(result);
}

/* Check the archive after waiting for its lock and before publishing. */
static int
checkOverviewArchive(const char *archive, const struct stat *source)
{
    struct stat named;

    if (stat(archive, &named) == 0) {
	if (source->st_dev == named.st_dev && source->st_ino == named.st_ino)
	    return(0);
	errno = EAGAIN;
    } else if (errno == ENOENT)
	errno = EAGAIN;
    return(-1);
}

/*
 * RestoreOverviewData() - make the complete compressed block available under
 * its plain name before a feed appends to it. Returns 0 if the plain file is
 * published, 1 if there is no gzip source, or -1 for an error.
 */
int
RestoreOverviewData(const char *file)
{
    char archive[PATH_MAX + 1], temp[PATH_MAX + 1];
    unsigned char magic[2];
    const char *slash;
    struct stat source, st;
    int fd, out, n, result = -1, error;
    ssize_t size;

    n = snprintf(archive, sizeof(archive), "%s.gz", file);
    /* A legal plain name can be too long with the suffix added. */
    if (n < 0 || (size_t)n >= sizeof(archive))
	return(1);
    /* A group path: opened with xopen(), as the caller opens the plain one. */
    if ((fd = xopen(O_RDONLY, 0, "%s", archive)) < 0)
	return(errno == ENOENT || errno == ENAMETOOLONG ? 1 : -1);
    do {
	size = pread(fd, magic, sizeof(magic), 0);
    } while (size < 0 && errno == EINTR);
    if (size < 0)
	goto close_source;
    /* In a hierarchy layout this name can be another group's plain file. */
    if (size != (ssize_t)sizeof(magic) ||
	magic[0] != GZIP_MAGIC0 || magic[1] != GZIP_MAGIC1) {
	result = 1;
	goto close_source;
    }
    /* The caller holds the group index lock across all restore attempts.
     * Recheck the archive name in case expiry removed it meanwhile. */
    if (fstat(fd, &source) < 0 || checkOverviewArchive(archive, &source) < 0)
	goto close_source;

    slash = strrchr(file, '/');
    n = snprintf(temp, sizeof(temp), "%.*s.over-restore.XXXXXX",
		 slash ? (int)(slash - file + 1) : 0, file);
    if (n < 0 || (size_t)n >= sizeof(temp)) {
	errno = ENAMETOOLONG;
	goto close_source;
    }
    if ((out = mkstemp(temp)) < 0)
	goto close_source;
    /* doverctl clean removes a restore file that nobody has locked (D-592).
     * If it was quicker than our lock, the caller tries again. */
    error = 0;
    if (hflock(out, 0, XLOCK_EX) < 0 || fstat(out, &st) < 0)
	error = errno;
    else if (st.st_nlink == 0)
	error = EAGAIN;
    if (error) {
	close(out);		/* the name can be another restore's by now */
	errno = error;
	goto close_source;
    }
    if (inflateOverviewData(fd, out) < 0 ||
	fchmod(out, source.st_mode & (S_IRWXU | S_IRWXG | S_IRWXO)) < 0 ||
	fsync(out) < 0 ||
	checkOverviewArchive(archive, &source) < 0)
	goto close_temp;

    /* Readers can pick the plain name as soon as it exists. Link the whole
     * block in at once and leave a plain block published by another worker. */
    if (link(temp, file) < 0) {
	if (errno == EEXIST)
	    result = 0;
	goto close_temp;
    }
    /* Keep the new file locked through directory sync and cleanup. If the
     * sync fails the complete plain file and the gzip copy both stay. */
    if (syncDirOf(file) < 0)
	goto close_temp;
    if (checkOverviewArchive(archive, &source) == 0 &&
	unlink(archive) < 0 && errno != ENOENT)
	logit(LOG_WARNING, "Unable to remove restored overview archive %s: %s",
	      archive, strerror(errno));
    result = 0;

close_temp:
    error = errno;
    unlink(temp);
    close(out);
    errno = error;
close_source:
    error = errno;
    close(fd);
    errno = error;
    return(result);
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
	int dfd, r, error;

	snprintf(dir, sizeof(dir), "%s", path);
	if ((p = strrchr(dir, '/')) == NULL)
		snprintf(dir, sizeof(dir), ".");
	else if (p == dir)
		p[1] = '\0';
	else
		*p = '\0';
	/* path can be a group path (RestoreOverviewData()): xopen() as there */
	if ((dfd = xopen(O_RDONLY, 0, "%s", dir)) < 0)
		return(-1);
	r = fsync(dfd);
	error = errno;
	if (r < 0 && error == EINVAL)
		r = 0;
	close(dfd);
	errno = error;
	return(r);
}

/*
 * SpoolReadBuf() - read len bytes at off in a spool file into buf.  Returns
 * 0, or -1 with errno set: also when the file ends before len bytes
 * (EINVAL).
 */
int
SpoolReadBuf(int fd, off_t off, char *buf, size_t len)
{
    size_t have = 0;

    while (have < len) {
	ssize_t n = pread(fd, buf + have, len - have, off + have);

	if (n < 0 && errno == EINTR)
	    continue;
	if (n <= 0) {
	    if (n == 0)
		errno = EINVAL;
	    return(-1);
	}
	have += n;
    }
    return(0);
}

/*
 * SpoolRead() - read len bytes at off in a spool file into a malloc()ed
 * buffer.  NULL and errno on an error; EINVAL if the file ends before.
 *
 * Not mmap(): the page that holds the end of an article also takes the
 * start of the next one.  On ZFS on Linux a page fault there while the
 * feeder appends can leave zeros in the page cache over the bytes just
 * written, for every later mmap() and read() (openzfs/zfs #14548).
 */
char *
SpoolRead(int fd, off_t off, size_t len)
{
    char *buf;

    if (len == 0) {
	errno = EINVAL;
	return(NULL);
    }
    if ((buf = (char *)malloc(len)) == NULL)
	return(NULL);
    if (SpoolReadBuf(fd, off, buf, len) < 0) {
	int error = errno;

	free(buf);
	errno = error;
	return(NULL);
    }
    return(buf);
}

/*
 * SpoolGunzip() - read the article whose data start at off in fd into buf:
 * ah->ArtLen bytes, uncompressed if its spool header *ah says gzip, else as
 * they are.  A gzip member must fill buf exactly and end with its trailer
 * (CRC and length checked by zlib).  Anything else (bad data or checksum, a
 * member longer or shorter than that, a truncated member) is damage.  So is
 * an uncompressed article whose lengths in *ah do not fit each other: its
 * StoreLen also counts the NUL behind it, unless it has no spool header
 * (HeadLen 0).
 *
 * What follows the article, by the lengths in *ah, is not read: a bad block
 * of the disk there must not cost this article too.  Only when the member is
 * longer than that are more bytes read.
 *
 * It reads with pread(), leaving fd and its offset alone: gzdopen(dup(fd))
 * would close a descriptor for the file at gzclose(), and that drops our
 * lock on it when it is the spool file we are appending to.
 *
 * Returns 0, -1 if the article cannot be read (errno), or -2 if it is
 * damaged; *msg (unless msg is NULL) then says why.
 */
int
SpoolGunzip(int fd, off_t off, const SpoolArtHdr *ah, char *buf, const char **msg)
{
    z_stream z;
    char ibuf[16384];
    off_t left = (off_t)ah->StoreLen - ah->HeadLen;
    const char *why = "it ends early";
    int error = 0;
    int zr;

    if ((ah->StoreType & STORETYPE_GZIP) == 0) {
	if (left != (off_t)ah->ArtLen + (ah->HeadLen != 0)) {
	    why = "damaged article header";
	    goto failed;
	}
	if (SpoolReadBuf(fd, off, buf, ah->ArtLen) == 0)
	    return(0);
	if (errno != EINVAL)
	    error = errno;
	goto failed;
    }
    bzero(&z, sizeof(z));
    if (inflateInit2(&z, MAX_WBITS + 16) != Z_OK) {
	error = ENOMEM;
	goto failed;
    }
    z.next_out = (Bytef *)buf;
    z.avail_out = ah->ArtLen;
    for (;;) {
	if (z.avail_in == 0) {
	    size_t want = (left > 0 && left < (off_t)sizeof(ibuf)) ?
						(size_t)left : sizeof(ibuf);
	    ssize_t n = pread(fd, ibuf, want, off);

	    if (n < 0 && errno == EINTR)
		continue;
	    if (n <= 0) {
		if (n < 0)
		    error = errno;
		zr = Z_BUF_ERROR;	/* read error or truncated member */
		break;
	    }
	    off += n;
	    left -= n;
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
	 * done (it is longer than ah->ArtLen).
	 */
	if (zr == Z_MEM_ERROR)
	    error = ENOMEM;
	else if (z.msg != NULL)
	    why = z.msg;
	else
	    why = "the article is longer than its header says";
	break;
    }
    inflateEnd(&z);
    if (zr == Z_STREAM_END && z.avail_out == 0)
	return(0);
failed:
    if (error != 0) {
	errno = error;
	why = strerror(error);
    }
    if (msg != NULL)
	*msg = why;
    return((error != 0) ? -1 : -2);
}
