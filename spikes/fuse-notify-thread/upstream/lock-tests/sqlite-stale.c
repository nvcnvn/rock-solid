// SPDX-License-Identifier: GPL-2.0
/*
 * sqlite-stale: does SQLite keep its promises on this filesystem?
 *
 * One writer process commits transactions that each set every row of a table to the
 * transaction's number, and records the number in shared memory once COMMIT has returned.
 * Reader processes note that number, then read the table in one transaction: every row must
 * hold the same number, and one no older than the number noted. Opener processes open and
 * close the database file and its -wal file without reading them. SQLite errors other than
 * BUSY count as failures. PRAGMA integrity_check runs at the end.
 *
 * Usage: sqlite-stale [-t secs] [-r readers] [-o openers] [-i ms] -j wal|delete DBFILE
 * -i is how long an opener waits between opens (0).
 * Exits 1 on any stale, torn or failed read, failed write or failed integrity check, else 0.
 */
#define _GNU_SOURCE
#include <fcntl.h>
#include <signal.h>
#include <sqlite3.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/wait.h>
#include <unistd.h>

#define ROWS 40

struct shared {
	atomic_int stop, printed;
	atomic_long committed, reads, stale, torn, rerr, werr, opens;
};

static struct shared *sh;
static const char *path, *mode = "wal";
static int open_us;

static void say(const char *what, const char *detail)
{
	if (atomic_fetch_add(&sh->printed, 1) < 6)
		fprintf(stderr, "  %s: %s\n", what, detail);
}

static sqlite3 *db_open(void)
{
	sqlite3 *db;
	char sql[64];

	if (sqlite3_open(path, &db) != SQLITE_OK) {
		fprintf(stderr, "open: %s\n", sqlite3_errmsg(db));
		_exit(2);
	}
	sqlite3_busy_timeout(db, 10000);
	snprintf(sql, sizeof(sql), "PRAGMA journal_mode=%s", mode);
	sqlite3_exec(db, sql, NULL, NULL, NULL);
	sqlite3_exec(db, "PRAGMA synchronous=OFF", NULL, NULL, NULL);
	return db;
}

static int busy(int rc)
{
	return (rc & 0xff) == SQLITE_BUSY || (rc & 0xff) == SQLITE_LOCKED;
}

static void writer(void)
{
	sqlite3 *db = db_open();
	char sql[128];

	for (long n = sh->committed + 1; !sh->stop;) {
		snprintf(sql, sizeof(sql), "BEGIN IMMEDIATE; UPDATE t SET n=%ld; COMMIT", n);
		int rc = sqlite3_exec(db, sql, NULL, NULL, NULL);
		if (rc == SQLITE_OK) {
			sh->committed = n++;
			continue;
		}
		if (!busy(rc)) {
			sh->werr++;
			say("write error", sqlite3_errmsg(db));
			usleep(1000);
		}
		if (!sqlite3_get_autocommit(db))
			sqlite3_exec(db, "ROLLBACK", NULL, NULL, NULL);
	}
	sqlite3_close(db);
}

static void reader(void)
{
	sqlite3 *db = db_open();
	sqlite3_stmt *st = NULL;
	char msg[128];

	while (!sh->stop) {
		long want = sh->committed;
		int rc = st ? SQLITE_OK : sqlite3_prepare_v2(db, "SELECT min(n), max(n), count(*) FROM t", -1, &st, NULL);

		if (rc == SQLITE_OK)
			rc = sqlite3_step(st);
		if (rc == SQLITE_ROW) {
			long lo = sqlite3_column_int64(st, 0), hi = sqlite3_column_int64(st, 1);
			long rows = sqlite3_column_int64(st, 2);

			sh->reads++;
			snprintf(msg, sizeof(msg), "rows %ld, n from %ld to %ld, %ld had committed", rows, lo, hi, want);
			if (lo != hi || rows != ROWS) {
				sh->torn++;
				say("torn read", msg);
			} else if (lo < want) {
				sh->stale++;
				say("stale read", msg);
			}
		} else if (!busy(rc)) {
			sh->rerr++;
			say("read error", sqlite3_errmsg(db));
			usleep(1000);
		}
		if (st)
			sqlite3_reset(st);
	}
	sqlite3_finalize(st);
	sqlite3_close(db);
}

