#!/usr/bin/env bash

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# End-to-end test of git-cache-handler as deployed: behind nginx on this
# machine, as a FastCGI server or under fcgiwrap, serving this repository from
# GitHub. Written for a GitHub Actions Ubuntu runner: it uses sudo, apt's nginx
# and fcgiwrap, systemd and the journal.
#
#   e2e.sh setup <server|fcgiwrap> <binary>
#                          install the handler, configure and start nginx and
#                          the handler's server or fcgiwrap
#   e2e.sh test            run the checks; needs GITHUB_TOKEN and
#                          GITHUB_REPOSITORY, and PR_NUMBER for a pull request
#   e2e.sh dump            print the handler's log, nginx's logs and the
#                          services' status
set -euo pipefail

readonly PORT=8080
readonly HANDLER=/usr/bin/git-cache-handler
readonly CACHE_ROOT=/var/cache/gitproxy
readonly WEB_USER=www-data
# Parallel requests in the coalescing check. fcgiwrap gets more processes than
# this, since each one serves a single request at a time.
readonly PARALLEL=4
readonly FCGI_CHILDREN=8

fail() {
	echo "::error::$*"
	exit 1
}

step() {
	echo
	echo "=== $*"
}

# readme_conf sets CONF to README.md's nginx example, with what must differ
# here: plain HTTP on a port of the job's own, the location restricted by the
# regex the README suggests on a line of its own after the example, and for
# fcgiwrap the upstream block that the README gives for it.
readme_conf() {
	local mode=$1 readme restrict fence
	readme="$(dirname "$0")/../../README.md"
	[ -r "$readme" ] || fail "cannot read $readme"
	# The backticks are Markdown's.
	# shellcheck disable=SC2016
	restrict=$(sed -n 's/^`location ~ \(\^\/[^`]*\)`\.$/\1/p' "$readme")
	[ -n "$restrict" ] || fail "found no suggested location restriction in $readme"
	[ "$(wc -l <<<"$restrict")" -eq 1 ] ||
		fail "found more than one suggested location restriction in $readme"

	# nginx_fence <n>: the README's nth nginx example.
	nginx_fence() {
		awk -v n="$1" '
			/^```nginx$/ { fence++; next }
			/^```$/ { if (fence == n && !done) done = 1; next }
			fence == n && !done { print }
		' "$readme"
	}
	fence=$(nginx_fence 1)
	if [ "$mode" = fcgiwrap ]; then
		fence="$(nginx_fence 2)
$(sed '1,/^}$/d' <<<"$fence")"
	fi

	# The regex holds backslashes and "|", so it reaches awk through ENVIRON,
	# which unlike -v does not process escapes.
	CONF=$(RESTRICT=$restrict LISTEN_PORT=$PORT awk '
		/^[[:space:]]*ssl_/ { next }
		/^[[:space:]]*listen / { print "    listen 127.0.0.1:" ENVIRON["LISTEN_PORT"] ";"; next }
		/^[[:space:]]*location ~ .*info\/refs/ { print "    location ~ " ENVIRON["RESTRICT"] " {"; next }
		{ print }
	' <<<"$fence")

	local want
	for want in \
		"listen 127.0.0.1:$PORT;" \
		"location ~ $restrict {" \
		"location = /healthz {" \
		"fastcgi_pass gitproxy;" \
		"fastcgi_param SCRIPT_FILENAME $HANDLER;" \
		"fastcgi_param GITPROXY_CACHE_ROOT $CACHE_ROOT;" \
		"fastcgi_param HTTP_AUTHORIZATION \$http_authorization;"; do
		grep -qF -- "$want" <<<"$CONF" ||
			fail "the configuration from $readme's nginx example lacks '$want'"
	done
	case "$mode" in
	server) want='server unix:/run/gitproxy/gitproxy.sock;' ;;
	fcgiwrap) want='server unix:/var/run/fcgiwrap.socket;' ;;
	esac
	[ "$(sed -n 's/^[[:space:]]*\(server unix:.*\)/\1/p' <<<"$CONF")" = "$want" ] ||
		fail "the upstream block from $readme's nginx examples does not hold just '$want'"
}

