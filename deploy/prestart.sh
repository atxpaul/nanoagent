#!/bin/sh
# Runs before every start of nanoagent (ExecStartPre), as the service user.
# If a newly installed version has failed to come up three times, current goes
# back to the previous version. It must not depend on the binary it guards.
# The state file format is shared with internal/update.
set -u
S=${NANOAGENT_STATE:-/var/lib/nanoagent}
F=$S/update.state
MAX_ATTEMPTS=3
[ -f "$F" ] || exit 0

get() { sed -n "s/^$1=//p" "$F" | head -n 1; }
safe() { case $1 in *[!A-Za-z0-9._+-]*) echo "";; *) echo "$1";; esac; }

pending=$(safe "$(get pending)")
[ -n "$pending" ] || exit 0
previous=$(safe "$(get previous)")
chat=$(get chat)
case $chat in '' | *[!0-9-]*) chat= ;; esac
attempts=$(get attempts)
case $attempts in '' | *[!0-9]*) attempts=0 ;; esac
attempts=$((attempts + 1))

write() { # previous pending attempts event failed
	printf 'previous=%s\npending=%s\nattempts=%s\nevent=%s\nfailed=%s\nchat=%s\n' "$1" "$2" "$3" "$4" "$5" "$chat" >"$F.tmp" &&
		mv -f "$F.tmp" "$F"
}

if [ "$attempts" -le "$MAX_ATTEMPTS" ] || [ -z "$previous" ] || [ ! -x "$S/releases/$previous/nanoagent" ]; then
	write "$previous" "$pending" "$attempts" "" ""
	exit 0
fi

ln -sfn "releases/$previous" "$S/current.tmp" && mv -Tf "$S/current.tmp" "$S/current" || exit 0
write "" "" 0 rolled_back "$pending"
echo "nanoagent: $pending failed to start $MAX_ATTEMPTS times; back to $previous" >&2
exit 0
