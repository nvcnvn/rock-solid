#!/usr/bin/env python3
# usage: edits.py w1|w1t|w2|w2t <tree>: applies the study's change to fs/fuse in <tree> (mainline or 6.12, after #185's patch).
import sys
which, tree = sys.argv[1:]
if which in ('w1', 'w1t'):
    p = tree + '/fs/fuse/inode.c'
    old = '''	if ((attr_version != 0 && fi->attr_version > attr_version) ||
	    test_bit(FUSE_I_SIZE_UNSTABLE, &fi->state)) {
		spin_unlock(&fi->lock);
		return;
	}
'''
    new = '''	if ((attr_version != 0 && fi->attr_version > attr_version) ||
	    test_bit(FUSE_I_SIZE_UNSTABLE, &fi->state)) {
		/*
		 * The reply may predate a local change, so its values are not
		 * applied.  A size or mtime that differs from ours still shows
		 * the file changed on the server: drop the page cache as an
		 * applied reply would, or the read that fetched it serves
		 * the old data.
		 */
		bool inval = !cache_mask && S_ISREG(inode->i_mode) &&
			     fc->auto_inval_data &&
			     (attr->size != inode->i_size ||
			      attr->mtime != inode_get_mtime_sec(inode) ||
			      attr->mtimensec != inode_get_mtime_nsec(inode));

		spin_unlock(&fi->lock);
		if (inval)
			invalidate_inode_pages2(inode->i_mapping);
		return;
	}
'''
elif which == 'w2t':
    p = tree + '/fs/fuse/file.c'
    old = '''	 * after a direct write.
	 */
	if (dropped)
'''
    new = '''	 * after a direct write.  An append took its offset from i_size, which
	 * the server no longer vouches for once the attributes expired: the
	 * server may have stored it at its own end, elsewhere in the file.
	 */
	if (dropped || ((iocb->ki_flags & IOCB_APPEND) &&
			time_before64(get_fuse_inode(inode)->i_time,
				      get_jiffies_64())))
'''
else:
    p = tree + '/fs/fuse/file.c'
    old = '''	 * after a direct write.
	 */
	if (dropped)
'''
    new = '''	 * after a direct write.  An append took its offset from our i_size,
	 * which may be older than the server's: the server stores it at its
	 * own end, so the cache would hold it where the file may not.
	 */
	if (dropped || (iocb->ki_flags & IOCB_APPEND))
'''
if which == 'w1t':
    old = old
    new = new.replace('''		 * the file changed on the server: drop the page cache as an
		 * applied reply would, or the read that fetched it serves
		 * the old data.
		 */
		bool inval = !cache_mask && S_ISREG(inode->i_mode) &&
			     fc->auto_inval_data &&''', '''		 * the file changed on the server.  A server that gives no
		 * attribute timeout asks for each read to revalidate: drop
		 * the page cache as an applied reply would, or the read that
		 * fetched it serves the old data.
		 */
		bool inval = !cache_mask && S_ISREG(inode->i_mode) &&
			     fc->auto_inval_data && !attr_valid &&''')
    assert '!attr_valid' in new
s = open(p).read()
assert s.count(old) == 1, (which, p)
open(p, 'w').write(s.replace(old, new))
