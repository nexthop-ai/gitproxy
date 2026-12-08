#!/usr/bin/env bash

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# Fails if a tracked Go or shell file does not open with the project's
# copyright and SPDX identifier. A shell file may put its #! line first.
set -euo pipefail

status=0
while IFS= read -r -d '' f; do
	case "$f" in
	*.go) want=$'// Copyright Nexthop Systems Inc.\n// SPDX-License-Identifier: Apache-2.0' ;;
	*) want=$'# Copyright Nexthop Systems Inc.\n# SPDX-License-Identifier: Apache-2.0' ;;
	esac
	if [ "$(head -c2 "$f")" = '#!' ]; then
		got=$(sed -n '3,4p' "$f")
	else
		got=$(sed -n '1,2p' "$f")
	fi
	if [ "$got" != "$want" ]; then
		echo "::error file=$f::missing or wrong license header"
		status=1
	fi
done < <(git ls-files -z '*.go' '*.sh')
exit "$status"
