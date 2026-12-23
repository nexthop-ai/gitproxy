#!/bin/sh

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

set -e

if [ "$1" = remove ] && [ -d /run/systemd/system ]; then
	systemctl disable --now gitproxy.socket || true
	systemctl stop gitproxy.service || true
fi
