// SPDX-License-Identifier: GPL-2.0
/*
 * fuse-wt-stale: does a read that starts after a write() returned see that
 * write's data?
 *
 * One writer thread stamps every 8-byte word of each pwrite() with the
 * write's sequence number and, once pwrite() has returned, records that
 * number per word.  Reader threads (pread(), or loads from a shared mapping)
 * snapshot the recorded numbers of a range, then read it; a word older than
 * its snapshot is a stale read: the read began after a write of that word
 * returned and still saw older data.  Opener threads open and close the file
 * in a loop.
 *
 * On a FUSE mount in write-through mode (no writeback_cache), a page cache
 * drop between fuse_fill_write_pages() unlocking a folio and the WRITE
 * reaching the server lets a concurrent read bring the old data back into
 * the page cache, where it stays after the write returns.  Drops come from
 * auto_inval_data on an mtime change (attr_timeout=0, as in libfuse's
 * example/passthrough) and from an open answered without FOPEN_KEEP_CACHE
 * (libfuse's example/passthrough_ll in its default cache mode).
 *
 * Usage: fuse-wt-stale [-t secs] [-p pages] [-r readers] [-m mmap_readers]
 *                      [-o openers] [-w max_write] [-R max_read] FILE
 * Exits 1 if any read was stale, 0 if none.
 */
#include <fcntl.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/mman.h>
#include <unistd.h>

static const char *path;
static long fsize, max_write = 3 * 4096, max_read = 4096;
static _Atomic uint64_t *returned;
static atomic_int stop, printed;
static atomic_long n_writes, n_reads, n_stale, n_mreads, n_mstale, n_opens;

static uint64_t rnd(uint64_t *s)
{
	*s ^= *s << 13;
	*s ^= *s >> 7;
	*s ^= *s << 17;
	return *s;
}

/* A random 8-byte aligned range of at most max bytes inside the file. */
static void range(uint64_t *s, long max, long *off, long *len)
{
	*len = 8 * (1 + rnd(s) % (max / 8));
	*off = 8 * (rnd(s) % (fsize / 8));
	if (*off + *len > fsize)
		*len = fsize - *off;
}

static int check(const uint64_t *got, const uint64_t *want, long off, long len,
		 const char *how)
{
	for (long i = 0; i < len / 8; i++) {
		if (got[i] >= want[i])
			continue;
		if (atomic_fetch_add(&printed, 1) < 10)
			printf("stale %s: offset %ld (page %ld) has write %llu, write %llu had returned\n",
			       how, off + 8 * i, (off + 8 * i) / 4096,
			       (unsigned long long)got[i], (unsigned long long)want[i]);
		return 1;
	}
	return 0;
}

static void *writer(void *arg)
{
	uint64_t s = 88172645463325252ULL, seq = 1;
	uint64_t *buf = malloc(max_write);
	int fd = open(path, O_WRONLY);

	(void)arg;
	if (fd < 0 || !buf) {
		perror("writer");
		exit(2);
	}
	while (!stop) {
		long off, len;

		range(&s, max_write, &off, &len);
		seq++;
		for (long i = 0; i < len / 8; i++)
			buf[i] = seq;
		if (pwrite(fd, buf, len, off) != len) {
			perror("pwrite");
			exit(2);
		}
		for (long i = 0; i < len / 8; i++)
			atomic_store(&returned[off / 8 + i], seq);
		n_writes++;
	}
	close(fd);
	return NULL;
}

static void *reader(void *arg)
{
	uint64_t s = (uintptr_t)arg * 2654435761ULL + 1;
	uint64_t *want = malloc(max_read), *got = malloc(max_read);
	int fd = open(path, O_RDONLY);

	if (fd < 0 || !want || !got) {
		perror("reader");
		exit(2);
	}
	while (!stop) {
		long off, len;

		range(&s, max_read, &off, &len);
		for (long i = 0; i < len / 8; i++)
			want[i] = atomic_load(&returned[off / 8 + i]);
		if (pread(fd, got, len, off) != len) {
			perror("pread");
			exit(2);
		}
		n_reads++;
		if (check(got, want, off, len, "pread"))
			n_stale++;
	}
	close(fd);
	return NULL;
}

