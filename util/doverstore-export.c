/* Read a closed native overview snapshot for doverstore.py. */
#include <dreaderd/defs.h>

/* The parser is shared with LoadExpireCtl(); we supply a snapshot file. */
void loadExpireCtl(FILE *file);
int SetHashMethod(const char *option, int *method);

typedef struct {
    int fd;
    artno_t base;
    unsigned char *inflated;
    size_t size;
} DataFile;

typedef struct {
    int directory;
    GroupHashType *layout;
    const char *name;
    int iteration;
    int entries;
    int ageLimit;
    artno_t asOf;
    const char *records;
    size_t slots;
    DataFile data;
    unsigned char *buffer;
} NativeGroup;

static void
sourceError(const char *path, const char *what)
{
    fprintf(stderr, "%s: %s\n", path, what);
    exit(1);
}

/* GFName can prefix a group-root filename with '/' for an empty MD5 directory. */
static const char *
relativeGroupPath(const char *group, int type, artno_t base, int iteration,
		  GroupHashType *layout)
{
    const char *path = GFName(group, type, base, 1, iteration, layout);

    return(path + strspn(path, "/"));
}

static int
openFile(int directory, const char *path, struct stat *st)
{
    int fd = openat(directory, path, O_RDONLY | O_NONBLOCK);

    if (fd < 0) {
	if (errno == ENOENT)
	    return(-1);
	sourceError(path, strerror(errno));
    }
    if (fstat(fd, st) < 0)
	sourceError(path, strerror(errno));
    if (!S_ISREG(st->st_mode))
	sourceError(path, "expected a regular file");
    return(fd);
}

static artno_t
parseNumber(const char *field, size_t len, const char *name)
{
    char buf[32];
    char *end;
    artno_t number;

    if (len == 0 || len >= sizeof(buf))
	sourceError(name, "invalid number");
    memcpy(buf, field, len);
    buf[len] = '\0';
    errno = 0;
    number = strtoll(buf, &end, 10);
    if (errno || end != buf + len || number < 0)
	sourceError(name, "invalid number");
    return(number);
}

static artno_t
activeNumber(const char *record, int length, const char *field, const char *fallback)
{
    int size;
    const char *value = KPDBGetField(record, length, field, &size, fallback);

    if (value == NULL)
	sourceError(field, "missing native active field");
    return(parseNumber(value, size, field));
}

static void
closeData(DataFile *data)
{
    free(data->inflated);
    data->inflated = NULL;
    data->size = 0;
    if (data->fd >= 0) {
	close(data->fd);
	data->fd = -1;
    }
}

static void
inflateData(DataFile *data, int fd, off_t length, const char *path)
{
    unsigned char header[3];
    unsigned char trailer[4];
    unsigned char extra;
    gzFile gz;
    int valid;

    if (length < 18 || pread(fd, header, sizeof(header), 0) != sizeof(header) ||
	header[0] != 0x1f || header[1] != 0x8b || header[2] != Z_DEFLATED ||
	pread(fd, trailer, sizeof(trailer), length - sizeof(trailer)) != sizeof(trailer))
	sourceError(path, "invalid gzip overview data");
    data->size = (uint32_t)trailer[0] | (uint32_t)trailer[1] << 8 |
		 (uint32_t)trailer[2] << 16 | (uint32_t)trailer[3] << 24;
    if (data->size == 0 || data->size > 64 * 1024 * 1024) {
	/* The legacy reader leaves rows from these extents unavailable. */
	fprintf(stderr, "warning: %s: gzip overview data outside native size limits; rows skipped\n", path);
	data->size = 0;
	close(fd);
	return;
    }
    data->inflated = malloc(data->size);
    if (data->inflated == NULL)
	sourceError(path, "out of memory");
    gz = gzdopen(fd, "rb");
    if (gz == NULL)
	sourceError(path, "unable to open gzip overview data");
    valid = gzread(gz, data->inflated, data->size) == (int)data->size &&
	    gzread(gz, &extra, 1) == 0;
    if (gzclose(gz) != Z_OK || !valid)
	sourceError(path, "corrupt gzip overview data");
}

