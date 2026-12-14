// Spike: can a notification thread of the daemon's own close the fill window of issue #185?
// One file (ino 2) over a backing file. The daemon follows the Tier 1 #151 rule: it marks the file at
// an open answered without keep_cache, counts pages READs asked for since the file's previous
// write-through WRITE (with the reader's pid), and a WRITE over pages another thread read "fires".
// What a firing WRITE does is the rule under test (ctl "rule", any of these words):
//   mtime        show a new mtime at the next attribute answer (the current design)
//   notify       the notification thread drops the fired pages (FUSE_NOTIFY_INVAL_INODE), leaving out
//                the WRITE's last page when the WRITE does not cover it whole (it may be locked until
//                the reply); the reply waits for the drop
//   after        with notify: drop that left-out last page after the reply, not waited for, from a
//                second thread
//   notify_write the same over the WRITE's whole range
//   notify_file  the same over the whole file (offset 0, length 0)
// A firing WRITE waits for its drop at most WAIT_MS, then replies anyway and records a deadlock.
//
// usage: notifyfs <mnt> <backing> <ctl_fifo> <ack_fifo> <log>
#define FUSE_USE_VERSION 312
#include <fuse_lowlevel.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define FILE_INO 2
#define NP 16384
#define PG 4096
#define WAIT_MS 2000
#define NS 200000
static const char *FNAME = "f";

static int backing_fd;
static const char *ctl_path, *ack_path;
static FILE *logf;
static struct fuse_session *se;

static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static int quiet, keep_cache = 1, rule_after, rule_mtime, rule_notify, rule_write, rule_file, reads_wait_write;
static double attr_ttl = 0;
static int marked;
static uint64_t mtime_ns = 1;
static int reader[NP];
static unsigned reader_gen[NP], gen = 1;
static long hold_read_off = -1, hold_read_ms, hold_getattr_ms, notify_delay_ms;
static long write_lo = -1, write_hi = -1;
static pthread_cond_t write_done = PTHREAD_COND_INITIALIZER;
static long n_read, n_write, n_fired, n_getattr, n_deadlock, n_open;

static pthread_mutex_t nmu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t ncv = PTHREAD_COND_INITIALIZER;
static int n_pending, n_done_seq, n_req_seq;
static off_t n_off, n_len;

typedef struct { double v[NS]; atomic_int n; } samples;
static samples s_fired, s_plain, s_inval, s_after;

static pthread_mutex_t amu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t acv = PTHREAD_COND_INITIALIZER;
static unsigned char after_page[NP];
static int after_any;

static void logm(const char *fmt, ...) {
    va_list ap; va_start(ap, fmt);
    vfprintf(logf, fmt, ap); fputc('\n', logf); fflush(logf);
    va_end(ap);
}

static double now_us(void) {
    struct timespec t; clock_gettime(CLOCK_MONOTONIC, &t); return t.tv_sec * 1e6 + t.tv_nsec / 1e3;
}

static void add(samples *s, double v) { int i = atomic_fetch_add(&s->n, 1); if (i < NS) s->v[i] = v; }

static int cmpd(const void *a, const void *b) { double x = *(double *)a, y = *(double *)b; return x < y ? -1 : x > y; }

static void pct(samples *s, char *out, size_t sz) {
    int n = atomic_load(&s->n); if (n > NS) n = NS;
    if (!n) { snprintf(out, sz, "n=0"); return; }
    qsort(s->v, n, sizeof(double), cmpd);
    snprintf(out, sz, "n=%d p50=%.1f p99=%.1f max=%.1f", n, s->v[n / 2], s->v[n * 99 / 100], s->v[n - 1]);
}

