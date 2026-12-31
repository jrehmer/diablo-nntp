/*
 * DEXPIRECACHE.C    - dreaderd cache expire.
 *
 * (c)Copyright 2002, Francois Petillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 */

#include "defs.h"
#include <sys/param.h>
#if !USE_SYS_VFS
#include <sys/mount.h>
#endif

#if USE_SYSV_STATFS
#include <sys/statfs.h>
#define f_bavail f_bfree
#endif

/*
 * The solaris statvfs is rather limited, but we suffer with reduced
 * capability (and hence take a possible performance hit).
 */
#if USE_SUN_STATVFS
#include <sys/statvfs.h>	/* god knows if this hack will work */
#define f_bsize	f_frsize	/* god knows if this hack will work */
#define fsid_t u_long
#define statfs statvfs
#endif

#if USE_SYS_VFS			/* this is mainly for linux	*/
#include <sys/vfs.h>
#endif

char *basepath=NULL;
long long freeblocks=0;
int freeinodes=0;
long long needblocks=0, treeblocks=0;	/* in 512-byte blocks, as st_blocks */
time_t oldest,oldestremoved,newestremoved=0, now=0;
int unread=0,reread=0,unreadremoved=0,readremoved=0,filled=0,lazy=0,lazyremoved=0,cleaned=0;
int linksremoved=0;	/* empty files and links unlinked (-i, two days old) */
int verbose=0, trnct=0;
static int markerErrors;
static int markersOnly;	/* daily.reader: only old empty cache markers */
static long long markerBlocks;	/* already freed during the scan */

struct MarkerIdentity {
	dev_t dev;
	ino_t ino;
	time_t ctime;
};

struct FileQueue {
	struct FileQueue *h,*l;
	char *name;
	long size;	/* allocated 512-byte blocks */
	int content;	/* a cache file with data, not a pre-cache file */
	time_t atime;
	time_t mtime;
	int marker;
	struct MarkerIdentity identity;
} FileQueue;

struct InodeQueue {
	char *name;
	int marker, removed;
	struct MarkerIdentity identity;
} InodeQueue;

struct FileQueue *fileBeg=NULL, *fileFree=NULL;
struct InodeQueue *inodeHeap=NULL;	/* the -i entries kept, see addSLink() */
long inodeLen=0, inodeCap=0;
time_t fileEnd;

/*
 * The blocks removing a file gives back.  A cache file -t replaces gives
 * back all it had less those an empty file keeps (ZFS: one, ext4: none;
 * probed in main()).  Open readers can delay the release of the old
 * blocks.  A *.tmp counts none: removeFiles() skips one dreaderd
 * still holds, so it must not stand in for a cache file when the
 * candidates are pruned.  Used alike when adding and pruning.
 */
long long emptyblocks = 1;

static long long
freedBlocks(long size, int content)
{
	if (!content)
		return 0;
	if (!trnct)
		return size;
	return (size > emptyblocks) ? size - emptyblocks : 0;
}

/*
 * A *.tmp is an empty marker of the lazy cache or a file a reader is
 * writing, which CreateCache() keeps locked until CommitCache() renames
 * it.  Unlink it only when its lock can be had at once and the name is
 * still the file locked, as dreaderd checks it too.  When the scan saw an
 * empty marker, require that same marker and check that it is still empty.
 */
static int
lockTmp(char *name, const struct MarkerIdentity *marker, struct stat *st)
{
	struct stat st2;
	int fd;

	if ((fd = open(name, O_RDWR)) < 0) {
		if (markersOnly && errno != ENOENT) {
			fprintf(stderr, "dexpirecache: open %s: %s\n", name, strerror(errno));
			markerErrors = 1;
		}
		return -1;
	}
	if (hflock(fd, 0, XLOCK_EX|XLOCK_NB) < 0 || fstat(fd, st) < 0)
		goto fail;
	if (marker && (st->st_size != 0 || st->st_dev != marker->dev ||
	    st->st_ino != marker->ino || st->st_ctime != marker->ctime ||
	    (markersOnly && st->st_mtime > now - 4*24*3600)))
		goto fail;
	if (stat(name, &st2) < 0 || st->st_dev != st2.st_dev ||
	    st->st_ino != st2.st_ino)
		goto fail;
	return fd;
fail:
	close(fd);
	return -1;
}

