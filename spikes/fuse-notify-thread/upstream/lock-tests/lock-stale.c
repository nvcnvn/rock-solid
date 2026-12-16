// SPDX-License-Identifier: GPL-2.0
/*
 * lock-stale: does a read made under a lock see the last write made under it?
 *
 * The file is split into 512-byte slots. Writers stamp a slot, and readers read one, each
 * under an fcntl() lock (F_OFD_SETLKW) that covers the slot: exclusive to write, shared to
 * read. A slot's last stamp is recorded while its exclusive lock is held, so a reader
 * holding the shared lock must find exactly that stamp in the file. Openers open and close
 * the file without reading it.
 *
 * Usage: lock-stale [-t secs] [-p pages] [-r readers] [-w writers] [-o openers] [-i ms] [-n]
 *                   -l slot|page|file FILE
 * -l says what each lock covers, -i how long an opener waits between opens (0), and -n turns
 * the readers' readahead off. Exits 1 if any read was stale, 0 if none.
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define SLOT 512
#define PAGE 4096

static const char *path;
static long pages = 4, grain = SLOT;
static int no_readahead, open_us;
static _Atomic uint64_t *last;
static _Atomic uint64_t seq = 1;
static atomic_int stop, printed;
static atomic_long n_writes, n_reads, n_stale, n_opens;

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

static void lock(int fd, short type, long off)
{
	struct flock l = { .l_type = type, .l_whence = SEEK_SET };

	if (grain) {
		l.l_start = off / grain * grain;
		l.l_len = grain;
	}
	while (fcntl(fd, F_OFD_SETLKW, &l) < 0)
		if (errno != EINTR)
			die("fcntl");
}

static void *writer(void *arg)
{
	uint64_t s = (uintptr_t)arg * 2654435761ULL + 1, buf[SLOT / 8];
	int fd = open(path, O_RDWR);

	if (fd < 0)
		die("writer open");
	while (!stop) {
		long slot = rnd(&s) % (pages * PAGE / SLOT), off = slot * SLOT;

		lock(fd, F_WRLCK, off);
		uint64_t n = atomic_fetch_add(&seq, 1) + 1;
		for (int i = 0; i < SLOT / 8; i++)
			buf[i] = n;
		if (pwrite(fd, buf, SLOT, off) != SLOT)
			die("pwrite");
		atomic_store(&last[slot], n);
		lock(fd, F_UNLCK, off);
		n_writes++;
	}
	close(fd);
	return NULL;
}

static void *reader(void *arg)
{
	uint64_t s = (uintptr_t)arg * 40503ULL + 7, buf[SLOT / 8];
	int fd = open(path, O_RDONLY);

	if (fd < 0)
		die("reader open");
	if (no_readahead)
		posix_fadvise(fd, 0, 0, POSIX_FADV_RANDOM);
	while (!stop) {
		long slot = rnd(&s) % (pages * PAGE / SLOT), off = slot * SLOT;

		lock(fd, F_RDLCK, off);
		uint64_t want = atomic_load(&last[slot]);
		if (pread(fd, buf, SLOT, off) != SLOT)
			die("pread");
		lock(fd, F_UNLCK, off);
		n_reads++;
		for (int i = 0; i < SLOT / 8; i++) {
			if (buf[i] == want)
				continue;
			n_stale++;
			if (atomic_fetch_add(&printed, 1) < 3)
				printf("stale: slot %ld has write %llu, the last under its lock was %llu\n", slot,
				       (unsigned long long)buf[i], (unsigned long long)want);
			break;
		}
	}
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
		if (open_us)
			usleep(open_us);
	}
	return NULL;
}

int main(int argc, char **argv)
{
	int secs = 20, nr = 3, nw = 1, no = 2, c, n = 0, fd;
	const char *how = "slot";
	pthread_t t[64];
	uint64_t *init;

	while ((c = getopt(argc, argv, "t:p:r:w:o:l:i:n")) != -1) {
		switch (c) {
		case 't': secs = atoi(optarg); break;
		case 'p': pages = atol(optarg); break;
		case 'r': nr = atoi(optarg); break;
		case 'w': nw = atoi(optarg); break;
		case 'o': no = atoi(optarg); break;
		case 'l': how = optarg; break;
		case 'i': open_us = atoi(optarg) * 1000; break;
		case 'n': no_readahead = 1; break;
		default: return 2;
		}
	}
	if (!strcmp(how, "slot"))
		grain = SLOT;
	else if (!strcmp(how, "page"))
		grain = PAGE;
	else if (!strcmp(how, "file"))
		grain = 0;
	else
		return 2;
	if (optind != argc - 1 || pages < 1 || nr < 0 || nw < 0 || no < 0 || nr + nw + no > 64)
		return 2;
	path = argv[optind];
	last = calloc(pages * PAGE / SLOT, sizeof(*last));
	init = malloc(pages * PAGE);
	if (!last || !init)
		return 2;
	for (long i = 0; i < pages * PAGE / 8; i++)
		init[i] = 1;
	for (long i = 0; i < pages * PAGE / SLOT; i++)
		last[i] = 1;
	fd = open(path, O_WRONLY | O_CREAT | O_TRUNC, 0644);
	if (fd < 0 || pwrite(fd, init, pages * PAGE, 0) != pages * PAGE)
		die(path);
	close(fd);

	for (long i = 0; i < nw; i++)
		pthread_create(&t[n++], NULL, writer, (void *)(i + 1));
	for (long i = 0; i < nr; i++)
		pthread_create(&t[n++], NULL, reader, (void *)(i + 1));
	for (long i = 0; i < no; i++)
		pthread_create(&t[n++], NULL, opener, NULL);
	sleep(secs);
	stop = 1;
	for (int i = 0; i < n; i++)
		pthread_join(t[i], NULL);
	printf("lock=%s writes %ld, reads %ld (stale %ld), opens %ld\n", how, n_writes, n_reads, n_stale, n_opens);
	return n_stale != 0;
}
