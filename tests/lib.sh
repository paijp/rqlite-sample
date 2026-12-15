# Common helpers for the tests. Source it from a test script (bash).
set -u
cd "$(dirname "$0")"
. "${CONFIG:-./config}"

PASS=0 FAIL=0
ok()   { PASS=$((PASS + 1)); echo "  ok    $*"; }
ng()   { FAIL=$((FAIL + 1)); echo "  FAIL  $*"; }
check() { # check "<description>" <expected> <actual>
	if [ "$2" = "$3" ]; then ok "$1 ($3)"; else ng "$1: expected $2, got $3"; fi
}
done_() { echo "passed $PASS, failed $FAIL"; [ "$FAIL" = 0 ]; }

ipof()  { eval echo "\${IP_$1}"; }
sniof() { eval echo "\${SNI_$1:-rqrelay}"; }

# on <host> <shell command>: run as root on the host
on() { local h=$1; shift; ssh -o ConnectTimeout=10 -o BatchMode=yes "$h" "sudo sh -c $(printf %q "$*")"; }

# api <host> <cluster> <path> [json]: rqlite HTTP API inside the cluster's pod
api() {
	local h=$1 c=$2 p=$3 d=${4:-}
	if [ -n "$d" ]; then
		on "$h" "P=\$(podman inspect -f '{{.State.Pid}}' rq-$c-db) && nsenter -t \$P -n curl -s -m 5 -H 'Content-Type: application/json' -d $(printf %q "$d") 'http://127.0.0.1:4001$p'"
	else
		on "$h" "P=\$(podman inspect -f '{{.State.Pid}}' rq-$c-db) && nsenter -t \$P -n curl -s -m 5 'http://127.0.0.1:4001$p'"
	fi
}
ready() { api "$1" "$2" /readyz 2>/dev/null | grep -q 'leader ok'; }
wait_ready() { # wait_ready <host> <cluster> [seconds]
	local i
	for i in $(seq 1 "${3:-90}"); do ready "$1" "$2" && return 0; sleep 1; done
	return 1
}
