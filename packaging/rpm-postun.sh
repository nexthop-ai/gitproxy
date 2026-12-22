# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# shellcheck shell=sh

# $1 is the number of installed versions left: 0 for a removal.
if [ "$1" -eq 0 ]; then
	if selinuxenabled 2>/dev/null; then
		semodule -r gitproxy || :
	fi
elif [ -d /run/systemd/system ]; then
	# This lets running requests finish first.
	systemctl daemon-reload || :
	systemctl try-restart gitproxy.service || :
fi
