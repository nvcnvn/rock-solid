// SPDX-License-Identifier: GPL-2.0
/*
 * fuse-ws4: does a read through a cached FUSE handle see writes another
 * client of the server made before the read started?
 *
 * The "other client" writes the server's backing file directly, then sets a
 * new mtime, as a network filesystem's server does for another node's write.
 * With attr_timeout=0 and auto_inval_data, each read() on the FUSE mount
 * fetches the attributes, sees the new mtime and drops the stale page cache.
 *
 * stale mode (-l none|write|extend|dwrite|dread):
 *   other   pwrite()s random ranges of the first half of the file to the
 *           backing file, futimens() a new mtime, then records, per 8-byte
 *           word, the write's sequence number.
 *   readers pread() random ranges of the first half through one FUSE handle
 *           opened at the start; a word older than the number recorded
 *           before the read began is a stale read.
 *   local   one more thread on the mount, writing the second half only:
 *           none (control), write (cached pwrite), extend (cached pwrite past
 *           the end, ftruncate back every 64), dwrite (O_DIRECT pwrite),
 *           dread (O_DIRECT pread).
 *
 * append mode: the other client appends 64-byte records to the backing file
 *   (O_APPEND, then a new mtime); a local thread appends records through an
 *   O_APPEND handle on the mount.  The file only grows, so a byte below the
 *   backing file's size never changes: readers pread() ranges of its last
 *   64 KiB through the mount, a mapped reader loads them from a shared
 *   mapping (up to the size the kernel holds, read without a fetch), and each
 *   compares with the backing file.  A difference is a stale read: bytes the
 *   file never held at that offset.
 *
 * -s usecs pauses the other client after each write: on a kernel without
 * multigrain timestamps (before 6.13) the backing file's mtime is coarse, so
 * two of its writes in one tick can show the kernel an mtime it already holds
 * in the moment before futimens(); a pause longer than a tick avoids that.
 *
 * Usage: fuse-ws4 [-t secs] [-r readers] [-m mmap_readers] [-l local]
 *                 [-s usecs] [-a] MOUNT_FILE BACKING_FILE
 * Exits 1 if any read was stale, 0 if none, 2 on error.
 */
#define _GNU_SOURCE
#include <fcntl.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#define PG 4096L
#define HALF (16 * PG)
#define REC 64
#define TAIL (16 * PG)
#define MAPLEN (1L << 30)

static const char *mpath, *bpath, *local = "none";
static int append_mode, pause_us;
static _Atomic uint64_t returned[HALF / 8];
static atomic_int stop, printed;
static atomic_long n_other, n_local, n_reads, n_stale, n_mreads, n_mstale;
static atomic_ullong mtime_seq;

static uint64_t rnd(uint64_t *s)
{
	*s ^= *s << 13;
	*s ^= *s >> 7;
	*s ^= *s << 17;
	return *s;
}

static void die(const char *what)
{
	perror(what);
	exit(2);
}

static int xopen(const char *p, int flags)
{
	int fd = open(p, flags);

	if (fd < 0)
		die(p);
	return fd;
}

static void new_mtime(int fd)
{
	uint64_t n = ++mtime_seq;
	struct timespec ts[2] = {
		{ .tv_nsec = UTIME_OMIT },
		{ .tv_sec = 1000000000 + n / 1000000000, .tv_nsec = n % 1000000000 },
	};

	if (futimens(fd, ts))
		die("futimens");
}

static void note(const char *how, long off, uint64_t got, uint64_t want)
{
	if (atomic_fetch_add(&printed, 1) < 10)
		printf("stale %s: offset %ld has %#llx, expected %#llx\n", how, off,
		       (unsigned long long)got, (unsigned long long)want);
}