static void
openData(DataFile *data, int directory, const char *group, int iteration,
	 artno_t base, GroupHashType *layout)
{
    const char *name = relativeGroupPath(group, GRPFTYPE_DATA, base, iteration, layout);
    struct stat st;
    char path[PATH_MAX + 3];
    int fd;

    closeData(data);
    data->base = base;
    data->fd = openFile(directory, name, &st);
    if (data->fd >= 0)
	return;
    snprintf(path, sizeof(path), "%s.gz", name);
    fd = openFile(directory, path, &st);
    if (fd < 0)
	return;
    inflateData(data, fd, st.st_size, path);
}

static ssize_t
readData(DataFile *data, void *buf, size_t length, off_t offset)
{
    size_t total = 0;

    if (data->inflated != NULL) {
	if ((uintmax_t)offset >= data->size)
	    return(0);
	if (length > data->size - offset)
	    length = data->size - offset;
	memcpy(buf, data->inflated + offset, length);
	return(length);
    }
    while (total < length) {
	ssize_t n = pread(data->fd, (char *)buf + total, length - total, offset + total);

	if (n == 0)
	    break;
	if (n < 0) {
	    if (errno == EINTR)
		continue;
	    return(-1);
	}
	total += n;
    }
    return(total);
}

/*
 * OverHeaderIsArticle() with each method that can have made the record's
 * Message-ID hash (msgidhash, hash): the overview does not say which.
 */
static int
headerIsArticle(const unsigned char *header, const OverArt *row, const char *group,
		artno_t number)
{
    static const int methods[][2] = {
	{ MSGIDHASH_SIPHASH, HASH_CRC }, { MSGIDHASH_HASH, HASH_CRC }, { MSGIDHASH_HASH, HASH_PRIME }
    };
    int groupMethod = DOpts.HashMethod;		/* GFName() needs it */
    int found = 0;

    for (size_t i = 0; i < sizeof(methods) / sizeof(methods[0]) && !found; ++i) {
	DOpts.MsgIdHashMethod = methods[i][0];
	DOpts.HashMethod = methods[i][1];
	found = OverHeaderIsArticle((const char *)header, row->oa_Bytes, group, number,
				    row->oa_MsgHash);
    }
    DOpts.HashMethod = groupMethod;
    return(found);
}

/* Use the guard-byte, metadata and header rules of the default GetOverRecord path. */
static void
exportRow(DataFile *data, const char *group, artno_t number, const OverArt *row,
	  unsigned char *buf)
{
    int prefix = row->oa_SeekPos != 0;
    size_t size = row->oa_Bytes + 1 + prefix;
    unsigned char *header = buf + prefix;
    ssize_t got = readData(data, buf, size, (off_t)row->oa_SeekPos - prefix);

    if (got < 0)
	sourceError(group, "unable to read overview data");
    if ((size_t)got != size || *header == 0 || (prefix && buf[0] != 0) ||
	header[row->oa_Bytes] != 0)
	return;
    /*
     * The record can be one of a number k * 2^31 below, with this header
     * at its offset in number's data file (GetOverRecord(), D-344).
     */
    if (number > OA_ARTNOMASK && !headerIsArticle(header, row, group, number))
	return;
    printf("R\t%lld\t%u\t%d\t%lld\t%d\n", number, row->oa_TimeRcvd,
	   row->oa_ArtSize, (long long)row->oa_Lines - 1, row->oa_Bytes);
    if (fwrite(header, 1, row->oa_Bytes, stdout) != (size_t)row->oa_Bytes)
	sourceError("stdout", "unable to write overview data");
}

static void
exportNumber(NativeGroup *group, uint64_t number)
{
    OverArt row;
    artno_t base;

    memcpy(&row, group->records + (number % group->slots) * sizeof(row), sizeof(row));
    if (!OA_ARTNOEQ((artno_t)number, row.oa_ArtNo) || row.oa_Bytes <= 0 ||
	row.oa_Bytes > OVER_HMAPSIZE / 2 || row.oa_SeekPos < 0 ||
	(group->ageLimit > 0 &&
	 (int)((uint64_t)group->asOf - (uint64_t)row.oa_TimeRcvd) > group->ageLimit))
	return;
    base = number & ~((uint64_t)group->entries - 1);
    if (group->data.base != base)
	openData(&group->data, group->directory, group->name, group->iteration, base, group->layout);
    if (group->data.fd >= 0 || group->data.inflated != NULL)
	exportRow(&group->data, group->name, number, &row, group->buffer);
}