/* The allocated blocks of the file unlinked (possibly zero), or -1. */
static long long
unlinkTmp(char *name, const struct MarkerIdentity *marker)
{
	struct stat st;
	long long r = -1;
	int fd = lockTmp(name, marker, &st);

	if (fd >= 0) {
		if (unlink(name) == 0)
			r = st.st_blocks;
		else if (markersOnly && errno != ENOENT) {
			fprintf(stderr, "dexpirecache: unlink %s: %s\n", name, strerror(errno));
			markerErrors = 1;
		}
		close(fd);
	}
	return r;
}

/* Has another expiry or a writer changed the name since the scan? */
static int
sameArticle(const struct FileQueue *node, struct stat *st)
{
	return lstat(node->name, st) == 0 && S_ISREG(st->st_mode) &&
	    st->st_size != 0 && st->st_dev == node->identity.dev &&
	    st->st_ino == node->identity.ino && st->st_ctime == node->identity.ctime;
}

/*
 * A reader may have the article mapped.  Publish an empty marker by
 * rename so the reader keeps the old file intact (D-453).  Never use
 * the writer's .tmp name.  If we cannot leave a marker, fall back to
 * unlink as before.  Return the block credit, or -1 for a skipped file.
 */
static long long
replaceArticle(const struct FileQueue *node)
{
	static char tmp[PATH_MAX];
	const char *slash = strrchr(node->name, '/');
	struct stat old, st;
	int n, fd;

	if (!sameArticle(node, &old))
		return -1;
	n = snprintf(tmp, sizeof(tmp), "%.*s.dex.XXXXXX",
	    slash ? (int)(slash + 1 - node->name) : 0, node->name);
	if (n > 0 && (size_t)n < sizeof(tmp) && (fd = mkstemp(tmp)) >= 0) {
		int ok = fstat(fd, &st) == 0;

		if (ok && (st.st_uid != old.st_uid || st.st_gid != old.st_gid))
			ok = fchown(fd, old.st_uid, old.st_gid) == 0;
		if (ok && (st.st_mode & 0777) != (old.st_mode & 0777))
			ok = fchmod(fd, old.st_mode & 0777) == 0;
		if (close(fd) < 0)
			ok = 0;
		if (ok && sameArticle(node, &st) && rename(tmp, node->name) == 0)
			return freedBlocks(node->size, 1);
		unlink(tmp);
	}
	if (sameArticle(node, &st) && unlink(node->name) == 0)
		return node->size;
	return -1;
}

long long
removeFiles(struct FileQueue *node, long long val) {
	if (!node) return val;

	val = removeFiles(node->l, val);

	if (val<needblocks) {
		long long freed = 0;

		/* only what was replaced or unlinked counts */
		if (!node->content) {
			if ((freed = unlinkTmp(node->name,
			    node->marker ? &node->identity : NULL)) < 0)
				return removeFiles(node->h, val);
		} else if (trnct) {
			if ((freed = replaceArticle(node)) < 0)
				return removeFiles(node->h, val);
		} else if (unlink(node->name) == 0)
			freed = node->size;
		else
			return removeFiles(node->h, val);
		cleaned++;
		if(node->content) {
			if (node->atime==node->mtime) {
				unreadremoved++;
			} else {
				readremoved++;
			}
			if (node->mtime<oldestremoved) oldestremoved=node->mtime;
			if (node->mtime>newestremoved) newestremoved=node->mtime;
		} else {
			lazyremoved++;
		}
	 	return removeFiles(node->h, val+freed);
	} else {
		return val;
	}
}

static int inodeCmp(const void *a, const void *b);

void
removeLinks(void) {
	long i;

	/* oldest first, as inodeCmp() orders them */
	if (inodeLen > 1)
		qsort(inodeHeap, inodeLen, sizeof(struct InodeQueue), inodeCmp);
	for (i = 0; i < inodeLen; i++) {
		struct InodeQueue *e = &inodeHeap[i];

		if (e->removed)
			continue;
		if (e->marker) {
			if (unlinkTmp(e->name, &e->identity) < 0)
				continue;
			if (verbose) printf("Removing %s\n", e->name);
			linksremoved++;
		} else {
			if (verbose) printf("Removing %s\n", e->name);
			if (unlink(e->name) == 0)
				linksremoved++;
		}
	}
}

