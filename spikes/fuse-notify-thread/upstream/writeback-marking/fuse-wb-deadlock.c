// SPDX-License-Identifier: GPL-2.0
/*
 * fuse-wb-deadlock: can a write whose source is a mapping of the same file
 * hang against an open() of that file?
 *
 * One thread loops over pwrite(fd, map, 256k, 4096), where map is a shared
 * mapping of the file's start, so each page written is the source of the
 * next one.  Opener threads open and close the file.
 *
 * usage: fuse-wb-deadlock <file> <seconds> [openers]
 * Prints "ok" and exits 0, or prints "HUNG" when no write finishes for 10 s
 * and then waits to be killed, so that its threads' stacks can be read.
 */
#include <err.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/mman.h>
#include <unistd.h>

#define PG 4096
#define LEN (64 * PG)

static const char *path;
static volatile long writes, opens;

static void *writer(void *arg)
{
	int fd = open(path, O_RDWR);
	char *map;

	if (fd < 0)
		err(2, "open");
	map = mmap(NULL, LEN, PROT_READ, MAP_SHARED, fd, 0);
	if (map == MAP_FAILED)
		err(2, "mmap");
	for (;;) {
		if (pwrite(fd, map, LEN, PG) < 0)
			err(2, "pwrite");
		writes++;
	}
	return arg;
}

static void *opener(void *arg)
{
	for (;;) {
		int fd = open(path, O_RDONLY);

		if (fd < 0)
			err(2, "open");
		close(fd);
		__atomic_fetch_add(&opens, 1, __ATOMIC_RELAXED);
	}
	return arg;
}

int main(int argc, char **argv)
{
	static char buf[LEN + PG];
	int secs, openers, fd, idle = 0;
	long last = -1;
	pthread_t t;

	if (argc < 3)
		errx(2, "usage: %s <file> <seconds> [openers]", argv[0]);
	path = argv[1];
	secs = atoi(argv[2]);
	openers = argc > 3 ? atoi(argv[3]) : 2;
	setvbuf(stdout, NULL, _IOLBF, 0);

	fd = open(path, O_RDWR | O_CREAT | O_TRUNC, 0644);
	if (fd < 0 || write(fd, buf, sizeof(buf)) != sizeof(buf))
		err(2, "%s", path);
	close(fd);

	if (pthread_create(&t, NULL, writer, NULL))
		errx(2, "pthread_create");
	while (openers--)
		if (pthread_create(&t, NULL, opener, NULL))
			errx(2, "pthread_create");

	for (int s = 0; s < secs || idle; s++) {
		sleep(1);
		idle = writes == last ? idle + 1 : 0;
		last = writes;
		if (idle == 10) {
			printf("HUNG: no write finished for 10 s, after %ld writes and %ld opens\n",
			       writes, opens);
			pause();
		}
	}
	printf("ok: %ld writes, %ld opens in %d s\n", writes, opens, secs);
	_exit(0);
}