setup() {
	local mode=$1 binary=$2 i units

	sudo install -D -m 0755 "$binary" "$HANDLER"
	"$HANDLER" -version

	readme_conf "$mode"
	echo "--- /etc/nginx/sites-available/gitproxy"
	printf '%s\n' "$CONF"
	echo "---"
	printf '%s\n' "$CONF" | sudo tee /etc/nginx/sites-available/gitproxy >/dev/null
	sudo rm -f /etc/nginx/sites-enabled/default
	sudo ln -sf /etc/nginx/sites-available/gitproxy /etc/nginx/sites-enabled/gitproxy
	sudo nginx -t

	if [ "$mode" = server ]; then
		units="gitproxy.socket"
		sudo install -m 0644 "$(dirname "$0")"/../../systemd/gitproxy.{socket,service} /etc/systemd/system/
		sudo systemctl daemon-reload
	else
		units="fcgiwrap.socket fcgiwrap.service"
		sudo install -d -o "$WEB_USER" -g "$WEB_USER" -m 0750 "$CACHE_ROOT"
		sudo mkdir -p /etc/systemd/system/fcgiwrap.service.d
		sudo tee /etc/systemd/system/fcgiwrap.service.d/e2e.conf >/dev/null <<EOF
[Service]
ExecStart=
ExecStart=/usr/sbin/fcgiwrap -f -c $FCGI_CHILDREN
EOF
		sudo systemctl daemon-reload
		sudo systemctl stop fcgiwrap.service fcgiwrap.socket || true
	fi
	# shellcheck disable=SC2086
	sudo systemctl start $units
	sudo systemctl restart nginx.service
	for unit in $units nginx.service; do
		systemctl is-active --quiet "$unit" || fail "$unit is not running"
	done

	# fcgiwrap forks its children after it starts: wait for them too.
	local procs=0
	for i in $(seq 30); do
		procs=$(pgrep -c -u "$WEB_USER" -x fcgiwrap || true)
		if { [ "$mode" = server ] || [ "$procs" -gt "$FCGI_CHILDREN" ]; } &&
			[ "$(curl -sS "http://127.0.0.1:$PORT/healthz")" = ok ]; then
			echo "nginx and the handler ($mode) are up on port $PORT"
			return 0
		fi
		sleep 1
	done
	echo "fcgiwrap processes: $procs"
	fail "the health check on port $PORT did not pass, or fcgiwrap did not start $FCGI_CHILDREN children"
}

# The handler's log lines, as the journal got them from /dev/log.
journal() {
	sudo journalctl --quiet --no-pager -o short-precise -t gitproxy
}

# Starts a step's log: step_log prints only what was logged after this.
mark_log() {
	sudo journalctl --sync
	LOG_FROM=$(journal | wc -l)
}

step_log() {
	journal | tail -n "+$((LOG_FROM + 1))"
}

# count_log <ERE>: lines of the step's log matching it.
count_log() {
	step_log | grep -cE -- "$1" || true
}

# await_log <n> <ERE>: waits for n lines of the step's log to match. Every
# request has logged all it will once its response is complete, but journald
# may not have stored it yet.
await_log() {
	local want=$1 re=$2 i
	for i in $(seq 40); do
		sudo journalctl --sync
		if [ "$(count_log "$re")" -ge "$want" ]; then
			return 0
		fi
		sleep 0.5
	done
	return 1
}

# expect_log <n> <ERE> <what>: exactly n lines of the step's log match.
expect_log() {
	local want=$1 re=$2 what=$3 got
	if [ "$want" -gt 0 ]; then
		await_log "$want" "$re" || true
	fi
	got=$(count_log "$re")
	if [ "$got" -ne "$want" ]; then
		show_step_log
		fail "$what: expected $want log line(s) matching /$re/, found $got"
	fi
}

show_step_log() {
	echo "--- handler log for this step"
	step_log
	echo "---"
}

# with_token <cmd...>: runs cmd with git sending the workflow token, through
# the environment rather than argv.
with_token() {
	GIT_CONFIG_COUNT=1 \
		GIT_CONFIG_KEY_0=http.extraHeader \
		GIT_CONFIG_VALUE_0="Authorization: Basic $AUTH" \
		"$@"
}

# snapshot <file>: GitHub's refs, read directly.
snapshot() {
	with_token timeout 60 git ls-remote --symref "$UPSTREAM" >"$1" ||
		fail "git ls-remote against GitHub failed"
}

# Views are sorted "<name> <value>" lines that compare a repository's state
# with GitHub's:
#   head   HEAD's target and commit
#   refs   head, plus every branch and tag
#   fetch  every branch and tag, plus the pull request's head
upstream_view() {
	local snap=$1 mode=$2
	awk -F'\t' -v mode="$mode" -v pr="${PR_NUMBER:-}" '
		$2 == "HEAD" && $1 ~ /^ref: / { if (mode != "fetch") print "symref:HEAD", substr($1, 6); next }
		$2 == "HEAD" { if (mode != "fetch") print "HEAD", $1; next }
		mode == "head" || $2 ~ /\^\{\}$/ { next }
		$2 ~ /^refs\/(heads|tags)\// { print $2, $1; next }
		mode == "fetch" && pr != "" && $2 == "refs/pull/" pr "/head" { print $2, $1 }
	' "$snap" | sort
}

repo_view() {
	local dir=$1 mode=$2
	{
		if [ "$mode" != fetch ]; then
			echo "symref:HEAD $(git -C "$dir" symbolic-ref HEAD)"
			echo "HEAD $(git -C "$dir" rev-parse HEAD)"
		fi
		if [ "$mode" != head ]; then
			git -C "$dir" for-each-ref --format='%(refname) %(objectname)' refs/remotes/origin refs/tags |
				sed -e '\#^refs/remotes/origin/HEAD #d' -e 's#^refs/remotes/origin/#refs/heads/#'
		fi
		if [ "$mode" = fetch ] && [ -n "${PR_NUMBER:-}" ]; then
			echo "refs/pull/$PR_NUMBER/head $(git -C "$dir" rev-parse refs/e2e/pr-head)"
		fi
	} | sort
}

# expect_upstream <label> <dir> <mode> <snapshot before> <snapshot after>: the
# repository holds what GitHub held. A ref that moved upstream between the two
# snapshots may hold either value; any other ref must match exactly.
expect_upstream() {
	local label=$1 dir=$2 mode=$3 before=$4 after=$5 diff
	repo_view "$dir" "$mode" >"$WORK/got.view"
	upstream_view "$before" "$mode" >"$WORK/before.view"
	upstream_view "$after" "$mode" >"$WORK/after.view"
	if [ ! -s "$WORK/before.view" ] || [ ! -s "$WORK/after.view" ]; then
		fail "$label: no refs in the snapshot of GitHub's refs"
	fi
	if ! diff=$(awk '
		function show(v) { return v == "" ? "(none)" : v }
		FILENAME == ARGV[1] { before[$1] = $2; names[$1] = 1; next }
		FILENAME == ARGV[2] { after[$1] = $2; names[$1] = 1; next }
		{ got[$1] = $2; names[$1] = 1 }
		END {
			bad = 0
			for (n in names) {
				if (got[n] != before[n] && got[n] != after[n]) {
					printf "%s: through the proxy %s, on GitHub %s", n, show(got[n]), show(before[n])
					if (after[n] != before[n]) printf " then %s", show(after[n])
					printf "\n"
					bad = 1
				}
			}
			exit bad
		}
	' "$WORK/before.view" "$WORK/after.view" "$WORK/got.view"); then
		echo "$diff"
		fail "$label: refs fetched through the proxy differ from GitHub's"
	fi
	echo "$label: $(wc -l <"$WORK/got.view") refs match GitHub"
}

# http_status <file for headers> [curl args...]: the status of an info/refs
# request to the proxy, or 000 if there was no response.
http_status() {
	local headers=$1
	shift
	curl -s -o /dev/null -D "$headers" -w '%{http_code}' --max-time 120 "$@" \
		"$PROXY/info/refs?service=git-upload-pack" || true
}

run_test() {
	: "${GITHUB_TOKEN:?}" "${GITHUB_REPOSITORY:?}"

	AUTH=$(printf 'x-access-token:%s' "$GITHUB_TOKEN" | base64 -w0)
	echo "::add-mask::$AUTH"

	UPSTREAM="https://github.com/$GITHUB_REPOSITORY"
	PROXY="http://127.0.0.1:$PORT/github.com/$GITHUB_REPOSITORY"
	MIRROR="$CACHE_ROOT/github.com/$GITHUB_REPOSITORY"
	# Owner and repository names hold no regex metacharacters but dots.
	local url_re=${UPSTREAM//./\\.}

	WORK=$(mktemp -d "${RUNNER_TEMP:-/tmp}/e2e.XXXXXX")

	# No credential helper, askpass or terminal prompt: a request without the
	# token sends no credentials at all.
	export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
	unset GIT_ASKPASS SSH_ASKPASS GIT_CONFIG_COUNT

	local rc i n

	step "1. Cold clone with the token"
	sudo test ! -e "$MIRROR" || fail "the mirror exists before the first clone"
	mark_log
	snapshot "$WORK/s1.before"
	with_token timeout 300 git clone --quiet "$PROXY" "$WORK/c1" || fail "cold clone through the proxy failed"
	snapshot "$WORK/s1.after"
	expect_log 1 "Starting cache git clone of '$url_re'$" "cold clone"
	expect_log 1 "Succeeded in [0-9]+ seconds, refs 0 -> [1-9][0-9]*$" "cold clone"
	expect_log 0 "Updating cache git|Failed in|Responding 5" "cold clone"
	show_step_log
	sudo -u "$WEB_USER" -H git -C / --git-dir="$MIRROR" rev-parse --is-bare-repository | grep -qx true ||
		fail "no bare mirror at $MIRROR"
	sudo test -s "$MIRROR.updated" || fail "no update stamp at $MIRROR.updated"
	expect_upstream "cold clone" "$WORK/c1" refs "$WORK/s1.before" "$WORK/s1.after"

	step "2. Second clone, from the existing mirror"
	mark_log
	snapshot "$WORK/s2.before"
	with_token timeout 300 git clone --quiet "$PROXY" "$WORK/c2" || fail "second clone through the proxy failed"
	snapshot "$WORK/s2.after"
	expect_log 1 "Updating cache git of '$url_re'$" "second clone"
	expect_log 1 "Succeeded in [0-9]+ seconds, refs [1-9][0-9]* -> [1-9][0-9]*$" "second clone"
	expect_log 0 "Starting cache git clone|Failed in|Responding 5" "second clone"
	show_step_log
	expect_upstream "second clone" "$WORK/c2" refs "$WORK/s2.before" "$WORK/s2.after"

	# A request that waits for the lock skips its own update if an update that
	# started after it arrived succeeded. The clones start together, so all
	# but the first arrive within milliseconds of it, before its fetch from
	# GitHub starts, or else long before the next one's: every request after
	# the first that runs an update makes the rest skip. Retried in case the
	# runner staggers them anyway.
	step "3. $PARALLEL parallel clones"
	local attempt updates skips coalesced=
	local -a pids
	for attempt in 1 2 3; do
		mark_log
		snapshot "$WORK/s3.before"
		pids=()
		for i in $(seq "$PARALLEL"); do
			with_token timeout 300 git clone --quiet --depth 1 "$PROXY" "$WORK/p$attempt.$i" \
				>"$WORK/p$attempt.$i.out" 2>&1 &
			pids+=("$!")
		done
		for i in $(seq "$PARALLEL"); do
			if ! wait "${pids[$((i - 1))]}"; then
				cat "$WORK/p$attempt.$i.out"
				show_step_log
				fail "parallel clone $i of $PARALLEL failed"
			fi
		done
		snapshot "$WORK/s3.after"
		for i in $(seq "$PARALLEL"); do
			expect_upstream "parallel clone $i" "$WORK/p$attempt.$i" head "$WORK/s3.before" "$WORK/s3.after"
		done

		# Each clone makes one info/refs request, which either updates or skips.
		await_log "$PARALLEL" "Updating cache git of '$url_re'$|Skipped update of '$url_re'" || true
		updates=$(count_log "Updating cache git of '$url_re'$")
		skips=$(count_log "Skipped update of '$url_re'")
		show_step_log
		if [ $((updates + skips)) -ne "$PARALLEL" ]; then
			fail "parallel clones: $PARALLEL requests, but $updates updates and $skips skipped updates in the log"
		fi
		expect_log "$updates" "Succeeded in [0-9]+ seconds" "parallel clones"
		expect_log 0 "Starting cache git clone|Failed in|Responding 5" "parallel clones"
		echo "attempt $attempt: $PARALLEL requests, $updates upstream updates, $skips skipped"
		if [ "$skips" -ge 1 ]; then
			coalesced=$attempt
			break
		fi
		echo "::warning::attempt $attempt of the parallel clones coalesced no requests"
	done
	[ -n "$coalesced" ] || fail "parallel clones: no request was served by another request's update in 3 attempts"

	step "4. Fetch into an existing clone"
	local clone="$WORK/p$coalesced.1" refspecs=('+refs/heads/*:refs/remotes/origin/*')
	if [ -n "${PR_NUMBER:-}" ]; then
		refspecs+=("+refs/pull/$PR_NUMBER/head:refs/e2e/pr-head")
	else
		echo "Not a pull request: not checking a pull request's head"
	fi
	mark_log
	snapshot "$WORK/s4.before"
	with_token timeout 300 git -C "$clone" fetch --quiet --prune --tags --unshallow origin "${refspecs[@]}" ||
		fail "fetch into an existing clone through the proxy failed"
	snapshot "$WORK/s4.after"
	expect_log 1 "Updating cache git of '$url_re'$" "fetch"
	expect_log 1 "Succeeded in [0-9]+ seconds" "fetch"
	expect_log 0 "Starting cache git clone|Failed in|Responding 5" "fetch"
	show_step_log
	[ "$(git -C "$clone" rev-parse --is-shallow-repository)" = false ] || fail "fetch: the clone is still shallow"
	expect_upstream "fetch" "$clone" fetch "$WORK/s4.before" "$WORK/s4.after"

	# Follows the repository's visibility: GitHub asks an anonymous request for
	# credentials if the repository is private or internal, and serves it if
	# it is public. The proxy must answer the same way.
	step "5. Anonymous requests"
	local github_status
	github_status=$(curl -s -o /dev/null -w '%{http_code}' --max-time 60 -A git/e2e \
		"$UPSTREAM/info/refs?service=git-upload-pack" || true)
	mark_log
	case "$github_status" in
	401)
		echo "GitHub answers anonymous info/refs with 401: expecting the proxy to ask for credentials"
		n=$(http_status "$WORK/anon.headers")
		[ "$n" = 401 ] || fail "anonymous info/refs: expected 401, got $n"
		grep -qiE '^www-authenticate: *basic' "$WORK/anon.headers" ||
			fail "anonymous info/refs: 401 without WWW-Authenticate: Basic"
		expect_log 1 "gitproxy: upstream asked for credentials$" "anonymous info/refs"
		expect_log 1 "Failed in [0-9]+ seconds, Requesting WWW-Authenticate$" "anonymous info/refs"
		rc=0
		timeout 120 git clone --quiet "$PROXY" "$WORK/anon" >"$WORK/anon.out" 2>&1 || rc=$?
		cat "$WORK/anon.out"
		[ "$rc" -ne 0 ] || fail "anonymous clone succeeded"
		[ "$rc" -ne 124 ] || fail "anonymous clone timed out"
		[ ! -e "$WORK/anon" ] || fail "anonymous clone left $WORK/anon behind"
		expect_log 2 "gitproxy: upstream asked for credentials$" "anonymous clone"
		expect_log 2 "Failed in [0-9]+ seconds, Requesting WWW-Authenticate$" "anonymous clone"
		expect_log 0 "Succeeded in|Skipped update|Responding 5" "anonymous requests"
		;;
	200)
		echo "GitHub answers anonymous info/refs with 200: expecting the proxy to serve it"
		n=$(http_status "$WORK/anon.headers")
		[ "$n" = 200 ] || fail "anonymous info/refs: expected 200, got $n"
		snapshot "$WORK/s5.before"
		timeout 300 git clone --quiet "$PROXY" "$WORK/anon" || fail "anonymous clone through the proxy failed"
		snapshot "$WORK/s5.after"
		expect_log 2 "Updating cache git of '$url_re'$|Skipped update of '$url_re'" "anonymous requests"
		expect_log 0 "Requesting WWW-Authenticate|Failed in|Responding 5" "anonymous requests"
		expect_upstream "anonymous clone" "$WORK/anon" refs "$WORK/s5.before" "$WORK/s5.after"
		;;
	*)
		fail "anonymous info/refs directly against GitHub: expected 401 or 200, got $github_status"
		;;
	esac
	show_step_log

	# GitHub refuses a bad token whatever the repository's visibility.
	step "6. A bad token"
	local bad
	bad=$(printf 'x-access-token:gho_%s' 0e2eNotARealToken0000000000000000000 | base64 -w0)
	mark_log
	n=$(http_status "$WORK/bad.headers" -H "Authorization: Basic $bad")
	[ "$n" = 403 ] || fail "info/refs with a bad token: expected 403, got $n"
	expect_log 1 "Failed in [0-9]+ seconds$" "bad token"
	expect_log 0 "Succeeded in|Skipped update|Requesting WWW-Authenticate|Responding 5" "bad token"
	show_step_log

	# Requests keep coming while the server restarts: those running finish, and
	# the rest wait for the new one.
	step "7. A restart under load"
	if systemctl is-active --quiet gitproxy.socket; then
		local pid
		pid=$(systemctl show -p MainPID --value gitproxy.service)
		pids=()
		for i in $(seq "$PARALLEL"); do
			with_token timeout 300 git clone --quiet "$PROXY" "$WORK/r$i" &
			pids+=("$!")
			sleep 0.2
		done
		sudo systemctl restart gitproxy.service
		for i in $(seq "$PARALLEL"); do
			wait "${pids[$((i - 1))]}" || fail "clone $i of $PARALLEL failed during a restart"
		done
		[ "$(systemctl show -p MainPID --value gitproxy.service)" != "$pid" ] || fail "the server did not restart"
		[ "$(curl -sS "http://127.0.0.1:$PORT/healthz")" = ok ] || fail "the health check fails after a restart"
	else
		echo "No server to restart under fcgiwrap"
	fi

	step "8. No credentials in the cache"
	# The patterns go on stdin: sudo logs its command line.
	if printf '%s\n' "$GITHUB_TOKEN" "$AUTH" | sudo grep -rqF -f - "$CACHE_ROOT"; then
		fail "the token is stored under $CACHE_ROOT"
	fi
	if sudo -u "$WEB_USER" -H git -C / --git-dir="$MIRROR" config --get-all http.extraheader; then
		fail "the mirror's config has an http.extraheader"
	fi

	echo
	echo "All checks passed"
}

dump() {
	set +e
	if [ -n "${GITHUB_TOKEN:-}" ]; then
		echo "::add-mask::$(printf 'x-access-token:%s' "$GITHUB_TOKEN" | base64 -w0)"
	fi
	echo "::group::Handler log (journalctl -t gitproxy)"
	journal
	echo "::endgroup::"
	echo "::group::nginx error log"
	sudo cat /var/log/nginx/error.log
	echo "::endgroup::"
	echo "::group::nginx access log"
	sudo cat /var/log/nginx/access.log
	echo "::endgroup::"
	echo "::group::Service status"
	systemctl status --no-pager gitproxy.socket gitproxy.service fcgiwrap.socket fcgiwrap.service nginx.service
	sudo journalctl --no-pager -o short-precise -u gitproxy.socket -u gitproxy.service \
		-u fcgiwrap.socket -u fcgiwrap.service -u nginx.service
	echo "::endgroup::"
	echo "::group::Cache root"
	sudo ls -laR "$CACHE_ROOT" | head -n 200
	echo "::endgroup::"
	return 0
}

case "${1:-}" in
setup)
	case "$#:${2:-}" in
	3:server | 3:fcgiwrap) setup "$2" "$3" ;;
	*) fail "usage: $0 setup <server|fcgiwrap> <binary>" ;;
	esac
	;;
test) run_test ;;
dump) dump ;;
*) fail "usage: $0 setup <server|fcgiwrap> <binary> | test | dump" ;;
esac
