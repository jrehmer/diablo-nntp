
/*
 * UTIL/DFEEDRESR.C - show which dnewsfeeds entries match an article
 *
 */

#include "defs.h"

void LoadArt(void);
int fwCallBack(const char *hlabel, const char *msgid, const char *path, const char *offsize, int plfo, int headOnly, const char *artType, int lines, const char *cSize);

char *Label = NULL;
char *Newsgroups = NULL;
char *Dist = "";
char *Size = "1000";
char *NumPath = "1";
char *MessageId = NULL;
int ArtType = ARTTYPE_DEFAULT;
int TextBinType = -1;	/* with 'textbinary' in a label: see ArticleTypeTextBinaryType() */
long TextBinSize = -1;	/* and ArticleTypeTextBinarySize() */
int TextBinSet = 0;
int HeadOnly = 0;
int Spam = 0;

void
Usage(char *progname)
{
    char *p;

    p = strrchr(progname, '/');
    if (p == NULL)
	p = progname;
    else
	p++;
    printf("This program shows which dnewsfeeds entries match an article\n");
    printf("Usage: %s [-a] [-F] [-h] [-l label ] [-N dnewsfeeds] [-n newsgroups]\n", p);
    printf("           [-t arttypes] [-D distribution] [-s size] [ -p numpath]\n");
    printf("           [-M msgid] [-d[n]]\n");
    printf("   -a  Load an article from STDIN and match it against dnewsfeeds\n");
    printf("   -d  Enable more verbose tracing of dnewsfeeds matching\n");
    printf("   -D  Set Distribution: header\n");
    printf("   -F  Dump the in-memory view of dnewsfeeds\n");
    printf("   -h  Set header-only feed\n");
    printf("   -l  Only load a single dnewsfeeds label\n");
    printf("   -m  Specify Message-ID\n");
    printf("   -N  Specify dnewsfeeds file to use (default from diablo.config)\n");
    printf("   -n  Set Newsgroups: header\n");
    printf("   -p  Set number of Patch: entries\n");
    printf("   -S  Mark the article as spam\n");
    printf("   -s  Set article size (bytes)\n");
    printf("   -t  Set article type (binary, mime, etc)\n");
    printf("   -X  Print out the spool the article would be stored into\n");
    exit(1);
}

int
main(int ac, char **av)
{
    int LoadArticle = 0;
    int DumpFeeds = 0;
    int SpoolMatch = 0;

    if (ac < 1)
	Usage(av[0]);

    LoadDiabloConfig(ac, av);

    /*
     * Options
     */

    {
	int i;

	for (i = 1; i < ac; ++i) {
	    char *ptr = av[i];

	    if (*ptr != '-')
		continue;
	    ptr += 2;
	    switch(ptr[-1]) {
	    case 'a':
		LoadArticle = 1;
		break;
	    case 'C':
		if (*ptr == 0)
		    ++i;
		break;
	    case 'D':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		Dist = ptr;
		break;
	    case 'd':
		if (isdigit((int)(unsigned char)*ptr)) {
		    DebugOpt = strtol(ptr, NULL, 0);
		} else {
		    --ptr;
		    while (*ptr == 'd') {
			++DebugOpt;
			++ptr;
		    }
		}
		FeedDebug = 1;
		break;
	    case 'F':
		DumpFeeds = 1;
		break;
	    case 'h':
		HeadOnly = 1;
		break;
	    case 'l':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		Label = ptr;
		break;
	    case 'M':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		MessageId = ptr;
		break;
	    case 'N':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		DNewsfeedsPat = ptr;
		break;
	    case 'n':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		Newsgroups = ptr;
		break;
	    case 'p':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		NumPath = ptr;
		break;
	    case 'S':
		Spam = 1;
		break;
	    case 's':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		Size = ptr;
		break;
	    case 't':
		if (*ptr == 0) {
		    ++i;
		    ptr = av[i];
		}
		ArtType = ArtTypeConv(ptr);
		break;
	    case 'V':
		PrintVersion();
		break;
	    case 'X':
		SpoolMatch = 1;
		break;
	    default:
		Usage(av[0]);
	    }
	}
    }

    LoadNewsFeed(0, 1, Label);

    if (LoadArticle)
	LoadArt();

    if (DumpFeeds) {
	if (Label == NULL)
	    DumpAllFeedInfo(stdout);
	else
	    DumpFeedInfo(stdout, Label);
	exit(0);
    }

    if (Newsgroups == NULL) {
	printf("Missing Newsgroups\n\n");
	Usage(av[0]);
    }

    {
	char artType[32];
	char offSize[64];
	sprintf(artType, "%06x", ArtType);
	snprintf(offSize, sizeof(offSize), "0,%s", Size);

	printf("Matching:\n");
	printf("\tNewsgroups: %s\n", Newsgroups);
	printf("\tDistribution: %s\n", Dist);
	printf("\tSize: %s\n", Size);
	printf("\tMessage-ID: %s\n", MessageId != NULL ? MessageId : "NONE");
	printf("\tNumPath: %s\n", NumPath);
	printf("\tArtType: %s\n", artType);
	if (TextBinSet) {
	    /* the type a label with 'textbinary' is checked with, none = not within the limit */
	    if (TextBinType < 0)
		printf("\tTextBinaryType: none\n");
	    else
		printf("\tTextBinaryType: %06x\n", TextBinType);
	    printf("\tTextBinarySize: %ld\n", TextBinSize);
	}
	printf("\tHeadOnly: %s\n", HeadOnly ? "Yes" : "No");
	printf("\tSpam: %s\n", Spam ? "Yes" : "No");
	if (SpoolMatch) {
	    uint16 Spool;
	    LoadSpoolCtl(0, 1);
	    AllocateSpools(0);
	    Spool = GetSpool(MessageId, Newsgroups, atoi(Size),
                        ArtType, Label, NULL, NULL, NULL);
	    printf("\nMatched spool: ");
	    if (Spool == (uint16)-3)
		printf("DontStore\n");
	    else if (Spool == (uint16)-2)
		printf("RejectArt\n");
	    else if (Spool == (uint16)-1)
		printf("NoSpool\n");
	    else
		printf("%02d\n", Spool);
		

	    exit(0);
	}
	FeedWrite(0, fwCallBack, MessageId != NULL ? MessageId : "", "",
			offSize, Newsgroups, NumPath, Dist,
			HeadOnly ? "1" : "0",
			artType, Spam, -1,
			(TextBinSize > 0 && TextBinType >= 0) ? TextBinSize : -1,
			TextBinType, NULL);
    }

    exit(0);
}

