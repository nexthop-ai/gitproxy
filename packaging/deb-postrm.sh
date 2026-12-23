#!/bin/sh

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

set -e

if [ "$1" = remove ] && [ -d /run/systemd/system ]; then
	systemctl daemon-reload || true
fi
