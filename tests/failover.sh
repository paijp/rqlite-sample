#!/bin/bash
# failover.sh: write numbered rows to $CLUSTER while stopping one host after another.
# A write that fails is retried on the next host; the row number is the primary key,
# so a retry of a write that did go through is seen as a duplicate, not a second row.
# At the end every host must hold exactly the rows 1..N.
. "$(dirname "$0")/lib.sh"
set -- $HOSTS; FIRST=$1
api "$FIRST" "$CLUSTER" '/db/execute' '[["CREATE TABLE IF NOT EXISTS failover_test (seq INTEGER PRIMARY KEY, host TEXT, ts INTEGER)"],["DELETE FROM failover_test"]]' >/dev/null
seq=0
write() { # write one row, trying the hosts in turn
	local h r
	seq=$((seq + 1))
	for try in 1 2 3; do
		for h in $HOSTS; do
			r=$(api "$h" "$CLUSTER" '/db/execute' "[[\"INSERT INTO failover_test VALUES($seq, '$h', strftime('%s','now'))\"]]" 2>/dev/null)
			case $r in *rows_affected*|*UNIQUE*) return 0 ;; esac
		done
		sleep 2
	done
	ng "row $seq could not be written"
}
for h in $HOSTS; do
	echo "failover: stopping $CLUSTER on $h"
	on "$h" "systemctl stop rqlite@$CLUSTER"
	for i in $(seq 1 10); do write; sleep 1; done
	on "$h" "systemctl start rqlite@$CLUSTER"
	wait_ready "$h" "$CLUSTER" || ng "$h did not come back"
	for i in $(seq 1 5); do write; sleep 1; done
done
sleep 5
for h in $HOSTS; do
	r=$(api "$h" "$CLUSTER" '/db/query?level=none' '[["SELECT count(*), count(DISTINCT seq), min(seq), max(seq) FROM failover_test"]]' | grep -oE '\[\[[0-9,]+\]\]')
	check "$h: rows (count, distinct, min, max)" "[[$seq,$seq,1,$seq]]" "$r"
done
api "$FIRST" "$CLUSTER" '/db/execute' '[["DROP TABLE failover_test"]]' >/dev/null
done_