int
fwCallBack(const char *hlabel, const char *msgid, const char *path, const char *offsize, int plfo, int headOnly, const char *artType, int lines, const char *cSize)
{
    printf("Matched: %s\n", hlabel);
    return(1);
}

/*
 * pathLine() - the value of a Path: line, or a continuation line of it (fold),
 *		as pathAdd() in diablo copies it: no white space next to a "!"
 *		or at the end of a line, and a fold separates two elements.
 */
static void
pathLine(const char *s, int fold)
{
    static char d[65536];
    static int n;
    int ws = 0;

    if (!fold)
	n = 0;
    for (; *s && n < (int)sizeof(d) - 2; ++s) {
	if (*s == '\r')
	    continue;
	if (*s == ' ' || *s == '\t') {
	    ++ws;
	    continue;
	}
	if (*s != '!' && n > 0 && d[n - 1] != '!') {
	    if (fold)
		d[n++] = '!';
	    else
		for (; ws > 0 && n < (int)sizeof(d) - 2; --ws)
		    d[n++] = ' ';
	}
	fold = ws = 0;
	d[n++] = *s;
    }
    d[n] = 0;
    NumPath = d;
}

void
LoadArt(void)
{
    char buf[65536];
    int arttype = ARTTYPE_DEFAULT;
    int inHeader = 1;
    int inPath = 0;
    int inMsgId = 0;
    int size = 0;

    /* as LoadArticle() in diablo does: a binary in a text article is measured */
    TextBinSet = (FeedTextBinaryMax() > 0);
    ArticleTypeTextBinary(FeedTextBinaryMax());
    InitArticleType();

    while (fgets(buf, sizeof(buf), stdin) != NULL) {
	int len = strlen(buf);
	size += len;

	/*
	 * The blank line after the headers, LF or CRLF.  This still ends the
	 * headers at a 2-byte CR LF: in an article with LF line ends (the
	 * text form diablo stores with wireformat off) a header line that
	 * held a lone CR (CR CR LF from the peer, stored as CR LF) ends them
	 * here, earlier than in diablo, which keeps it as a header line
	 * (LoadArticle()).  It cannot be told from a CRLF file's empty line;
	 * such an article gives diablo's header block in CRLF form, where
	 * that line is CR CR LF.
	 */
	if (len == 1 || (len == 2 && buf[0] == '\r'))
	    inHeader = 0;

	/* a piece of a line longer than buf has no newline and is passed whole */
	if (len > 0 && buf[len - 1] == '\n')
	    arttype = ArticleType(buf, len - 1, inHeader);
	else
	    arttype = ArticleTypePiece(buf, len, inHeader);

	if (len < 2)
	    continue;

	buf[len - 1] = 0;

	if (inHeader) {
	    if (*buf != ' ' && *buf != '\t')
		inPath = inMsgId = 0;
	    else if (inPath)
		pathLine(buf, 1);
	    else if (inMsgId && strcmp(MessageId, "<>") == 0)
		MessageId = strdup(MsgId(buf, NULL));
	    if (strncasecmp(buf, "Message-ID:", 11) == 0) {
		MessageId = strdup(MsgId(buf + 11, NULL));
		inMsgId = 1;	/* "<>": it can be on the next line */
	    }
	    if (strncasecmp(buf, "Newsgroups:", 11) == 0)
		Newsgroups = strdup(buf + 11);
	    else if (strncasecmp(buf, "Distribution:", 13) == 0)
		Dist = strdup(buf + 13);
	    else if (strncasecmp(buf, "Path:", 5) == 0) {
		pathLine(buf + 5, 0);	/* the value, as for -p (D-714) */
		inPath = 1;
	    }
	}

    }
    arttype = ArticleTypeEnd();	/* the last decoded line of a base64 text part */
    TextBinSize = ArticleTypeTextBinarySize();
    TextBinType = ArticleTypeTextBinaryType();
    sprintf(buf, "%d", size);
    Size = strdup(buf);
    ArtType = arttype;
}