static void *mreader(void *arg)
{
	uint64_t s = (uintptr_t)arg * 40503ULL + 7;
	uint64_t *want = malloc(max_read), *got = malloc(max_read);
	int fd = open(path, O_RDONLY);
	volatile const uint64_t *m;

	if (fd < 0 || !want || !got) {
		perror("mreader");
		exit(2);
	}
	m = mmap(NULL, fsize, PROT_READ, MAP_SHARED, fd, 0);
	if (m == MAP_FAILED) {
		perror("mmap");
		exit(2);
	}
	while (!stop) {
		long off, len;

		range(&s, max_read, &off, &len);
		for (long i = 0; i < len / 8; i++)
			want[i] = atomic_load(&returned[off / 8 + i]);
		for (long i = 0; i < len / 8; i++)
			got[i] = m[off / 8 + i];
		n_mreads++;
		if (check(got, want, off, len, "mmap"))
			n_mstale++;
	}
	munmap((void *)m, fsize);
	close(fd);
	return NULL;
}

static void *opener(void *arg)
{
	(void)arg;
	while (!stop) {
		int fd = open(path, O_RDONLY);

		if (fd >= 0)
			close(fd);
		n_opens++;
	}
	return NULL;
}

int main(int argc, char **argv)
{
	int secs = 10, nr = 4, nm = 1, no = 2, c, n = 0, fd;
	long pages = 16;
	pthread_t t[256];
	uint64_t *init;

	while ((c = getopt(argc, argv, "t:p:r:m:o:w:R:")) != -1) {
		switch (c) {
		case 't': secs = atoi(optarg); break;
		case 'p': pages = atol(optarg); break;
		case 'r': nr = atoi(optarg); break;
		case 'm': nm = atoi(optarg); break;
		case 'o': no = atoi(optarg); break;
		case 'w': max_write = atol(optarg); break;
		case 'R': max_read = atol(optarg); break;
		default: goto usage;
		}
	}
	if (optind != argc - 1 || pages < 1 || max_write < 8 || max_read < 8 ||
	    1 + nr + nm + no > 256)
		goto usage;
	path = argv[optind];
	fsize = pages * 4096;

	returned = calloc(fsize / 8, sizeof(*returned));
	init = calloc(fsize / 8, 8);
	if (!returned || !init)
		return 2;
	for (long i = 0; i < fsize / 8; i++)
		init[i] = returned[i] = 1;
	fd = open(path, O_WRONLY | O_CREAT | O_TRUNC, 0644);
	if (fd < 0 || pwrite(fd, init, fsize, 0) != fsize) {
		perror(path);
		return 2;
	}
	close(fd);

	pthread_create(&t[n++], NULL, writer, NULL);
	for (long i = 0; i < nr; i++)
		pthread_create(&t[n++], NULL, reader, (void *)(i + 1));
	for (long i = 0; i < nm; i++)
		pthread_create(&t[n++], NULL, mreader, (void *)(i + 1));
	for (long i = 0; i < no; i++)
		pthread_create(&t[n++], NULL, opener, NULL);
	sleep(secs);
	stop = 1;
	for (int i = 0; i < n; i++)
		pthread_join(t[i], NULL);

	printf("writes %ld, preads %ld (stale %ld), mmap reads %ld (stale %ld), opens %ld\n",
	       n_writes, n_reads, n_stale, n_mreads, n_mstale, n_opens);
	return n_stale || n_mstale;
usage:
	fprintf(stderr, "usage: %s [-t secs] [-p pages] [-r readers] [-m mmap_readers] [-o openers] [-w max_write] [-R max_read] FILE\n",
		argv[0]);
	return 2;
}