static int
compareNumbers(const void *left, const void *right)
{
    uint64_t a = *(const uint64_t *)left;
    uint64_t b = *(const uint64_t *)right;

    return((a > b) - (a < b));
}

/* A power-of-two data block fits within one epoch of the 31-bit slot tag. */
static void
exportBlock(NativeGroup *group, uint64_t first, uint64_t last)
{
    if (last - first < group->slots) {
	for (uint64_t n = first; n <= last; ++n)
	    exportNumber(group, n);
	return;
    }

    uint64_t epoch = first & ~(uint64_t)OA_ARTNOMASK;
    uint64_t *numbers = malloc(group->slots * sizeof(*numbers));
    size_t count = 0;

    if (numbers == NULL)
	sourceError(group->name, "out of memory");
    for (size_t slot = 0; slot < group->slots; ++slot) {
	OverArt row;
	uint64_t number;

	memcpy(&row, group->records + slot * sizeof(row), sizeof(row));
	if (row.oa_ArtNo < 0)
	    continue;
	number = epoch | (uint64_t)row.oa_ArtNo;
	if (number >= first && number <= last && number % group->slots == slot)
	    numbers[count++] = number;
    }
    qsort(numbers, count, sizeof(*numbers), compareNumbers);
    for (size_t i = 0; i < count; ++i)
	exportNumber(group, numbers[i]);
    free(numbers);
}

/* The index only stores low bits. Use existing data filenames to locate
 * blocks in a sparse range, including blocks in different 31-bit epochs. */
static void
exportSparse(NativeGroup *group, uint64_t low, uint64_t high)
{
    char path[PATH_MAX];
    char *filename;
    const char *parent = ".";
    const char *numberField;
    const char *suffix;
    size_t prefixLen, suffixLen;
    size_t count = 0, capacity = 0;
    uint64_t *bases = NULL;
    uint64_t mask = group->entries - 1;
    int fd;
    DIR *dir;

    snprintf(path, sizeof(path), "%s", relativeGroupPath(group->name, GRPFTYPE_DATA, 0,
							    group->iteration, group->layout));
    filename = strrchr(path, '/');
    if (filename != NULL) {
	*filename++ = '\0';
	parent = path;
    } else {
	filename = path;
    }
    if (group->layout->gh_type == HASHGRP_CRC || group->layout->gh_type == HASHGRP_HIER)
	numberField = strchr(filename, '.');
    else
	numberField = strrchr(filename, '.');
    if (numberField == NULL || numberField[1] != '0')
	sourceError(group->name, "unexpected native data filename");
    prefixLen = ++numberField - filename;
    suffix = numberField + 1;
    suffixLen = strlen(suffix);

    fd = openat(group->directory, parent, O_RDONLY | O_DIRECTORY);
    if (fd < 0 || (dir = fdopendir(fd)) == NULL)
	sourceError(parent, strerror(errno));
    for (;;) {
	struct dirent *entry;
	const char *digits;
	char *end;
	uint64_t base;

	errno = 0;
	entry = readdir(dir);
	if (entry == NULL) {
	    if (errno != 0)
		sourceError(parent, strerror(errno));
	    break;
	}
	if (strncmp(filename, entry->d_name, prefixLen) != 0)
	    continue;
	digits = entry->d_name + prefixLen;
	if (*digits < '0' || *digits > '9' ||
	    (*digits == '0' && digits[1] >= '0' && digits[1] <= '9'))
	    continue;
	base = strtoll(digits, &end, 10);
	if (errno || (base & mask) || base > high || base + mask < low ||
	    strncmp(end, suffix, suffixLen) != 0)
	    continue;
	end += suffixLen;
	if (*end != '\0' && strcmp(end, ".gz") != 0)
	    continue;
	if (count == capacity) {
	    if (capacity > SIZE_MAX / sizeof(*bases) / 2)
		sourceError(group->name, "too many native data files");
	    capacity = capacity ? capacity * 2 : 16;
	    bases = realloc(bases, capacity * sizeof(*bases));
	    if (bases == NULL)
		sourceError(group->name, "out of memory");
	}
	bases[count++] = base;
    }
    closedir(dir);

    if (count > 1)
	qsort(bases, count, sizeof(*bases), compareNumbers);
    for (size_t i = 0; i < count; ++i) {
	uint64_t base = bases[i];
	uint64_t end = base + mask;

	if (i == 0 || base != bases[i - 1])
	    exportBlock(group, base > low ? base : low, end < high ? end : high);
    }
    free(bases);
}