static void fill_attr(fuse_ino_t ino, struct stat *st) {
    memset(st, 0, sizeof *st);
    st->st_ino = ino;
    if (ino == FUSE_ROOT_ID) { st->st_mode = S_IFDIR | 0755; st->st_nlink = 2; return; }
    struct stat b; fstat(backing_fd, &b);
    st->st_mode = S_IFREG | 0666; st->st_nlink = 1; st->st_size = b.st_size;
    pthread_mutex_lock(&mu);
    uint64_t m = mtime_ns;
    pthread_mutex_unlock(&mu);
    st->st_mtim.tv_sec = 1700000000 + m / 1000000000; st->st_mtim.tv_nsec = m % 1000000000;
    st->st_ctim = st->st_mtim;
}

static void op_init(void *u, struct fuse_conn_info *c) {
    (void)u;
    c->want &= ~FUSE_CAP_WRITEBACK_CACHE;
    c->want |= FUSE_CAP_AUTO_INVAL_DATA;
    logm("init max_write=%u", c->max_write);
}

static void op_lookup(fuse_req_t req, fuse_ino_t parent, const char *name) {
    if (parent != FUSE_ROOT_ID || strcmp(name, FNAME)) { fuse_reply_err(req, ENOENT); return; }
    struct fuse_entry_param e = {0};
    e.ino = FILE_INO; e.attr_timeout = attr_ttl; e.entry_timeout = 3600;
    fill_attr(FILE_INO, &e.attr);
    fuse_reply_entry(req, &e);
}

static void op_getattr(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    (void)fi;
    pthread_mutex_lock(&mu);
    n_getattr++;
    long hold = hold_getattr_ms; hold_getattr_ms = 0;
    pthread_mutex_unlock(&mu);
    if (hold) { logm("GETATTR held %ld ms", hold); usleep(hold * 1000); }
    struct stat st; fill_attr(ino, &st);
    fuse_reply_attr(req, &st, ino == FILE_INO ? attr_ttl : 3600);
}

static void op_open(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi) {
    if (ino != FILE_INO) { fuse_reply_err(req, EISDIR); return; }
    pthread_mutex_lock(&mu);
    fi->keep_cache = keep_cache;
    if (!keep_cache) marked = 1;
    n_open++;
    pthread_mutex_unlock(&mu);
    fuse_reply_open(req, fi);
}

static int overlaps_write(off_t off, size_t sz) {
    return write_lo >= 0 && off < write_hi && (long)(off + sz) > write_lo;
}

static void op_read(fuse_req_t req, fuse_ino_t ino, size_t sz, off_t off, struct fuse_file_info *fi) {
    (void)ino; (void)fi;
    pid_t pid = fuse_req_ctx(req)->pid;
    pthread_mutex_lock(&mu);
    n_read++;
    long hold = 0;
    if (off == hold_read_off) { hold = hold_read_ms; hold_read_off = -1; }
    if (reads_wait_write && overlaps_write(off, sz)) {
        logm("READ off=%ld waits for the WRITE in hand", (long)off);
        while (overlaps_write(off, sz)) pthread_cond_wait(&write_done, &mu);
    }
    if (marked)
        for (long p = off / PG; p <= (long)(off + sz - 1) / PG && p < NP; p++) {
            if (reader_gen[p] != gen) { reader_gen[p] = gen; reader[p] = pid; }
            else if (reader[p] != pid) reader[p] = -1;
        }
    char *buf = malloc(sz);
    ssize_t n = 0;
    if (!hold) n = pread(backing_fd, buf, sz, off);
    pthread_mutex_unlock(&mu);
    if (hold) {
        logm("READ off=%ld held %ld ms", (long)off, hold);
        usleep(hold * 1000);
        n = pread(backing_fd, buf, sz, off);
    }
    if (n < 0) n = 0;
    fuse_reply_buf(req, buf, n);
    free(buf);
}