void
dropTree (struct FileQueue **pnode) {
	struct FileQueue *node = *pnode;

	if (!node) return;

	dropTree(&node->l);
	dropTree(&node->h);

	free(node->name);
	node->h = fileFree;
	fileFree = node;
	
	*pnode = NULL;
}

int
cleanTree (struct FileQueue **pnode, long long *val) {
	struct FileQueue *node = *pnode;
	int hd=0, ld=0;

	if (!node) return 0;
	
	ld = cleanTree(&node->l, val);

	if (*val>needblocks) {
		/* I am out */
		if (node->atime < fileEnd) {
			fileEnd = node->atime;
		}
		dropTree(&node->h);
		free(node->name);
		node->h = fileFree;
		fileFree = node;
		*pnode = node->l;
		return ld;
	}

	/* I am in */
	*val += freedBlocks(node->size, node->content);
	if (*val>needblocks) {
		/* high tree is out */
		dropTree(&node->h);
		hd = 0;
	} else {
		hd = cleanTree(&node->h, val);
	}

	/* rebalance the tree */
	if (ld>hd+1) {
		*pnode = node->l;
		node->l = (*pnode)->h;
		(*pnode)->h = node;
		ld--; hd++;
	} else if (hd>ld+1) {
		*pnode = node->h;
		node->h = (*pnode)->l;
		(*pnode)->l = node;
		hd--; ld++;
	}

	if (hd>ld)
		return hd+1;
	return ld+1;
}

int
statTree(struct FileQueue *node, long long *size, int *el) {
	int hd, ld;

	if (!node) return 0;

	*el += 1;
	*size += node->size;
	ld = statTree(node->l, size, el)+1;
	hd = statTree(node->h, size, el)+1;

	if (ld>hd) return ld;
	return hd;
}

void
addFile(char *name, long size, int content, time_t atime, time_t mtime,
	const struct MarkerIdentity *identity) {
	struct FileQueue *ftmp;
	int s;

	/* to manage lazy cache */
	if (atime < mtime) atime = mtime;

	if (content) {
		filled++;
		if (atime==mtime) {
			unread++;
		} else {
			reread++;
		}
		if (mtime<oldest) oldest=mtime;
	} else {
		lazy++;
	}

	if (!freeblocks || (atime > fileEnd))
		return;

	treeblocks += freedBlocks(size, content);
	s = strlen(name)+1;

	if (!fileFree) {
		struct FileQueue *fq;
		char *f;
		int i;
		f = malloc(1024*sizeof(struct FileQueue));
		fileFree = (struct FileQueue*)f;
		for (i=0; i<1024 ; i++) {
			fq = (struct FileQueue*) f;
			f += sizeof(struct FileQueue);
			fq->h = (struct FileQueue*) f;
		}
		fq->h = NULL;
	}
	ftmp = fileFree;
	fileFree = ftmp->h;
	ftmp->name = (char*) malloc(s);
	memcpy(ftmp->name, name, s);
	ftmp->size = size;
	ftmp->content = content;
	ftmp->atime = atime;
	ftmp->mtime = mtime;
	ftmp->marker = !content && identity != NULL;
	if (identity)
		ftmp->identity = *identity;
	ftmp->h = NULL;
	ftmp->l = NULL;

	if (!fileBeg) {
		fileBeg = ftmp;
		return;
	} else {
		struct FileQueue *i=fileBeg;
		while(i) {
			if (atime < i->atime) {
				if (i->l) {
					i = i->l;
				} else {
					i->l = ftmp;
					i = NULL;
				}
			} else {
				if (i->h) {
					i = i->h;
				} else {
					i->h = ftmp;
					i = NULL;
				}
			}
		}
	}
	if (treeblocks>2*needblocks) {
		treeblocks = 0;
		if(verbose>1) {
			long long size=0;
			int el=0, depth;
			depth = statTree(fileBeg, &size, &el);
			printf("\nResize  : %i elements %lld blocks (%i/%i#%i)\n", el, size, filled, lazy, depth);
		}
		cleanTree(&fileBeg, &treeblocks);
		if(verbose>1) {
			long long size=0;
			int el=0, depth;
			depth = statTree(fileBeg, &size, &el);
			printf("Resized : %i elements %lld blocks (%is#%i)\n", el, size, (int)fileEnd, depth);
		}
	}
}

