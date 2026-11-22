#!/bin/bash
# ==============================================================================
#  VantageCamLive secrets acceptance check - run ON THE UNRAID HOST while the
#  container is streaming.
#
#    bash acceptance_host.sh [container-name] [admin-user]
#
#  Asks for the admin password and, optionally, the actual secret values to
#  search for. Input is read silently and only ever handed to grep through
#  a file in a private temp dir (never on a command line). Exit code 0 = all
#  checks passed.
# ==============================================================================
set -u
CT="${1:-VantageCamLive}"
ADMIN_USER="${2:-admin}"
PORT="${ADMIN_PORT:-9999}"
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

TMP=$(mktemp -d); chmod 700 "$TMP"; trap 'rm -rf "$TMP"' EXIT
PATS="$TMP/patterns"; : > "$PATS"
echo "Enter the secret values to search for, one per prompt (camera password,"
echo "stream key, ...). Empty line to finish. Input is not echoed."
while true; do
    IFS= read -rs -p "  secret: " v; echo
    [ -z "$v" ] && break
    printf '%s\n' "$v" >> "$PATS"
done
IFS= read -rs -p "Admin WebUI password (for the API checks, empty to skip): " ADMIN_PW; echo

# Generic credential shapes as well as the literal values
GENERIC='rtsps?://[^/@[:space:]]+:[^/@[:space:]]+@|live2/[A-Za-z0-9-]{8,}'
scan() {  # stdin -> matches?  (literal values via -f, never argv)
    local data; data=$(cat)
    if [ -s "$PATS" ] && grep -qFf "$PATS" <<< "$data"; then return 0; fi
    grep -qE "$GENERIC" <<< "$data"
}

echo
echo "1. Process listings"
ps auxww | grep -Ei 'rtsp|rtmp|live2' | grep -v grep > "$TMP/ps"
if scan < "$TMP/ps"; then fail "ps auxww shows a credential or stream key"; else pass "ps auxww"; fi
for p in /proc/[0-9]*; do tr '\0' ' ' < "$p/cmdline" 2>/dev/null; echo; done > "$TMP/cmdlines"
if scan < "$TMP/cmdlines"; then fail "/proc/*/cmdline contains a credential or stream key"; else pass "/proc/*/cmdline"; fi

echo "2. Container logs"
docker logs "$CT" > "$TMP/logs" 2>&1
if scan < "$TMP/logs"; then fail "docker logs $CT"; else pass "docker logs"; fi

echo "3. Files under /config (except secrets.json)"
docker exec "$CT" sh -c 'find /config -type f ! -name secrets.json -size -50M ! -name "*.png" ! -name "*.jpg" ! -name "*.mp3" -exec cat {} + 2>/dev/null' > "$TMP/files"
if scan < "$TMP/files"; then fail "a file under /config contains a secret"; else pass "/config files"; fi
MODE=$(docker exec "$CT" stat -c %a /config/secrets.json 2>/dev/null)
if [ "$MODE" = "600" ]; then pass "secrets.json is chmod 600"; else fail "secrets.json mode is '${MODE:-missing}' (want 600)"; fi

echo "4. docker inspect"
docker inspect "$CT" > "$TMP/inspect"
if scan < "$TMP/inspect"; then fail "docker inspect shows a secret (remove the variable from the template)"; else pass "docker inspect"; fi

if [ -n "$ADMIN_PW" ]; then
    echo "5. API responses"
    NETRC="$TMP/netrc"; printf 'machine 127.0.0.1 login %s password %s\n' "$ADMIN_USER" "$ADMIN_PW" > "$NETRC"
    for e in /api/config /api/status /api/secrets "/api/logs?name=ffmpeg" "/api/logs?name=watchdog" /api/events; do
        curl -s --netrc-file "$NETRC" "http://127.0.0.1:$PORT$e"
    done > "$TMP/api"
    if [ ! -s "$TMP/api" ]; then fail "API not reachable on port $PORT"
    elif scan < "$TMP/api"; then fail "an API response contains a secret"; else pass "API responses"; fi
fi

echo
if [ "$FAIL" = "0" ]; then echo "ALL CHECKS PASSED"; else echo "SOME CHECKS FAILED"; fi
exit "$FAIL"
