#!/bin/sh
set -e
if command -v systemd-sysusers >/dev/null 2>&1; then
	systemd-sysusers /usr/lib/sysusers.d/mcpd.conf
elif ! getent passwd mcpd >/dev/null 2>&1; then
	groupadd --system mcpd 2>/dev/null || true
	useradd --system --gid mcpd --home-dir /var/lib/mcpd --no-create-home --shell "$(command -v nologin || echo /bin/false)" --comment "mcpd service" mcpd
fi
if command -v systemd-tmpfiles >/dev/null 2>&1; then
	systemd-tmpfiles --create /usr/lib/tmpfiles.d/mcpd.conf
else
	install -d -m 0700 -o mcpd -g mcpd /etc/mcpd
	install -d -m 0700 -o mcpd -g mcpd /var/lib/mcpd /var/cache/mcpd
fi
if [ -d /run/systemd/system ]; then
	systemctl daemon-reload >/dev/null 2>&1 || true
	# On upgrade, a running daemon moves to the new binary; one that is not
	# running (a fresh install) stays stopped.
	systemctl try-restart mcpd >/dev/null 2>&1 || true
fi
cat <<'MSG'
mcpd is installed. To start it now and at boot:
  sudo systemctl enable --now mcpd
Manage it as the service account, for example:
  sudo -u mcpd mcpd plugin install tf:hashicorp/random
Agents on this machine connect to /run/mcpd/mcpd.sock; add their user to
group mcpd (sudo usermod -aG mcpd USER).
MSG
