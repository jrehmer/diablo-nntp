/* Use the reader API on a disposable copy for the offline verifier test. */
#include <dreaderd/defs.h>
#include <dreaderd/overstore.h>

void loadExpireCtl(FILE *file);
int SetHashMethod(const char *option, int *method);

static void
emitPoint(artno_t number, const OverStorePoint *point)
{
    printf("R\t%lld\t%d\t%d\t%d\t%d\n", number, point->timeRcvd,
	   point->articleSize, point->lines, point->headerLen);
    if (fwrite(point->header, 1, point->headerLen, stdout) != (size_t)point->headerLen)
	exit(1);
}

int
main(int argc, char **argv)
{
    FILE *expire;
    int length;
    GroupDef groups = {0};
    Connection conn = {0};
    size_t missing = 0;
    int allowMissing = argc == 8 && strcmp(argv[7], "--allow-missing-indexes") == 0;

    if ((argc != 7 && !allowMissing) || SetGroupHashMethod(argv[4], &DOpts.ReaderGroupHashMethod) != 0 ||
	SetHashMethod(argv[5], &DOpts.HashMethod) != 0)
	return(1);
    MyGroupHome = argv[2];
    CurTime.tv_sec = strtoll(argv[6], NULL, 10);
    KDBActive = KPDBOpen(argv[1], O_RDWR);
    expire = fopen(argv[3], "r");
    if (KDBActive == NULL || expire == NULL)
	return(1);
    loadExpireCtl(expire);
    fclose(expire);
    conn.co_Auth.dr_GroupDef = &groups;

    for (int offset = KPDBScanFirst(KDBActive, 0, &length); offset;
	 offset = KPDBScanNext(KDBActive, offset, 0, &length)) {
	const char *record = KPDBReadRecordAt(KDBActive, offset, 0, NULL);
	int nameLen;
	const char *name = KPDBGetField(record, length, NULL, &nameLen, NULL);
	char group[MAXGNAME];
	artno_t low = strtoll(KPDBGetField(record, length, "NB", NULL, "-1"), NULL, 10);
	artno_t high = strtoll(KPDBGetField(record, length, "NE", NULL, "-1"), NULL, 10);
	int iter = atoi(KPDBGetField(record, length, "ITER", NULL, "0"));
	OverInfo *info;

	if (nameLen <= 0 || (size_t)nameLen >= sizeof(group))
	    return(1);
	memcpy(group, name, nameLen);
	group[nameLen] = '\0';
	if (SelectGroup(&conn, group) < 0)
	    return(1);
	if ((info = GetOverInfo(group)) != NULL) {
	    iter = info->ov_Iter;
	    PutOverInfo(info);
	} else if (high > 0 && low <= high) {
	    ++missing;
	}
	printf("G\t%s\t%lld\t%lld\t%lld\t%d\n", group, low, high, conn.co_ArtBeg, iter);
	for (artno_t number = low > 0 ? low : 1; number <= high; ++number) {
	    OverStorePoint point;
	    if (OverStoreReadPoint(group, number, &point))
		emitPoint(number, &point);
	    if (number == high)
		break;
	}
	puts("E");
    }
    zfreeStr(&conn.co_MemPool, &conn.co_GroupName);
    FlushOverCache();
    KPDBClose(KDBActive);
    if (missing != 0)
	fprintf(stderr, "%s: %zu nonempty active ranges have no matching overview index; check layout and hash\n",
		allowMissing ? "warning" : "error", missing);
    puts("Z");
    return(fflush(stdout) != 0 || (missing != 0 && !allowMissing));
}
