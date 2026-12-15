#!/bin/bash
# renew-lease.sh: rqcert-renew picks exactly one host (lease in the sys cluster),
# and a lease left behind by a stopped host is taken over once it expires.
# Uses --dry-run (Let's Encrypt staging): no real certificate is issued.
# Needs certbot on at least one host. Takes a few minutes.
. "$(dirname "$0")/lib.sh"
echo "renew-lease: all hosts at once"
for h in $HOSTS; do on "$h" '/usr/local/sbin/rqcert-renew --dry-run 2>&1; echo rc=$?' > "/tmp/rqlease.$h" & done
wait
n=0
for h in $HOSTS; do
	r=$(grep -m1 -oE 'renewing|lease held by|no certbot' "/tmp/rqlease.$h" || echo '?')
	echo "    $h: $r ($(grep -o 'rc=.*' "/tmp/rqlease.$h"))"
	[ "$r" = renewing ] && { n=$((n + 1)); R=$h; grep -q 'dry run was successful' "/tmp/rqlease.$h" || ng "$h: dry run did not succeed"; }
done
rm -f /tmp/rqlease.*
check "hosts that renewed" 1 "$n"

echo "renew-lease: a lease left by a stopped host"
H=${R:-$(echo $HOSTS | cut -d' ' -f1)}
on "$H" "/usr/local/sbin/rqsys execute '[[\"UPDATE cert_lease SET holder = \\\"stopped-host\\\", expires = '\$((\$(date +%s) + 30))' WHERE id = 1\"]]'" >/dev/null
out=$(on "$H" '/usr/local/sbin/rqcert-renew --dry-run 2>&1')
case $out in *"lease held by stopped-host"*) ok "$H waits while the lease is valid" ;; *) ng "$H did not wait: $out" ;; esac
sleep 32
out=$(on "$H" '/usr/local/sbin/rqcert-renew --dry-run 2>&1')
case $out in *"dry run was successful"*) ok "$H took the expired lease and renewed" ;; *) ng "$H did not take over: $(echo "$out" | tail -3)" ;; esac
done_
