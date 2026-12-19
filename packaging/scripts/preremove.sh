#!/bin/sh
set -e
# Stop the service on removal, not on upgrade (deb: remove; rpm: 0).
case "$1" in
remove | 0)
	if [ -d /run/systemd/system ]; then
		systemctl disable --now mcpd >/dev/null 2>&1 || true
	fi
	;;
esac