static void *other(void *arg)
{
	uint64_t s = 88172645463325252ULL, seq = 1, buf[3 * PG / 8];
	int fd = xopen(bpath, append_mode ? O_WRONLY | O_APPEND : O_WRONLY);

	(void)arg;
	while (!stop) {
		if (append_mode) {
			seq++;
			for (int i = 0; i < REC / 8; i++)
				buf[i] = 0xa000000000000000ULL | seq;
			if (write(fd, buf, REC) != REC)
				die("append");
			new_mtime(fd);
			n_other++;
			continue;
		}
		long len = 8 * (1 + rnd(&s) % (sizeof(buf) / 8));
		long off = 8 * (rnd(&s) % (HALF / 8));

		if (off + len > HALF)
			len = HALF - off;
		seq++;
		for (long i = 0; i < len / 8; i++)
			buf[i] = seq;
		if (pwrite(fd, buf, len, off) != len)
			die("pwrite backing");
		new_mtime(fd);
		for (long i = 0; i < len / 8; i++)
			atomic_store(&returned[off / 8 + i], seq);
		n_other++;
		if (pause_us)
			usleep(pause_us);
	}
	close(fd);
	return NULL;
}

static void *local_thread(void *arg)
{
	uint64_t seq = 0, s = 1234567;
	int direct = !strcmp(local, "dwrite") || !strcmp(local, "dread");
	int fd = xopen(mpath, (append_mode ? O_WRONLY | O_APPEND : O_RDWR) | (direct ? O_DIRECT : 0));
	uint64_t *buf;

	(void)arg;
	if (posix_memalign((void **)&buf, PG, PG))
		die("memalign");
	while (!stop) {
		seq++;
		for (int i = 0; i < PG / 8; i++)
			buf[i] = 0xb000000000000000ULL | seq;
		if (append_mode) {
			if (write(fd, buf, REC) != REC)
				die("local append");
		} else if (!strcmp(local, "write") || !strcmp(local, "dwrite")) {
			if (pwrite(fd, buf, PG, HALF + PG * (rnd(&s) % 16)) != PG)
				die("local pwrite");
		} else if (!strcmp(local, "dread")) {
			if (pread(fd, buf, PG, HALF + PG * (rnd(&s) % 16)) != PG)
				die("local pread");
		} else if (!strcmp(local, "extend")) {
			if (seq % 64 == 0) {
				if (ftruncate(fd, 2 * HALF))
					die("local ftruncate");
			} else if (pwrite(fd, buf, PG, 2 * HALF + PG * (seq % 64)) != PG) {
				die("local extend");
			}
		}
		n_local++;
	}
	close(fd);
	return NULL;
}

static void *reader(void *arg)
{
	uint64_t s = (uintptr_t)arg * 2654435761ULL + 1;
	uint64_t want[PG / 8], got[PG / 8], back[PG / 8];
	int fd = (int)(intptr_t)arg >> 8, bfd = xopen(bpath, O_RDONLY);

	while (!stop) {
		long len = 8 * (1 + rnd(&s) % (PG / 8)), off, n;

		if (append_mode) {
			struct stat st;

			if (fstat(bfd, &st))
				die("fstat");
			off = st.st_size - TAIL + 8 * (rnd(&s) % (TAIL / 8));
			if (off < 0)
				off = 0;
			if (off + len > st.st_size)
				len = st.st_size - off;
			n = pread(fd, got, len, off);
			if (n < 0 || pread(bfd, back, n, off) != n)
				die("append pread");
			n_reads++;
			for (long i = 0; i < n / 8; i++)
				if (got[i] != back[i]) {
					note("pread", off + 8 * i, got[i], back[i]);
					n_stale++;
					break;
				}
			continue;
		}
		off = 8 * (rnd(&s) % (HALF / 8));
		if (off + len > HALF)
			len = HALF - off;
		for (long i = 0; i < len / 8; i++)
			want[i] = atomic_load(&returned[off / 8 + i]);
		if (pread(fd, got, len, off) != len)
			die("pread");
		n_reads++;
		for (long i = 0; i < len / 8; i++)
			if (got[i] < want[i]) {
				note("pread", off + 8 * i, got[i], want[i]);
				n_stale++;
				break;
			}
	}
	close(bfd);
	return NULL;
}