// Drops [off, off+len) on the notification thread and waits for it, at most WAIT_MS.
static void notify_and_wait(off_t off, off_t len) {
    pthread_mutex_lock(&nmu);
    int seq = ++n_req_seq;
    n_off = off; n_len = len; n_pending = 1;
    pthread_cond_signal(&ncv);
    struct timespec dl; clock_gettime(CLOCK_REALTIME, &dl);
    dl.tv_sec += WAIT_MS / 1000; dl.tv_nsec += (WAIT_MS % 1000) * 1000000L;
    if (dl.tv_nsec >= 1000000000L) { dl.tv_sec++; dl.tv_nsec -= 1000000000L; }
    int rc = 0;
    while (n_done_seq < seq && rc == 0) rc = pthread_cond_timedwait(&ncv, &nmu, &dl);
    int timed_out = n_done_seq < seq;
    pthread_mutex_unlock(&nmu);
    if (timed_out) {
        pthread_mutex_lock(&mu); n_deadlock++; pthread_mutex_unlock(&mu);
        logm("DEADLOCK: inval off=%ld len=%ld not done after %d ms; replying", (long)off, (long)len, WAIT_MS);
    }
}

static void *notify_thread(void *u) {
    (void)u;
    pthread_mutex_lock(&nmu);
    for (;;) {
        while (!n_pending) pthread_cond_wait(&ncv, &nmu);
        off_t off = n_off, len = n_len; int seq = n_req_seq; n_pending = 0;
        pthread_mutex_unlock(&nmu);
        if (notify_delay_ms) usleep(notify_delay_ms * 1000);
        double t = now_us();
        int r = fuse_lowlevel_notify_inval_inode(se, FILE_INO, off, len);
        double d = now_us() - t;
        add(&s_inval, d);
        if (!quiet) logm("inval off=%ld len=%ld rc=%d us=%.1f", (long)off, (long)len, r, d);
        pthread_mutex_lock(&nmu);
        n_done_seq = seq;
        pthread_cond_broadcast(&ncv);
    }
    return NULL;
}

// A second thread drops left-out last pages after their WRITE's reply. On the first thread a drop
// there waited on the writer's next WRITE, whose own drop queued behind it: a deadlock.
static void *after_thread(void *u) {
    (void)u;
    pthread_mutex_lock(&amu);
    for (;;) {
        while (!after_any) pthread_cond_wait(&acv, &amu);
        after_any = 0;
        for (long p = 0; p < NP; p++) {
            if (!after_page[p]) continue;
            after_page[p] = 0;
            pthread_mutex_unlock(&amu);
            double t = now_us();
            fuse_lowlevel_notify_inval_inode(se, FILE_INO, p * PG, PG);
            add(&s_after, now_us() - t);
            pthread_mutex_lock(&amu);
        }
    }
    return NULL;
}

static void op_write(fuse_req_t req, fuse_ino_t ino, const char *buf, size_t sz, off_t off, struct fuse_file_info *fi) {
    (void)ino;
    double t0 = now_us();
    pid_t pid = fuse_req_ctx(req)->pid;
    long lo = -1, hi = -1;
    pthread_mutex_lock(&mu);
    n_write++;
    if (!fi->writepage) {
        for (long p = off / PG; p <= (long)(off + sz - 1) / PG && p < NP; p++)
            if (reader_gen[p] == gen && reader[p] != pid) { if (lo < 0) lo = p; hi = p; }
        gen++;
    }
    int fire = lo >= 0;
    if (fire) n_fired++;
    if (fire && rule_mtime) mtime_ns++;
    write_lo = off; write_hi = off + sz;
    ssize_t n = pwrite(backing_fd, buf, sz, off);
    int err = errno;
    pthread_mutex_unlock(&mu);
    long after = -1;
    if (fire && (rule_notify || rule_write || rule_file)) {
        off_t ioff, ilen;
        if (rule_file) { ioff = 0; ilen = 0; }
        else if (rule_write) { ioff = off; ilen = sz; }
        else {
            long last = (off + sz - 1) / PG;
            int last_whole = (off <= last * PG) && (long)(off + sz) >= (last + 1) * PG;
            if (hi == last && !last_whole) { hi--; after = last; }
            ioff = lo * PG; ilen = (hi - lo + 1) * PG;
        }
        if (!quiet) logm("WRITE off=%ld len=%zu fires pages %ld..%ld", (long)off, sz, lo, hi);
        if (ilen > 0 || rule_file) notify_and_wait(ioff, ilen);
    } else if (!quiet)
        logm("WRITE off=%ld len=%zu%s", (long)off, sz, fire ? " fires" : "");
    double d = now_us() - t0;
    add(fire ? &s_fired : &s_plain, d);
    pthread_mutex_lock(&mu);
    write_lo = write_hi = -1;
    pthread_cond_broadcast(&write_done);
    pthread_mutex_unlock(&mu);
    if (n < 0) fuse_reply_err(req, err); else fuse_reply_write(req, n);
    if (after >= 0 && rule_after) {
        pthread_mutex_lock(&amu);
        after_page[after] = 1; after_any = 1;
        pthread_cond_signal(&acv);
        pthread_mutex_unlock(&amu);
    }
}