/*
 * The order of the -i entries: by ctime, oldest first, and by name where the
 * ctimes are the same, so that ties do not depend on the directory order.
 */
static int
inodeOlder(time_t ctime, const char *name, const struct InodeQueue *e)
{
	return ctime < e->identity.ctime ||
	    (ctime == e->identity.ctime && strcmp(name, e->name) < 0);
}

/* for qsort(): oldest first (no two entries have the same name) */
static int
inodeCmp(const void *a, const void *b)
{
	const struct InodeQueue *x = a, *y = b;

	if (x->identity.ctime != y->identity.ctime)
		return x->identity.ctime < y->identity.ctime ? -1 : 1;
	return strcmp(x->name, y->name);
}

/* move e up from the free place k until its parent is newer */
static void
inodeSiftUp(struct InodeQueue e, long k)
{
	while (k > 0) {
		long p = (k-1)/2;
		if (inodeCmp(&inodeHeap[p], &e) >= 0)
			break;
		inodeHeap[k] = inodeHeap[p];
		k = p;
	}
	inodeHeap[k] = e;
}

/* move e down from the free place k until both children are older */
static void
inodeSiftDown(struct InodeQueue e, long k)
{
	long c;

	while ((c = 2*k+1) < inodeLen) {
		if (c+1 < inodeLen && inodeCmp(&inodeHeap[c+1], &inodeHeap[c]) > 0)
			c++;
		if (inodeCmp(&inodeHeap[c], &e) <= 0)
			break;
		inodeHeap[k] = inodeHeap[c];
		k = c;
	}
	inodeHeap[k] = e;
}

/*
 * Keep the freeinodes oldest empty files and symbolic links.  They are a
 * binary heap in inodeHeap[0..inodeLen-1] with the newest kept entry at the
 * root: a new entry is added while there is room, or replaces the root when
 * it is older, so each entry costs O(log freeinodes).  removeLinks() sorts
 * the heap, oldest first.
 */
void
addSLink(char *name, const struct stat *st, int marker) {
	struct InodeQueue e = { 0 };
	time_t ctime = st->st_ctime;
	int s;

	e.identity.ctime = ctime;

	if (marker) {
		e.marker = 1;
		e.identity.dev = st->st_dev;
		e.identity.ino = st->st_ino;
		if (markersOnly || ctime < time(NULL)-2*24*3600) {
			long long blocks = unlinkTmp(name, &e.identity);

			lazy++;
			if (blocks < 0)
				return;
			/* Keep its place among the oldest, but never unlink it twice. */
			e.removed = 1;
			linksremoved++;
			markerBlocks += blocks;
		} else {
			/* The space pass can still select a young marker. */
			addFile(name, st->st_blocks, 0, ctime, ctime, &e.identity);
		}
	} else if (ctime < time(NULL)-2*24*3600) {
		if (unlink(name) == 0)
			linksremoved++;
	}

	if (!freeinodes)
		return;
	/* the heap is full and this one is not older than the newest in it */
	if (inodeLen >= freeinodes && !inodeOlder(ctime, name, &inodeHeap[0]))
		return;

	/* A writer already holding a marker must not take up a heap slot.
	 * Do not hold descriptors across the scan.  Check again at unlink. */
	if (marker && !e.removed) {
		struct stat current;
		int fd = lockTmp(name, &e.identity, &current);

		if (fd < 0)
			return;
		close(fd);
	}
	s = strlen(name)+1;
	e.name = (char*) malloc(s);
	if (!e.name) {
		fprintf(stderr, "dexpirecache: out of memory\n");
		exit(1);
	}
	memcpy(e.name, name, s);

	if (inodeLen >= freeinodes) {
		/* replace the newest kept entry */
		free(inodeHeap[0].name);
		inodeSiftDown(e, 0);
		return;
	}
	if (inodeLen == inodeCap) {
		struct InodeQueue *h;
		long cap = inodeCap ? 2*inodeCap : 1024;

		if (cap > freeinodes)
			cap = freeinodes;
		h = (struct InodeQueue*) realloc(inodeHeap, cap*sizeof(struct InodeQueue));
		if (!h) {
			fprintf(stderr, "dexpirecache: out of memory\n");
			exit(1);
		}
		inodeHeap = h;
		inodeCap = cap;
	}
	inodeSiftUp(e, inodeLen++);
}

