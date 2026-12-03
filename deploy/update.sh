#!/bin/sh
# Installs a nanoagent package on the server. Run as root by `make deploy`,
# with the directory the package was unpacked into as $1.
#
# Each binary becomes a version in /var/lib/nanoagent/releases/, and the
# current link points at the one systemd starts, as /update does from
# Telegram. The first run moves an older install to this layout.
set -eu
D=$1
trap 'rm -rf "$D"' EXIT
S=/var/lib/nanoagent
CONFIG=/etc/nanoagent/config.yaml
LIB=/usr/local/lib/nanoagent
UNIT=/etc/systemd/system/nanoagent.service
T=new-$$

as_agent() { (set -a; . /etc/nanoagent/env; set +a; setpriv --reuid=nanoagent --regid=nanoagent --clear-groups "$@"); }
state() { sed -n "s/^$1=//p" "$S/update.state" 2>/dev/null | head -n 1; }

install -d -o nanoagent -g nanoagent -m 700 "$S" "$S/releases"
install -d -o nanoagent -g nanoagent -m 700 "$S/releases/$T.tmp"
install -o nanoagent -g nanoagent -m 755 "$D/nanoagent" "$S/releases/$T.tmp/nanoagent"
# The new binary must accept the current config before anything changes.
if ! as_agent "$S/releases/$T.tmp/nanoagent" tools list --config "$CONFIG" >/dev/null; then
	rm -rf "$S/releases/$T.tmp"
	echo "ERROR: the new binary rejects $CONFIG; nothing changed" >&2
	exit 4
fi
# A release build is named by its version, a local build by the date.
V=$(as_agent "$S/releases/$T.tmp/nanoagent" version 2>/dev/null || true)
case $V in
v[0-9]*) case $V in *[!A-Za-z0-9._+-]*) V= ;; esac ;;
*) V= ;;
esac
[ -n "$V" ] && [ ! -e "$S/releases/$V" ] || V=manual-$(date -u +%Y%m%d-%H%M%S)
mv "$S/releases/$T.tmp" "$S/releases/$V"

# First run: keep the old binary as a version to go back to.
if [ ! -L "$S/current" ] && [ -f /usr/local/bin/nanoagent ] && [ ! -L /usr/local/bin/nanoagent ]; then
	install -d -o nanoagent -g nanoagent -m 700 "$S/releases/legacy"
	install -o nanoagent -g nanoagent -m 755 /usr/local/bin/nanoagent "$S/releases/legacy/nanoagent"
	ln -sfn releases/legacy "$S/current"
	chown -h nanoagent:nanoagent "$S/current"
fi
prev=$(basename "$(readlink "$S/current" 2>/dev/null || echo)")
chat=$(state chat)

install -d -m 755 "$LIB"
install -m 755 "$D/prestart.sh" "$LIB/prestart.sh"
ln -sfn "$S/current/nanoagent" /usr/local/bin/nanoagent
unit_changed=0
cmp -s "$D/nanoagent.service" "$UNIT" || { install -m 644 "$D/nanoagent.service" "$UNIT"; unit_changed=1; }

printf 'previous=%s\npending=%s\nattempts=0\nevent=\nfailed=\nchat=%s\n' "$prev" "$V" "$chat" >"$S/update.state.tmp"
chown nanoagent:nanoagent "$S/update.state.tmp"
mv -f "$S/update.state.tmp" "$S/update.state"
ln -sfn "releases/$V" "$S/current.tmp" && mv -Tf "$S/current.tmp" "$S/current"
chown -h nanoagent:nanoagent "$S/current"

[ "$unit_changed" = 1 ] && systemctl daemon-reload
systemctl restart nanoagent
sleep 5
if [ "$(systemctl is-active nanoagent)" != active ]; then
	echo "ERROR: $V did not stay up; back to $prev" >&2
	journalctl -u nanoagent -n 10 --no-pager -o cat >&2 || true
	if [ -n "$prev" ]; then
		ln -sfn "releases/$prev" "$S/current.tmp" && mv -Tf "$S/current.tmp" "$S/current"
		printf 'previous=\npending=\nattempts=0\nevent=\nfailed=\nchat=%s\n' "$chat" >"$S/update.state"
		chown nanoagent:nanoagent "$S/update.state"
		systemctl restart nanoagent
	fi
	exit 5
fi
# Old manual versions: keep the last three, plus whatever is referenced.
cd "$S/releases"
ls -1dt manual-* 2>/dev/null | tail -n +4 | while read -r old; do
	[ "$old" = "$V" ] || [ "$old" = "$prev" ] || rm -rf "$old"
done
echo "OK: $V active (previous: ${prev:-none}), restarts: $(systemctl show -p NRestarts --value nanoagent)"