static int
exportGroup(int directory, GroupHashType *layout, const char *group,
	    artno_t low, artno_t high, int iter, artno_t asOf, unsigned char *buf)
{
    struct stat st;
    int limit;
    int maxArts = DEFMAXARTSINGROUP;
    int entries = OD_HARTS;
    int activeIter = iter;
    artno_t first = low > high ? high : low;
    const char *map = NULL;
    size_t slots = 0;
    OverExpire expire;
    OverHead head;

    GetOverExpire(group, &expire);
    double seconds = expire.oe_LimitDays * 24.0 * 60.0 * 60.0;
    if (!(seconds >= INT_MIN && seconds <= INT_MAX))
	sourceError(group, "invalid overview age limit");
    limit = (int)seconds;

    for (;;) {
	const char *path = relativeGroupPath(group, GRPFTYPE_OVER, 0, iter, layout);
	int fd = openFile(directory, path, &st);
	if (fd < 0)
	    break;
	if (st.st_size < (off_t)sizeof(head) ||
	    (uintmax_t)st.st_size > SIZE_MAX ||
	    pread(fd, &head, sizeof(head), 0) != sizeof(head))
	    sourceError(group, "incomplete native overview index");
	if (head.oh_ByteOrder != OH_BYTEORDER || head.oh_Version < 0 ||
	    head.oh_Version > OH_VERSION || head.oh_HeadSize < 16 ||
	    head.oh_HeadSize > st.st_size || head.oh_MaxArts < 0)
	    sourceError(group, "unsupported native overview header");
	if (head.oh_Version > 1 && strncmp(group, head.oh_Gname, sizeof(head.oh_Gname)) != 0) {
	    close(fd);
	    if (iter == INT_MAX || layout->gh_type == HASHGRP_HIER)
		sourceError(group, "overview group name mismatch");
	    ++iter;
	    continue;
	}
	slots = (st.st_size - head.oh_HeadSize) / sizeof(OverArt);
	if (!slots)
	    sourceError(group, "native overview index has no slots");
	map = mmap(NULL, st.st_size, PROT_READ, MAP_PRIVATE, fd, 0);
	close(fd);
	if (map == MAP_FAILED)
	    sourceError(group, "unable to map native overview index");
	maxArts = head.oh_MaxArts;
	if (head.oh_Version >= 3 && head.oh_DataEntries > 0 &&
	    (head.oh_DataEntries & (head.oh_DataEntries - 1)) == 0)
	    entries = head.oh_DataEntries;
	break;
    }
    if (first <= high - maxArts) {
	first = high - maxArts;
	if (map != NULL) {
	    OverArt row;

	    /* high has the same slot: as in GroupBounds() */
	    memcpy(&row, map + head.oh_HeadSize + ((uint64_t)first & INT64_MAX) % slots * sizeof(row), sizeof(row));
	    if (!OA_ARTNOEQ(first, row.oa_ArtNo) || !OA_ARTVALID(&row))
		++first;
	}
    }
    if (high == 0)
	first = 1;
    printf("G\t%s\t%lld\t%lld\t%lld\t%d\n", group, low, high, first,
	   map != NULL ? iter : activeIter);

    if (map != NULL) {
	NativeGroup source = {
	    .directory = directory, .layout = layout, .name = group,
	    .iteration = iter, .entries = entries, .ageLimit = limit, .asOf = asOf,
	    .records = map + head.oh_HeadSize, .slots = slots,
	    .data = {.fd = -1, .base = -1}, .buffer = buf
	};
	uint64_t start = low > 0 ? low : 1;
	uint64_t end = high;

	if (start <= end) {
	    if (end - start < slots)
		exportBlock(&source, start, end);
	    else
		exportSparse(&source, start, end);
	}
	closeData(&source.data);
	munmap((void *)map, st.st_size);
    }
    puts("E");
    return(slots != 0);
}