void
parseDir(char *path) {
	DIR *dir = NULL;
	struct dirent *entry;

	if ((dir = opendir(path)) == NULL) {
		if (markersOnly && errno != ENOENT)
			markerErrors = 1;
		fprintf(stderr, "Can not parse %s\n", path);
		return;
	}
	while((entry=readdir(dir)) != NULL) {
		char name[PATH_MAX];
		struct stat st;

		if (!strncmp(entry->d_name, ".", 2)
				|| !strncmp(entry->d_name, "..", 3)) {
			continue;
		}

		snprintf(name, sizeof(name),"%s/%s", path, entry->d_name);
		if (lstat(name, &st)) {
			if (markersOnly && errno != ENOENT)
				markerErrors = 1;
			fprintf(stderr, "Can not stat %s\n", name);
			continue;
		}
		if (S_ISDIR(st.st_mode)) {
			parseDir(name);
		} else if (markersOnly) {
			/* cacheFile() names, at least four full days since modification. */
			const char *p = entry->d_name;
			const char *hex = "0123456789abcdef";

			if (S_ISREG(st.st_mode) && st.st_size == 0 &&
			    st.st_mtime <= now - 4*24*3600 &&
			    strlen(p) == 21 && p[8] == '.' && !strcmp(p+17, ".tmp") &&
			    strspn(p, hex) == 8 && strspn(p+9, hex) == 8)
				addSLink(name, &st, 1);
		} else if (S_ISLNK(st.st_mode)) {
			addSLink(name, &st, 0);
		} else if (S_ISREG(st.st_mode)) {
			/*
			 * By length, as dreaderd does: ZFS gives an empty file
			 * a block.  The space is counted in 512-byte blocks,
			 * as st_blocks gives it, not rounded to KiB per file.
			 * A *.tmp file is one dreaderd may still be writing: it
			 * is unlinked, never replaced (-t), and only when
			 * no reader holds it (unlinkTmp()).
			 */
			if (strlen(name) >= 4 && !strcmp(name+strlen(name)-4, ".tmp")) {
				if (st.st_size == 0)
					addSLink(name, &st, 1);
				else
					addFile(name, st.st_blocks, 0, st.st_ctime, st.st_ctime, NULL);
			} else if (st.st_size) {
				struct MarkerIdentity id = { st.st_dev, st.st_ino, st.st_ctime };

				addFile(name, st.st_blocks, 1, st.st_atime, st.st_mtime, &id);
			} else {
				/* Another -t may still be installing this marker.
				 * Old leftovers get the usual two-day cleanup. */
				if (!strncmp(entry->d_name, ".dex.", 5) &&
				    strlen(entry->d_name) == 11 && st.st_ctime >= now - 2*24*3600)
					continue;
				addSLink(name, &st, 0);
			}
		}
	}
	closedir(dir);
}

