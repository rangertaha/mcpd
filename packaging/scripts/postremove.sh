#!/bin/sh
set -e
if [ -d /run/systemd/system ]; then
	systemctl daemon-reload >/dev/null 2>&1 || true
fi
# The service account, /var/lib/mcpd (state and secret key) and /etc/mcpd
# are kept: remove them by hand once you no longer need them.
