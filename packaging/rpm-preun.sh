# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# shellcheck shell=sh

# $1 is the number of installed versions left: 0 for a removal.
if [ "$1" -eq 0 ] && [ -d /run/systemd/system ]; then
	systemctl disable --now gitproxy.socket || :
	systemctl stop gitproxy.service || :
fi