int
main(int ac, char **av)
{
	int i, pressure = 0;

	now=oldest=oldestremoved=fileEnd = time(NULL);
	LoadDiabloConfig(ac, av);
	for (i = 1; i < ac; ++i) {
        char *ptr = av[i];

        if (*ptr != '-') {
            fprintf(stderr, "Unexpected option: %s\n", ptr);
            exit(1);
        }
        ptr += 2;

		switch(ptr[-1]) {
			case 'C':		/* parsed by LoadDiabloConfig */
				if (*ptr == 0)
					++i;
				break;
			case 'd':
				basepath = (*ptr) ? ptr : av[++i];
				break;
			case 'm':
				if (*ptr) {
					fprintf(stderr, "unexpected argument to -m\n");
					exit(1);
				}
				markersOnly = 1;
				break;
			case 'f':
				pressure = 1;
				freeblocks = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
				break;
			case 'i':
				pressure = 1;
				freeinodes = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
				break;
			case 't' :
				trnct = 1;
				break;
			case 'v' :
				verbose++;
				break;
			default:
				fprintf(stderr, "unknown option: %s\n", ptr - 2);
				exit(1);
		}
	}
	if (markersOnly && (pressure || trnct)) {
		fprintf(stderr, "dexpirecache: -m cannot be used with -f, -i or -t\n");
		exit(1);
	}
	if (basepath == NULL)
		basepath = strdup(PatExpand(CacheHomePat));

	if (chdir(basepath) == -1) {
		fprintf(stderr, "Unable to change to `%s' (%s).\n",basepath,strerror(errno));
		exit(1);
	}
	if (markersOnly) {
		parseDir(".");
		if (verbose) printf("%i empty cache markers removed\n", linksremoved);
		return markerErrors;
	}
	{ /* stat fs */
		struct statfs fs;
		long long fb;
		if (statfs(".", &fs)) {
			fprintf(stderr, "Can not stat fs (%s).\n",strerror(errno));
			exit(1);
		}
		/* in 64 bits: an int overflows above 2 TB free; signed: below
		   0 on FreeBSD's UFS once root has used the reserve */
		fb = (long long)fs.f_bavail * (long long)fs.f_bsize / 1024;
		if (freeblocks > 0 && fb < freeblocks) {	/* only with -f */
			freeblocks -= fb;
		} else {
			freeblocks = 0;
		}
		needblocks = 2LL * freeblocks;	/* KiB to 512-byte blocks */
		if (trnct && freeblocks) {
			/* the blocks an empty file keeps here (else 1) */
			char probe[64];
			struct stat st;
			int fd;

			snprintf(probe, sizeof(probe), ".dexpirecache.%d", (int)getpid());
			if ((fd = open(probe, O_WRONLY|O_CREAT|O_EXCL, 0600)) >= 0) {
				if (fstat(fd, &st) == 0)
					emptyblocks = st.st_blocks;
				close(fd);
				unlink(probe);
			}
		}
		/*
		 * A file system that has no fixed number of inodes (btrfs)
		 * reports f_files and f_ffree as 0: its free inodes are
		 * unknown, not none, so -i is not applied there.  -f still is.
		 */
		if (freeinodes && fs.f_files == 0) {
			fprintf(stderr, "dexpirecache: %s reports no inode count: not expiring for -i there\n", basepath);
			freeinodes = 0;
		} else if ((long long)fs.f_ffree<freeinodes) {
			freeinodes -= fs.f_ffree;
		} else {
			freeinodes = 0;
		}
	}
	if (freeblocks || freeinodes) {
		if (verbose) printf("Base path %s\nFree Space needed : %lld\nFree inodes needed : %i\n", basepath, freeblocks, freeinodes);
		parseDir(".");
		removeFiles(fileBeg,markerBlocks);
		removeLinks();
		printf("\nStats :\n* %7i cache files found\n\t%7i reread\n\t%7i unread\n* %7i pre-cache files found\n* %7i files have been cleaned\n\t%7i reread\n\t%7i unread\n\t%7i pre-cache\n", filled, reread, unread, lazy, cleaned, readremoved, unreadremoved, lazyremoved);
		printf("* %7i empty files and links removed\n", linksremoved);
		/* the ages are kept only for removed cache files with content */
		if (readremoved + unreadremoved) {
			printf("Oldest removed file was created %s ago\n", dtlenstr(now-oldestremoved));
			printf("Newest removed file was created %s ago\n", dtlenstr(now-newestremoved));
		}
		printf("Oldest file found was created %s ago\n", dtlenstr(now-oldest));
		printf("DexpireCache has run for %is\n",(int)(time(NULL)-now));
	} else {
		if (verbose) printf("No need to expire cache\n");
	}
	return 0;
}