static void op_setattr(fuse_req_t req, fuse_ino_t ino, struct stat *a, int to_set, struct fuse_file_info *fi) {
    (void)fi;
    if ((to_set & FUSE_SET_ATTR_SIZE) && ftruncate(backing_fd, a->st_size)) { fuse_reply_err(req, errno); return; }
    struct stat st; fill_attr(ino, &st);
    fuse_reply_attr(req, &st, attr_ttl);
}

static void op_readdir(fuse_req_t req, fuse_ino_t ino, size_t sz, off_t off, struct fuse_file_info *fi) {
    (void)fi; (void)ino;
    char buf[512]; size_t p = 0; struct stat st = {0};
    const char *names[] = {".", "..", FNAME}; fuse_ino_t inos[] = {1, 1, FILE_INO};
    for (int i = (int)off; i < 3; i++) {
        st.st_ino = inos[i]; st.st_mode = i == 2 ? S_IFREG : S_IFDIR;
        size_t l = fuse_add_direntry(req, buf + p, sizeof buf - p, names[i], &st, i + 1);
        if (p + l > sz || p + l > sizeof buf) break;
        p += l;
    }
    fuse_reply_buf(req, buf, p);
}

static void zero(samples *s) { atomic_store(&s->n, 0); }

static void *ctl_thread(void *u) {
    (void)u;
    for (;;) {
        FILE *in = fopen(ctl_path, "r");
        if (!in) return NULL;
        char line[128];
        while (fgets(line, sizeof line, in)) {
            char reply[1024]; line[strcspn(line, "\n")] = 0;
            pthread_mutex_lock(&mu);
            if (!strcmp(line, "inval")) {
                pthread_mutex_unlock(&mu);
                int r = fuse_lowlevel_notify_inval_inode(se, FILE_INO, 0, 0);
                pthread_mutex_lock(&mu);
                snprintf(reply, sizeof reply, "inval rc=%d", r);
            } else if (!strncmp(line, "rule ", 5)) {
                const char *r = line + 5;
                rule_mtime = !!strstr(r, "mtime"); rule_write = !!strstr(r, "notify_write");
                rule_file = !!strstr(r, "notify_file");
                rule_notify = !rule_write && !rule_file && !!strstr(r, "notify");
                rule_after = !!strstr(r, "after");
                snprintf(reply, sizeof reply, "rule mtime=%d notify=%d write=%d file=%d", rule_mtime, rule_notify, rule_write, rule_file);
            } else if (!strncmp(line, "keep ", 5)) {
                keep_cache = atoi(line + 5); snprintf(reply, sizeof reply, "keep=%d", keep_cache);
            } else if (!strncmp(line, "ttl ", 4)) {
                attr_ttl = atof(line + 4); snprintf(reply, sizeof reply, "ttl=%g", attr_ttl);
            } else if (!strncmp(line, "hold_read ", 10)) {
                sscanf(line + 10, "%ld %ld", &hold_read_off, &hold_read_ms);
                snprintf(reply, sizeof reply, "hold_read off=%ld ms=%ld", hold_read_off, hold_read_ms);
            } else if (!strncmp(line, "hold_getattr ", 13)) {
                hold_getattr_ms = atol(line + 13); snprintf(reply, sizeof reply, "hold_getattr=%ld", hold_getattr_ms);
            } else if (!strncmp(line, "notify_delay ", 13)) {
                notify_delay_ms = atol(line + 13); snprintf(reply, sizeof reply, "notify_delay=%ld", notify_delay_ms);
            } else if (!strncmp(line, "reads_wait_write ", 17)) {
                reads_wait_write = atoi(line + 17); snprintf(reply, sizeof reply, "reads_wait_write=%d", reads_wait_write);
            } else if (!strncmp(line, "quiet ", 6)) {
                quiet = atoi(line + 6); snprintf(reply, sizeof reply, "quiet=%d", quiet);
            } else if (!strcmp(line, "unmark")) {
                marked = 0; gen++; snprintf(reply, sizeof reply, "unmarked");
            } else if (!strcmp(line, "stats")) {
                char a[128], b[128], c[128], e[128];
                pthread_mutex_unlock(&mu);
                pct(&s_fired, a, sizeof a); pct(&s_plain, b, sizeof b); pct(&s_inval, c, sizeof c); pct(&s_after, e, sizeof e);
                struct rusage ru; getrusage(RUSAGE_SELF, &ru);
                pthread_mutex_lock(&mu);
                snprintf(reply, sizeof reply,
                         "read=%ld write=%ld fired=%ld getattr=%ld open=%ld deadlock=%ld cpu_s=%.3f | fired_write_us %s | plain_write_us %s | inval_us %s | after_us %s",
                         n_read, n_write, n_fired, n_getattr, n_open, n_deadlock,
                         ru.ru_utime.tv_sec + ru.ru_stime.tv_sec + (ru.ru_utime.tv_usec + ru.ru_stime.tv_usec) / 1e6, a, b, c, e);
            } else if (!strcmp(line, "zero")) {
                n_read = n_write = n_fired = n_getattr = n_deadlock = n_open = 0;
                zero(&s_fired); zero(&s_plain); zero(&s_inval); zero(&s_after);
                snprintf(reply, sizeof reply, "ok");
            } else snprintf(reply, sizeof reply, "unknown");
            pthread_mutex_unlock(&mu);
            FILE *out = fopen(ack_path, "w"); fprintf(out, "%s\n", reply); fclose(out);
            logm("ctl %s -> %s", line, reply);
        }
        fclose(in);
    }
}