static void *mreader(void *arg)
{
	uint64_t s = (uintptr_t)arg * 40503ULL + 7, back[PG / 8];
	int fd = xopen(mpath, O_RDONLY), bfd = xopen(bpath, O_RDONLY);
	volatile const uint64_t *m = mmap(NULL, MAPLEN, PROT_READ, MAP_SHARED, fd, 0);

	if (m == MAP_FAILED)
		die("mmap");
	while (!stop) {
		struct statx kx;
		struct stat st;
		long len = 8 * (1 + rnd(&s) % (PG / 8)), off, end;

		if (statx(fd, "", AT_EMPTY_PATH | AT_STATX_DONT_SYNC, STATX_SIZE, &kx) || fstat(bfd, &st))
			die("stat");
		end = (long)kx.stx_size < st.st_size ? (long)kx.stx_size : st.st_size;
		end &= ~7L;
		if (end < 8 || end > MAPLEN)
			continue;
		off = end - TAIL + 8 * (rnd(&s) % (TAIL / 8));
		if (off < 0)
			off = 0;
		if (off + len > end)
			len = end - off;
		if (pread(bfd, back, len, off) != len)
			die("mreader pread");
		n_mreads++;
		for (long i = 0; i < len / 8; i++)
			if (m[off / 8 + i] != back[i]) {
				note("mmap", off + 8 * i, m[off / 8 + i], back[i]);
				n_mstale++;
				break;
			}
	}
	munmap((void *)m, MAPLEN);
	close(fd);
	close(bfd);
	return NULL;
}

int main(int argc, char **argv)
{
	int secs = 10, nr = 4, nm = 0, c, n = 0, fd;
	pthread_t t[64];
	static uint64_t init[2 * HALF / 8];

	while ((c = getopt(argc, argv, "t:r:m:l:s:a")) != -1) {
		switch (c) {
		case 't': secs = atoi(optarg); break;
		case 'r': nr = atoi(optarg); break;
		case 'm': nm = atoi(optarg); break;
		case 'l': local = optarg; break;
		case 's': pause_us = atoi(optarg); break;
		case 'a': append_mode = 1; break;
		default: goto usage;
		}
	}
	if (optind != argc - 2 || nr + nm > 60)
		goto usage;
	mpath = argv[optind];
	bpath = argv[optind + 1];

	for (long i = 0; i < HALF / 8; i++)
		init[i] = returned[i] = 1;
	fd = open(mpath, O_WRONLY | O_CREAT | O_TRUNC, 0644);
	if (fd < 0 || pwrite(fd, init, append_mode ? PG : 2 * HALF, 0) < 0)
		die(mpath);
	close(fd);

	/* The readers' handle is opened before the other client writes. */
	fd = xopen(mpath, O_RDONLY);
	pthread_create(&t[n++], NULL, other, NULL);
	if (strcmp(local, "none") || append_mode)
		pthread_create(&t[n++], NULL, local_thread, NULL);
	for (long i = 0; i < nr; i++)
		pthread_create(&t[n++], NULL, reader, (void *)(intptr_t)((fd << 8) | (i + 1)));
	for (long i = 0; i < nm; i++)
		pthread_create(&t[n++], NULL, mreader, (void *)(i + 1));
	sleep(secs);
	stop = 1;
	for (int i = 0; i < n; i++)
		pthread_join(t[i], NULL);

	printf("other %s %ld, local %s %ld, preads %ld (stale %ld), mmap reads %ld (stale %ld)\n",
	       append_mode ? "appends" : "writes", n_other, append_mode ? "appends" : local, n_local,
	       n_reads, n_stale, n_mreads, n_mstale);
	return n_stale || n_mstale;
usage:
	fprintf(stderr, "usage: %s [-t secs] [-r readers] [-m mmap_readers] [-l none|write|extend|dwrite|dread] [-s usecs] [-a] MOUNT_FILE BACKING_FILE\n",
		argv[0]);
	return 2;
}
