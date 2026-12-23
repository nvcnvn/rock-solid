V=$1; D=/home/user/lab/$V/$2/syncfs; B=/usr/lib/postgresql/16/bin; R=/tmp/rspgr$V; rm -rf $R; mkdir $R; chown postgres $R
sed -i "s#^unix_socket_directories.*#unix_socket_directories='$R'#" $D/postgresql.conf
pg() { setpriv --reuid=postgres --regid=postgres --init-groups env HOME=$R "$@"; }
for i in $(seq 150); do rm -f $D/postmaster.pid $R/.s.*; pg timeout -s KILL 8 $B/postgres -D $D >$R/log.$i 2>&1 & w=$!
 for k in $(seq 70); do sleep .1; kill -0 $w 2>/dev/null || break; grep -q "ready to accept" $R/log.$i && break; done
 if grep -q "ready to accept" $R/log.$i; then echo "$V start $i: ready"; break; fi; echo "$V start $i: $(grep -hE 'PANIC|FATAL' $R/log.$i | head -1 | cut -c30-150)"; wait $w; sleep 2.2; done; pkill -9 -f "postgres -D $D"
