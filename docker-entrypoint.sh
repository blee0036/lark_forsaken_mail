#!/bin/sh
# Container entrypoint: run the bot as the image's unprivileged "app" user
# (UID/GID 10001) instead of root.
#
# Started as root (the default), it first hands the data directory to "app" --
# a volume written by an older image that ran as root, or a fresh bind mount
# owned by the host user, would otherwise not be writable -- and then drops
# root with su-exec, which execs the command so the bot stays PID 1 and
# receives SIGTERM directly. Started with --user as some other user, it changes
# nothing and runs the command as that user.
set -eu

if [ "$(id -u)" = "0" ]; then
	data="${DATA_DIR:-/data}"
	if [ -d "$data" ]; then
		# Not fatal: some bind-mounted filesystems refuse chown. If the
		# directory really is not writable, the bot's own database error says so.
		chown -R app:app "$data" 2>/dev/null ||
			echo "entrypoint: WARNING: could not chown $data to app (10001:10001); the bot needs write access to it" >&2
	fi
	exec su-exec app "$@"
fi

exec "$@"
