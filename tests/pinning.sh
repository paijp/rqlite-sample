#!/bin/bash
# pinning.sh A B C: the relay of host B must accept only A's own key from A's address.
# Runs connections from A to B's relay (443), using A's key, C's key, a fresh key, etc.
# Then checks the outgoing side: A, told that B has C's key, must refuse to connect.
# C's private key is copied to A for the test and removed afterwards.
. "$(dirname "$0")/lib.sh"
A=$1 B=$2 C=$3
BIP=$(ipof "$B") BSNI=$(sniof "$B")
echo "pinning: from $A to $B's relay, using $C's key as 'another node'"

on "$C" 'cat /etc/rqrelay/node.key' | on "$A" 'umask 077; mkdir -p /tmp/rqpin && cat > /tmp/rqpin/other.key'
on "$C" 'cat /etc/rqrelay/node.crt' | on "$A" 'cat > /tmp/rqpin/other.crt'
try() { # try <curl args...>: HTTP code of an upgrade request to B's relay, run on A
	on "$A" "cd /tmp/rqpin && curl -sk -m 5 -o /dev/null -w '%{http_code}' --resolve $BSNI:443:$BIP \
		-H 'Upgrade: rqrelay' -H 'Connection: Upgrade' $* https://$BSNI/rqrelay/$CLUSTER"
}
on "$A" 'cd /tmp/rqpin && /usr/local/bin/rqrelay keygen fresh.key >/dev/null && /usr/local/bin/rqrelay cert fresh.key > fresh.crt'
check "own certificate" 101 "$(try --cert /etc/rqrelay/node.crt --key /etc/rqrelay/node.key)"
check "no client certificate" 403 "$(try)"
check "another node's certificate" 403 "$(try --cert other.crt --key other.key)"
check "a fresh key not in peers" 403 "$(try --cert fresh.crt --key fresh.key)"
on "$A" "python3 -c 'import urllib.parse;print(\"X-Rqrelay-Cert: \"+urllib.parse.quote(open(\"/etc/rqrelay/node.crt\").read()))' > /tmp/rqpin/h.txt; echo 'X-Rqrelay-Addr: $(ipof "$A")' >> /tmp/rqpin/h.txt"
check "fresh key + forged X-Rqrelay headers" 403 "$(try --cert fresh.crt --key fresh.key -H @h.txt)"
on "$A" 'rm -rf /tmp/rqpin'
check "C's key removed from A" gone "$(on "$A" 'test -e /tmp/rqpin && echo left || echo gone')"

# Correct certificate from another address: this machine (not in peers).
on "$A" 'cat /etc/rqrelay/node.key' > /tmp/rqpin-a.key; chmod 600 /tmp/rqpin-a.key
on "$A" 'cat /etc/rqrelay/node.crt' > /tmp/rqpin-a.crt
check "A's certificate from an address not in peers" 403 "$(curl -sk -m 5 -o /dev/null -w '%{http_code}' \
	--resolve "$BSNI:443:$BIP" -H 'Upgrade: rqrelay' -H 'Connection: Upgrade' \
	--cert /tmp/rqpin-a.crt --key /tmp/rqpin-a.key "https://$BSNI/rqrelay/$CLUSTER")"
rm -f /tmp/rqpin-a.key /tmp/rqpin-a.crt

# Outgoing: give B's line in A's peers the key of C, make A reconnect, expect a refusal.
CKEY=$(on "$C" '/usr/local/bin/rqrelay pubkey /etc/rqrelay/node.key' 2>/dev/null | tail -1)
on "$A" "cp -p /etc/rqrelay/peers /etc/rqrelay/peers.rqpin && \
	awk -v ip=$BIP -v k=$CKEY '\$1==ip{\$2=k}1' /etc/rqrelay/peers.rqpin > /etc/rqrelay/peers.tmp && \
	cat /etc/rqrelay/peers.tmp > /etc/rqrelay/peers && rm /etc/rqrelay/peers.tmp && \
	sleep 3 && systemctl restart rqlite@$CLUSTER && sleep 20"
got=$(on "$A" "journalctl -u rqrelay-relay --since -40s --no-pager | grep -c '$BIP: peer key mismatch'")
on "$A" 'cat /etc/rqrelay/peers.rqpin > /etc/rqrelay/peers && rm /etc/rqrelay/peers.rqpin'
if [ "${got:-0}" -gt 0 ]; then ok "outgoing: wrong key for B refused (peer key mismatch)"; else ng "outgoing: no 'peer key mismatch' logged"; fi
wait_ready "$A" "$CLUSTER" && ok "A's $CLUSTER healthy again" || ng "A's $CLUSTER not healthy after the test"
done_
