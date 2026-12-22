# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# shellcheck shell=sh

if selinuxenabled 2>/dev/null; then
	semodule -i /usr/share/selinux/packages/gitproxy.cil || :
fi
