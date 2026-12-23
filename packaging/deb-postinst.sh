#!/bin/sh

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

set -e

if [ "$1" = configure ] && [ -d /run/systemd/system ]; then
	systemctl daemon-reload || true
	# An upgrade: this lets running requests finish first.
	if [ -n "$2" ]; then
		systemctl try-restart gitproxy.service || true
	fi
fi