static void opener(void)
{
	char wal[4096];

	snprintf(wal, sizeof(wal), "%s-wal", path);
	while (!sh->stop) {
		int fd = open(path, O_RDONLY);

		if (fd >= 0)
			close(fd);
		fd = open(wal, O_RDONLY);
		if (fd >= 0)
			close(fd);
		sh->opens++;
		if (open_us)
			usleep(open_us);
	}
}

static void spawn(void (*f)(void))
{
	pid_t p = fork();

	if (p < 0) {
		perror("fork");
		exit(2);
	}
	if (p == 0) {
		f();
		_exit(0);
	}
}

static int first_col(void *out, int n, char **v, char **names)
{
	(void)n;
	(void)names;
	if (!*(char *)out)
		snprintf(out, 200, "%s", v[0] ? v[0] : "NULL");
	return 0;
}

int main(int argc, char **argv)
{
	int secs = 20, nr = 3, no = 1, c, status, bad = 0;
	char check[200] = "", real[200] = "";
	sqlite3 *db;

	while ((c = getopt(argc, argv, "t:r:o:j:i:")) != -1) {
		switch (c) {
		case 't': secs = atoi(optarg); break;
		case 'r': nr = atoi(optarg); break;
		case 'o': no = atoi(optarg); break;
		case 'j': mode = optarg; break;
		case 'i': open_us = atoi(optarg) * 1000; break;
		default: return 2;
		}
	}
	if (optind != argc - 1 || (strcmp(mode, "wal") && strcmp(mode, "delete")))
		return 2;
	path = argv[optind];
	sh = mmap(NULL, sizeof(*sh), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_ANONYMOUS, -1, 0);
	if (sh == MAP_FAILED)
		return 2;

	db = db_open();
	sqlite3_exec(db, "PRAGMA journal_mode", first_col, real, NULL);
	if (strcmp(real, mode)) {
		fprintf(stderr, "journal_mode is %s, not %s\n", real, mode);
		return 2;
	}
	if (sqlite3_exec(db, "CREATE TABLE t(id INTEGER PRIMARY KEY, n INTEGER, pad TEXT)", NULL, NULL, NULL) ||
	    sqlite3_exec(db, "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<40) "
			 "INSERT INTO t SELECT i, 0, hex(zeroblob(150)) FROM c", NULL, NULL, NULL)) {
		fprintf(stderr, "setup: %s\n", sqlite3_errmsg(db));
		return 2;
	}
	sqlite3_close(db);

	spawn(writer);
	for (int i = 0; i < nr; i++)
		spawn(reader);
	for (int i = 0; i < no; i++)
		spawn(opener);
	sleep(secs);
	sh->stop = 1;
	while (wait(&status) > 0)
		if (!WIFEXITED(status) || WEXITSTATUS(status))
			bad++;

	db = db_open();
	if (sqlite3_exec(db, "PRAGMA integrity_check", first_col, check, NULL) != SQLITE_OK)
		snprintf(check, sizeof(check), "%s", sqlite3_errmsg(db));
	sqlite3_close(db);
	printf("journal=%s commits %ld, reads %ld (stale %ld, torn %ld, errors %ld), write errors %ld, opens %ld, "
	       "dead processes %d, integrity: %.60s\n", mode, (long)sh->committed, (long)sh->reads, (long)sh->stale,
	       (long)sh->torn, (long)sh->rerr, (long)sh->werr, (long)sh->opens, bad, check);
	return sh->stale || sh->torn || sh->rerr || sh->werr || bad || strcmp(check, "ok");
}
