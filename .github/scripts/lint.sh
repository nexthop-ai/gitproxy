#!/usr/bin/env bash

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# Runs every static check of CI's lint job. Needs a current go and shellcheck; go fetches
# the other tools, at the versions in tools/.
# run calls the functions by name.
# shellcheck disable=SC2317,SC2329
set -uo pipefail
cd "$(dirname "$0")/../.." || exit

status=0
run() {
	echo "== $1"
	"$@" || status=1
}
tool() {
	local name=$1
	shift
	go tool -modfile="tools/$name/go.mod" "$name" "$@"
}
golangci() { tool golangci-lint config verify && tool golangci-lint run ./...; }
workflows() { tool actionlint; }
# The whole history, since a secret in an old commit is still public, and what
# merges changed. gitleaks only logs an error if its git log fails.
secrets() {
	tool gitleaks git --no-banner --no-color --redact \
		--log-opts="--full-history --diff-merges=first-parent HEAD" . 2>&1 |
		awk '{ print } / ERR / { bad = 1 } END { exit bad }'
}
shell() { git ls-files -z '*.sh' | xargs -0 shellcheck; }

run .github/scripts/license-headers.sh
run golangci
run workflows
run shell
run secrets
exit "$status"
