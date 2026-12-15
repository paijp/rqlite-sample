#!/bin/bash
# rqguard.sh H: while $CLUSTER has no leader on H, rqguard refuses 443 to others,
# but lets the MCP addresses (MCP4) through. ADMIN_IP must not be in ALLOW.
# GUARD_URL must be served by H (it is requested at H's address).
. "$(dirname "$0")/lib.sh"
H=$1 HIP=$(ipof "$H")
HOSTPART=$(echo "$GUARD_URL" | sed -E 's#^https?://([^/:]+).*#\1#')
get() { curl -sk -m 4 -o /dev/null -w '%{http_code}' --resolve "$HOSTPART:443:$HIP" "$GUARD_URL"; echo " exit=$?"; }
[ "$(on "$H" 'systemctl is-active rqguard')" = active ] || { echo "rqguard is not running on $H"; exit 2; }
echo "rqguard on $H"
case $(get) in *exit=7*|000*) ng "$GUARD_URL does not answer before the test" ;; *) ok "answers before the test" ;; esac

on "$H" 'cp -p /etc/rqguard.env /etc/rqguard.env.rqtest'
on "$H" "systemctl stop rqlite@$CLUSTER"; sleep 12
r=$(get); case $r in *exit=7*|*exit=56*|*exit=35*) ok "refused while $CLUSTER is down ($r)" ;; *) ng "not refused while $CLUSTER is down: $r" ;; esac

on "$H" "echo 'MCP4=\"$ADMIN_IP/32\"' >> /etc/rqguard.env && systemctl restart rqguard"; sleep 12
r=$(get); case $r in *exit=7*) ng "an MCP address was refused: $r" ;; *) ok "an MCP address passes while blocking ($r)" ;; esac

on "$H" 'cat /etc/rqguard.env.rqtest > /etc/rqguard.env && rm /etc/rqguard.env.rqtest && systemctl restart rqguard'
on "$H" "systemctl start rqlite@$CLUSTER"
wait_ready "$H" "$CLUSTER" && sleep 10
r=$(get); case $r in *exit=7*|000*) ng "still refused after $CLUSTER is back: $r" ;; *) ok "answers again after $CLUSTER is back ($r)" ;; esac
done_
