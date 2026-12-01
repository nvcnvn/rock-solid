// posix-eof <dir>: an extending write must not show bytes a shared mapping dirtied past the old end
// of file while that mapping is still held. Each case writes a short file, dirties bytes past its
// end through a mapping it keeps, extends the file past them by pwrite, ftruncate or pwrite from a
// second descriptor, then reads the gap by pread or a new mapping, at once and 1.5 s later. Built
// and run by scripts/posix.sh.
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

static int failed, untested;

static void die(const char *what)
{
	perror(what);
	exit(2);
}

static void check(const char *name, const unsigned char *b, int from, int to)
{
	for (int i = from; i < to; i++)
		if (b[i] != 0) {
			printf("FAIL %s: byte %d of the gap reads 0x%x\n", name, i, b[i]);
			failed++;
			return;
		}
}

// ext: 0 pwrite, 1 ftruncate, 2 pwrite from a second descriptor; rd: 0 pread, 1 a new mapping.
static void one(const char *dir, int ext, int rd, int iter, int delay)
{
	char name[64], path[4096];
	unsigned char a[200], buf[4096], *m, *r;
	int fd, fd2, eof = 100 + (iter % 7) * 13, end = 3000 + iter % 50;

	snprintf(name, sizeof name, "ext%d-rd%d-d%d-i%d", ext, rd, delay, iter);
	snprintf(path, sizeof path, "%s/%s", dir, name);
	if ((fd = open(path, O_RDWR | O_CREAT | O_TRUNC, 0644)) < 0)
		die("open");
	memset(a, 'A', sizeof a);
	if (pwrite(fd, a, eof, 0) != eof || pread(fd, buf, eof, 0) != eof)
		die("pwrite");
	if ((m = mmap(NULL, 4096, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0)) == MAP_FAILED)
		die("mmap");
	memset(m + 2000, 0xAA, 16);
	if (ext == 1) {
		if (ftruncate(fd, end + 1) < 0)
			die("ftruncate");
	} else {
		fd2 = ext == 0 ? fd : open(path, O_RDWR);
		if (fd2 < 0 || pwrite(fd2, "Z", 1, end) != 1)
			die("extend");
		if (fd2 != fd)
			close(fd2);
	}
	// The held mapping still shows its bytes, so the gap's read below meets the dirtied page.
	if (m[2000] != 0xAA)
		untested++;
	if (delay)
		usleep(delay * 1000);
	if (rd == 0) {
		memset(buf, 0x55, sizeof buf);
		if (pread(fd, buf, end + 1, 0) != end + 1)
			die("pread");
		check(name, buf, eof, end);
	} else {
		if ((r = mmap(NULL, 4096, PROT_READ, MAP_SHARED, fd, 0)) == MAP_FAILED)
			die("mmap");
		check(name, r, eof, end);
		munmap(r, 4096);
	}
	munmap(m, 4096);
	close(fd);
}

int main(int argc, char **argv)
{
	int n = 0;
	if (argc != 2) {
		fprintf(stderr, "usage: posix-eof <dir>\n");
		return 2;
	}
	for (int delay = 0; delay <= 1500; delay += 1500)
		for (int ext = 0; ext < 3; ext++)
			for (int rd = 0; rd < 2; rd++)
				for (int i = 0; i < (delay ? 3 : 200); i++, n++)
					one(argv[1], ext, rd, i, delay);
	printf("posix-eof: %d cases, %d showed dirtied bytes past the end, %d lost the mapping's bytes\n", n, failed, untested);
	return failed || untested;
}