int
main(int argc, char **argv)
{
    GroupHashType layout = {0};
    char *record = NULL;
    size_t capacity = 0;
    ssize_t length;
    int root, fd;
    struct stat st;
    FILE *active, *expire;
    unsigned char *buf;
    artno_t asOf;
    size_t missing = 0;
    int allowMissing = argc == 8 && strcmp(argv[7], "--allow-missing-indexes") == 0;

    if ((argc != 7 && !allowMissing) || SetGroupHashMethod(argv[4], &layout) != 0 ||
	SetHashMethod(argv[5], &DOpts.HashMethod) != 0) {
	fprintf(stderr, "usage: %s ACTIVE GROUP_ROOT EXPIRE_CTL LAYOUT HASH AS_OF"
	    " [--allow-missing-indexes]\n", argv[0]);
	return(1);
    }
    asOf = parseNumber(argv[6], strlen(argv[6]), "as-of time");
    fd = openFile(AT_FDCWD, argv[1], &st);
    if (fd < 0 || (active = fdopen(fd, "r")) == NULL)
	sourceError(argv[1], "unable to open native active file");
    if (getline(&record, &capacity, active) < 0 || strncmp(record, "$V00.00 ", 8) != 0)
	sourceError(argv[1], "invalid native active header");
    root = open(argv[2], O_RDONLY | O_DIRECTORY);
    if (root < 0)
	sourceError(argv[2], strerror(errno));
    fd = openFile(AT_FDCWD, argv[3], &st);
    if (fd < 0 || (expire = fdopen(fd, "r")) == NULL)
	sourceError(argv[3], "unable to open native expiry rules");
    loadExpireCtl(expire);
    if (ferror(expire))
	sourceError(argv[3], "unable to read native expiry rules");
    fclose(expire);
    buf = malloc(OVER_HMAPSIZE / 2 + 2);
    if (buf == NULL)
	sourceError(argv[2], "out of memory");

    while ((length = getline(&record, &capacity, active)) >= 0) {
	char group[MAXGNAME];
	int size;
	const char *name;
	artno_t iteration;
	artno_t low, high;

	if (record[0] != '+')
	    continue;
	if (length > INT_MAX || record[length - 1] != '\n')
	    sourceError(argv[1], "incomplete native active record");
	name = KPDBGetField(record, length, NULL, &size, NULL);
	if ((size_t)size >= sizeof(group) || memchr(name, 0, size) != NULL)
	    sourceError(argv[1], "invalid group name");
	memcpy(group, name, size);
	group[size] = '\0';
	if (ValidGroupName(group) < 0)
	    sourceError(group, "invalid group name");
	iteration = activeNumber(record, length, "ITER", "0");
	if (iteration > INT_MAX)
	    sourceError(group, "invalid overview iteration");
	low = activeNumber(record, length, "NB", NULL);
	high = activeNumber(record, length, "NE", NULL);
	if (!exportGroup(root, &layout, group, low, high, iteration, asOf, buf) && high > 0 && low <= high)
	    ++missing;
    }
    if (ferror(active))
	sourceError(argv[1], "unable to read native active file");
    if (missing != 0)
	fprintf(stderr, "%s: %zu nonempty active ranges have no matching overview index; check layout and hash\n",
		allowMissing ? "warning" : "error", missing);
    puts("Z");
    if (fflush(stdout) != 0)
	sourceError("stdout", "unable to finish overview export");
    free(buf);
    free(record);
    fclose(active);
    close(root);
    return(missing != 0 && !allowMissing);
}
