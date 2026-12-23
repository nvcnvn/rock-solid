// Stress for the fill window, no daemon delays: one writer thread stamps each 8-byte word it writes
// with its write's sequence number and, once write() returns, records that number per word; readers
// (pread, or a shared mapping) snapshot the recorded numbers of a range, read it, and count a read
// stale when a word is older than its snapshot. Openers open and close the file in a loop, which the
// daemon answers without keep_cache, so pages drop at random moments. Lockers lock and unlock a byte
// past the file 1 ms apart, at which NFS drops the file's pages.
//
// usage: stress <file> <seconds> <pages> <readers> <mmap_readers> <openers> <open_gap_us> <max_write> <max_read> [lockers]
#define _GNU_SOURCE
#include <fcntl.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <time.h>
#include <unistd.h>

static const char *path;
static long fsize, max_write, max_read, open_gap;
static _Atomic uint64_t *returned;
static atomic_int stop;
static atomic_long n_reads, n_stale, n_mreads, n_mstale, n_writes, n_opens, n_locks, n_partial_last;
#define RING (1 << 22)
static long ring_off[RING], ring_len[RING];
static atomic_int printed;

static uint64_t rnd(uint64_t *s) { *s ^= *s << 13; *s ^= *s >> 7; *s ^= *s << 17; return *s; }

static void range(uint64_t *s, long max, long *off, long *len) {
    *len = 8 * (1 + rnd(s) % (max / 8));
    *off = 8 * (rnd(s) % (fsize / 8));
    if (*off + *len > fsize) *len = fsize - *off;
}

// Whether the word at w lies on the last page of write seq, a page that write did not cover whole.
static int on_partial_last(uint64_t seq, long w) {
    long o = ring_off[seq % RING], l = ring_len[seq % RING], last = (o + l - 1) / 4096;
    return w / 4096 == last && !(o <= last * 4096 && o + l >= (last + 1) * 4096);
}

static int check(const uint64_t *got, long off, long len, const uint64_t *want, const char *how) {
    for (long i = 0; i < len / 8; i++)
        if (got[i] < want[i]) {
            if (on_partial_last(want[i], off + 8 * i)) n_partial_last++;
            if (atomic_fetch_add(&printed, 1) < 10)
                printf("  [STALE] %s read off=%ld len=%ld: word at %ld (page %ld +%ld) got=%llu want>=%llu\n", how, off, len,
                       off + 8 * i, (off + 8 * i) / 4096, (off + 8 * i) % 4096, (unsigned long long)got[i], (unsigned long long)want[i]);
            return 1;
        }
    return 0;
}

static void *writer(void *u) {
    (void)u;
    int fd = open(path, O_WRONLY);
    uint64_t s = 88172645463325252ULL, seq = 1;
    uint64_t *buf = malloc(max_write);
    while (!stop) {
        long off, len; range(&s, max_write, &off, &len);
        seq++;
        ring_off[seq % RING] = off; ring_len[seq % RING] = len;
        for (long i = 0; i < len / 8; i++) buf[i] = seq;
        if (pwrite(fd, buf, len, off) != len) { perror("pwrite"); exit(1); }
        for (long i = 0; i < len / 8; i++) atomic_store(&returned[off / 8 + i], seq);
        n_writes++;
    }
    close(fd);
    return NULL;
}

static void *reader(void *u) {
    uint64_t s = (uintptr_t)u * 2654435761ULL + 1;
    int fd = open(path, O_RDONLY);
    uint64_t *want = malloc(max_read), *got = malloc(max_read);
    while (!stop) {
        long off, len; range(&s, max_read, &off, &len);
        for (long i = 0; i < len / 8; i++) want[i] = atomic_load(&returned[off / 8 + i]);
        if (pread(fd, got, len, off) != len) { perror("pread"); exit(1); }
        n_reads++;
        if (check(got, off, len, want, "pread")) n_stale++;
    }
    close(fd);
    return NULL;
}

static void *mreader(void *u) {
    uint64_t s = (uintptr_t)u * 40503ULL + 7;
    int fd = open(path, O_RDONLY);
    const uint64_t *m = mmap(NULL, fsize, PROT_READ, MAP_SHARED, fd, 0);
    if (m == MAP_FAILED) { perror("mmap"); exit(1); }
    uint64_t *want = malloc(max_read), *got = malloc(max_read);
    while (!stop) {
        long off, len; range(&s, max_read, &off, &len);
        for (long i = 0; i < len / 8; i++) want[i] = atomic_load(&returned[off / 8 + i]);
        for (long i = 0; i < len / 8; i++) got[i] = ((volatile const uint64_t *)m)[off / 8 + i];
        n_mreads++;
        if (check(got, off, len, want, "mmap")) n_mstale++;
    }
    munmap((void *)m, fsize);
    close(fd);
    return NULL;
}

static void *opener(void *u) {
    (void)u;
    while (!stop) {
        int fd = open(path, O_RDONLY);
        if (fd >= 0) close(fd);
        n_opens++;
        if (open_gap) usleep(open_gap);
    }
    return NULL;
}

static void *locker(void *u) {
    (void)u;
    int fd = open(path, O_RDONLY);
    while (!stop) {
        struct flock l = {.l_type = F_RDLCK, .l_whence = SEEK_SET, .l_start = 1L << 40, .l_len = 1};
        if (fcntl(fd, F_OFD_SETLKW, &l)) { perror("lock"); exit(1); }
        l.l_type = F_UNLCK;
        if (fcntl(fd, F_OFD_SETLKW, &l)) { perror("unlock"); exit(1); }
        n_locks++;
        usleep(1000);
    }
    close(fd);
    return NULL;
}

int main(int argc, char **argv) {
    if (argc < 10) { fprintf(stderr, "usage\n"); return 2; }
    path = argv[1];
    int secs = atoi(argv[2]);
    fsize = atol(argv[3]) * 4096;
    int nr = atoi(argv[4]), nm = atoi(argv[5]), no = atoi(argv[6]);
    open_gap = atol(argv[7]); max_write = atol(argv[8]); max_read = atol(argv[9]);
    returned = calloc(fsize / 8, sizeof *returned);
    int fd = open(path, O_WRONLY);
    uint64_t *one = calloc(fsize / 8, 8);
    for (long i = 0; i < fsize / 8; i++) one[i] = 1, returned[i] = 1;
    if (pwrite(fd, one, fsize, 0) != fsize) { perror("init"); return 1; }
    close(fd);
    pthread_t t[256]; int n = 0;
    pthread_create(&t[n++], NULL, writer, NULL);
    for (long i = 0; i < nr; i++) pthread_create(&t[n++], NULL, reader, (void *)(i + 1));
    for (long i = 0; i < nm; i++) pthread_create(&t[n++], NULL, mreader, (void *)(i + 1));
    for (long i = 0; i < no; i++) pthread_create(&t[n++], NULL, opener, NULL);
    for (int i = 0; i < (argc > 10 ? atoi(argv[10]) : 0); i++) pthread_create(&t[n++], NULL, locker, NULL);
    sleep(secs);
    stop = 1;
    for (int i = 0; i < n; i++) pthread_join(t[i], NULL);
    printf("  writes=%ld reads=%ld stale=%ld mmap_reads=%ld mmap_stale=%ld opens=%ld stale_on_partial_last_page=%ld\n",
           n_writes, n_reads, n_stale, n_mreads, n_mstale, n_opens, n_partial_last);
    if (argc > 10) fprintf(stderr, "  locks=%ld\n", n_locks);
    return 0;
}