int main(int argc, char **argv) {
    if (argc < 6) { fprintf(stderr, "usage\n"); return 2; }
    const char *mnt = argv[1];
    backing_fd = open(argv[2], O_RDWR | O_CREAT, 0644);
    ctl_path = argv[3]; ack_path = argv[4];
    logf = fopen(argv[5], "a");
    static const struct fuse_lowlevel_ops ops = {
        .init = op_init, .lookup = op_lookup, .getattr = op_getattr, .open = op_open,
        .read = op_read, .write = op_write, .setattr = op_setattr, .readdir = op_readdir,
    };
    char *fargv[] = {argv[0], "-o", "fsname=notifyfs", NULL};
    struct fuse_args args = FUSE_ARGS_INIT(3, fargv);
    se = fuse_session_new(&args, &ops, sizeof ops, NULL);
    if (!se || fuse_session_mount(se, mnt)) { fprintf(stderr, "mount failed\n"); return 1; }
    pthread_t t, nt, at;
    pthread_create(&at, NULL, after_thread, NULL);
    pthread_create(&t, NULL, ctl_thread, NULL);
    pthread_create(&nt, NULL, notify_thread, NULL);
    struct fuse_loop_config *cfg = fuse_loop_cfg_create();
    fuse_loop_cfg_set_max_threads(cfg, 32);
    int r = fuse_session_loop_mt(se, cfg);
    fuse_session_unmount(se);
    return r;
}
