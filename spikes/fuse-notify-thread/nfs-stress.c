// Stress of one NFS export seen by two clients, each with its own cache: does a read() return bytes
// older than a write the reader's promise covers? One writer on client A stamps the 8-byte words of a
// random range with its write's number and records the number per word once the promise covers the
// write; readers snapshot the recorded numbers of a range, read it, and count a read stale when a
// word is older than its snapshot.
//
//   open    the writer opens, writes and closes, then records; a reader on client B snapshots, then
//           opens, reads and closes (close-to-open)
//   lock    the writer writes and records under an exclusive lock of the whole file, held handles; a
//           reader on B snapshots and reads under a shared one
//   slot    the same with locks of the range only, 512-byte slots
//   held    the writer as in open; a reader on B keeps its handle and takes no lock: NFS promises nothing
//
// Noise on client B, as in #185: threads that read the file through handles they keep, a mapped reader
// and threads that open and close it, none of them checked.
//
// usage: nfs-stress <open|lock|slot|held> <file on A> <file on B> <seconds> <pages> <readers> <noise>
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

#define SLOT 512
enum { OPEN, LOCK, SLOTS, HELD } mode;
static const char *names[] = {"open", "lock", "slot", "held"}, *file_a, *file_b;
static long fsize;
static _Atomic uint64_t *recorded;
static atomic_int stop, printed;
static atomic_long n_writes, n_reads, n_stale, n_new, n_noise;

static uint64_t rnd(uint64_t *s) { *s ^= *s << 13; *s ^= *s >> 7; *s ^= *s << 17; return *s; }
static void die(const char *what) { perror(what); exit(2); }

static int must_open(const char *path, int flags) {
    int fd = open(path, flags);
    if (fd < 0) die(path);
    return fd;
}

static void range(uint64_t *s, long *off, long *len) {
    long slots = fsize / SLOT, n = mode == SLOTS ? 1 : 1 + rnd(s) % 24;
    long at = rnd(s) % slots;
    if (at + n > slots) n = slots - at;
    *off = at * SLOT; *len = n * SLOT;
}

static void lock(int fd, short type, long off, long len) {
    if (mode != LOCK && mode != SLOTS) return;
    struct flock l = {.l_type = type, .l_whence = SEEK_SET};
    if (mode == SLOTS) { l.l_start = off; l.l_len = len; }
    while (fcntl(fd, F_OFD_SETLKW, &l) < 0) if (errno != EINTR) die("lock");
}

static void *writer(void *u) {
    (void)u;
    int keeps = mode == LOCK || mode == SLOTS, fd = keeps ? must_open(file_a, O_RDWR) : -1;
    uint64_t s = 88172645463325252ULL, *buf = malloc(fsize);
    for (uint64_t seq = 2; !stop; seq++) {
        long off, len; range(&s, &off, &len);
        for (long i = 0; i < len / 8; i++) buf[i] = seq;
        if (!keeps) fd = must_open(file_a, O_WRONLY);
        lock(fd, F_WRLCK, off, len);
        if (pwrite(fd, buf, len, off) != len) die("pwrite");
        if (!keeps && close(fd)) die("close");
        for (long i = 0; i < len / 8; i++) atomic_store(&recorded[off / 8 + i], seq);
        lock(fd, F_UNLCK, off, len);
        n_writes++;
    }
    return NULL;
}

static void *reader(void *u) {
    uint64_t s = (uintptr_t)u * 2654435761ULL + 1, last_seen = 1;
    uint64_t *want = malloc(fsize), *got = malloc(fsize);
    int fd = mode == OPEN ? -1 : must_open(file_b, O_RDONLY);
    while (!stop) {
        long off, len; range(&s, &off, &len);
        lock(fd, F_RDLCK, off, len);
        for (long i = 0; i < len / 8; i++) want[i] = atomic_load(&recorded[off / 8 + i]);
        if (mode == OPEN) fd = must_open(file_b, O_RDONLY);
        if (pread(fd, got, len, off) != len) die("pread");
        lock(fd, F_UNLCK, off, len);
        if (mode == OPEN) close(fd);
        n_reads++;
        uint64_t newest = 0;
        for (long i = 0; i < len / 8; i++) if (got[i] > newest) newest = got[i];
        if (newest > last_seen) { last_seen = newest; n_new++; }
        for (long i = 0; i < len / 8; i++) {
            if (got[i] >= want[i]) continue;
            n_stale++;
            if (atomic_fetch_add(&printed, 1) < 3)
                printf("  [STALE] off=%ld len=%ld: word at %ld got=%llu want>=%llu\n", off, len, off + 8 * i,
                       (unsigned long long)got[i], (unsigned long long)want[i]);
            break;
        }
    }
    return NULL;
}

static void *noise_reader(void *u) {
    uint64_t s = (uintptr_t)u * 40503ULL + 7;
    char *buf = malloc(fsize);
    int fd = must_open(file_b, O_RDONLY);
    while (!stop) {
        long off, len; range(&s, &off, &len);
        if (pread(fd, buf, len, off) != len) die("noise pread");
        n_noise++;
    }
    return NULL;
}

static void *noise_mapped(void *u) {
    uint64_t s = (uintptr_t)u * 40503ULL + 11;
    volatile const char *m = mmap(NULL, fsize, PROT_READ, MAP_SHARED, must_open(file_b, O_RDONLY), 0);
    if (m == MAP_FAILED) die("mmap");
    while (!stop) { (void)m[rnd(&s) % fsize]; n_noise++; usleep(50); }
    return NULL;
}

static void *noise_opener(void *u) {
    (void)u;
    while (!stop) { close(must_open(file_b, O_RDONLY)); n_noise++; }
    return NULL;
}

int main(int argc, char **argv) {
    if (argc != 8) { fprintf(stderr, "usage\n"); return 2; }
    for (mode = OPEN; mode <= HELD && strcmp(argv[1], names[mode]); mode++) ;
    if (mode > HELD) return 2;
    file_a = argv[2]; file_b = argv[3];
    int secs = atoi(argv[4]), nr = atoi(argv[6]), nn = atoi(argv[7]);
    fsize = atol(argv[5]) * 4096;
    recorded = calloc(fsize / 8, sizeof *recorded);
    uint64_t *one = calloc(fsize / 8, 8);
    for (long i = 0; i < fsize / 8; i++) one[i] = recorded[i] = 1;
    int fd = open(file_a, O_WRONLY | O_CREAT | O_TRUNC, 0644);
    if (fd < 0 || pwrite(fd, one, fsize, 0) != fsize || close(fd)) die(file_a);
    pthread_t t[256]; int n = 0;
    pthread_create(&t[n++], NULL, writer, NULL);
    for (long i = 0; i < nr; i++) pthread_create(&t[n++], NULL, reader, (void *)(i + 1));
    for (long i = 0; i < nn; i++) {
        pthread_create(&t[n++], NULL, noise_reader, (void *)(i + 1));
        pthread_create(&t[n++], NULL, noise_opener, NULL);
        pthread_create(&t[n++], NULL, noise_mapped, (void *)(i + 1));
    }
    sleep(secs);
    stop = 1;
    for (int i = 0; i < n; i++) pthread_join(t[i], NULL);
    printf("  %s: writes=%ld reads=%ld stale=%ld reads_that_saw_a_newer_write=%ld noise=%ld\n", names[mode], n_writes,
           n_reads, n_stale, n_new, n_noise);
    return 0;
}
