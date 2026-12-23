# gitproxy

gitproxy is a caching proxy for git clones and fetches over HTTPS. It keeps a
bare mirror of each GitHub repository it is asked for and serves clones from
that mirror. For CI runners that clone the same repositories over and over,
each clone costs GitHub an incremental fetch into the mirror, or nothing when a
concurrent request's fetch already covers it, and the pack itself is built and
sent from the proxy.

Clients clone through the proxy by prefixing the upstream URL with the proxy's
address:

```sh
git clone https://<proxy>/github.com/<org>/<repo>
# or, for every GitHub URL:
git config --global url."https://<proxy>/github.com/".insteadOf https://github.com/
```

Clients send their GitHub credentials as they would to GitHub. The proxy hands
them to GitHub on each update and never stores them, and it answers a
client's `info/refs` request from the cache only after GitHub has accepted
that request with the client's credentials.

gitproxy is a single program, `git-cache-handler`, behind nginx. It runs as a
FastCGI server, or as a CGI program under fcgiwrap. It only reads from
upstream; pushes are not supported.

## How a request is handled

nginx passes the two requests of git's smart HTTP protocol, `info/refs` and
`git-upload-pack`, to `git-cache-handler`: to the running server, or to
fcgiwrap, which runs the program for each.

For `GET <proxy>/github.com/<org>/<repo>/info/refs` the handler:

1. Maps the path to the upstream URL `https://github.com/<org>/<repo>` and the
   mirror `<cache root>/github.com/<org>/<repo>`.
2. Takes an exclusive `flock(2)` on `<mirror>.lock`. If another request holds
   it and the mirror already exists as a git repository, the handler first checks the client's
   credentials (see below) and answers 401, 403 or 404 at once if upstream
   refuses them or has no such repository for them; the update it would wait
   for would be turned down the same way. Then it
   waits for the lock, up to 300 s counted from the request's arrival. If the
   wait runs out it answers 503. The requests queued behind one update thus
   check their credentials in parallel rather than one by one under the lock.
3. Brings the mirror up to date, passing the client's `Authorization` header
   to git through the environment (as `http.extraHeader`), never through argv
   or the mirror's config:
   * No mirror yet: `git clone --mirror`, with no time limit, since a cold
     clone of a large repository can take many minutes.
   * An update that started after this request arrived has already succeeded
     (recorded in `<mirror>.updated`): that update already covers this
     request, so the handler releases the lock and skips its own. It serves
     the request only if upstream accepts the client's credentials, using the
     check from before the lock wait if it passed, or else running one now.
   * Otherwise: re-asserts the mirror's remote config, then runs
     `git remote update --prune`, capped at 120 s (SIGTERM, then SIGKILL 10 s
     later).

   The credential check is a dry-run fetch of a ref pattern that matches
   nothing, capped at 30 s. It runs in a throwaway empty repository under
   `$TMPDIR` (`/tmp` if unset, as under fcgiwrap), never in the mirror, so it
   needs no lock.

   Every upstream transfer aborts if it stays below 1000 bytes/s for 60 s, so
   a hung connection does not hold the lock.
4. If the clone, update or credential check failed, answers as described
   under [Responses](#responses): 401, 403 or 404 only when upstream's output
   says it refused the credentials or has no such repository, and 503
   otherwise. Upstream git runs with `LC_ALL=C`, so that its messages are in
   English and can be classified, and with the handler itself as
   `GIT_ASKPASS`. When upstream answers 401 and git asks for credentials, the
   handler gives it none and writes `gitproxy: upstream asked for credentials`
   to git's output, so a credential request is recognized whatever git's
   wording. A mirror that is not a git repository, or whose config cannot be
   repaired, gets a 500.
5. Otherwise runs `git-http-backend`, which serves the request from the
   mirror.

A `git-upload-pack` request goes straight to `git-http-backend` without
contacting upstream. It is not authenticated by the handler: anyone who can
reach the proxy and knows a cached repository's path can fetch from it. Run
the proxy where only trusted clients can reach it.

Every git command runs with `pack.threads=2` and `pack.windowMemory=64m`, to
bound the memory that building or indexing a pack can take. The FastCGI server
also bounds how many `git-upload-pack` requests (`-max-serving`), and how many
clones and updates from upstream (`-max-updates`), run at once. A request that
waits 300 s for its turn gets a 503. For a clone or update, those 300 s include
the wait for the lock.

## Requirements

* Linux.
* git, including `git-http-backend` in `git --exec-path` (part of the `git`
  package on Debian/Ubuntu and RedHat/Fedora).
* nginx.
* systemd, for the units in [`systemd/`](systemd), or another way to keep the
  server running; or else fcgiwrap.
* A cache directory writable by the user the handler runs as. The systemd unit
  creates `/var/cache/gitproxy`.

## Installing

Each [release](https://github.com/nexthop-ai/gitproxy/releases/latest) has an
RPM, a Debian package and a bare binary for amd64 and arm64, and `SHA256SUMS`
to check them against. `gh attestation verify` also checks that this
repository's workflows built the file:

```sh
version=X.Y.Z
base=https://github.com/nexthop-ai/gitproxy/releases/download/v$version
# or .aarch64.rpm, or gitproxy_${version}_amd64.deb or _arm64.deb
file=gitproxy-$version-1.x86_64.rpm
curl -fsSLO "$base/$file"
curl -fsSLO "$base/SHA256SUMS"
sha256sum --check --ignore-missing SHA256SUMS
gh attestation verify "$file" --repo nexthop-ai/gitproxy   # optional
sudo dnf install "./$file"           # or apt install
sudo systemctl enable --now gitproxy.socket
```

The packages hold the binary, the systemd units, a settings file and, in the
RPM, the SELinux policy module. Installing one starts nothing. Upgrading keeps
the settings, and [restarts](#restarts) the server if it runs. If you installed
the units [without a package](#without-a-package) before, delete them from
`/etc/systemd/system`, where they override the package's, and run
`sudo systemctl daemon-reload`.

systemd listens on `/run/gitproxy/gitproxy.sock` and starts the server on the
first request. To change settings, put [flags](#settings) in
`/etc/sysconfig/gitproxy`, or `/etc/default/gitproxy` on Debian, and restart
`gitproxy.service`:

```sh
GITPROXY_FLAGS="-max-serving=16 -drain-delay=30s"
```

### Without a package

Download `git-cache-handler-linux-amd64` or `-arm64` the same way and install
it:

```sh
arch=amd64
sudo install -D -m 0755 "git-cache-handler-linux-$arch" /usr/bin/git-cache-handler
```

Or build it with Go 1.22 or newer:

```sh
go install github.com/nexthop-ai/gitproxy/cmd/git-cache-handler@latest
sudo install -m 0755 "$(go env GOPATH)/bin/git-cache-handler" /usr/bin/git-cache-handler
```

`git-cache-handler -version` prints the version.

Then, in a checkout of the same version's tag, install the units from
[`systemd/`](systemd). They run the server as `www-data`; on RedHat/Fedora
change that to `nginx` in both:

```sh
sudo install -m 0644 systemd/gitproxy.socket systemd/gitproxy.service /etc/systemd/system/
# RedHat/Fedora:
sudo sed -i s/www-data/nginx/ /etc/systemd/system/gitproxy.socket /etc/systemd/system/gitproxy.service
# With SELinux, let nginx connect to the server:
sudo semodule -i selinux/gitproxy.cil
sudo systemctl daemon-reload
sudo systemctl enable --now gitproxy.socket
```

A new binary takes effect with a restart of `gitproxy.service`. Without
systemd, `git-cache-handler -listen <path>` makes the socket itself, with mode
0660.

## nginx

An example configuration. Replace the server name and certificate paths:

```nginx
upstream gitproxy {
    server unix:/run/gitproxy/gitproxy.sock;
}

server {
    listen 443 ssl;
    server_name gitproxy.example.com;

    ssl_certificate     /etc/ssl/certs/gitproxy.example.com.crt;
    ssl_certificate_key /etc/ssl/private/gitproxy.example.com.key;
    ssl_protocols TLSv1.2 TLSv1.3;

    # The FastCGI server reads DOCUMENT_URI, which fastcgi_params sets.
    include fastcgi_params;
    fastcgi_param HTTP_AUTHORIZATION $http_authorization;
    # Used by fcgiwrap only.
    fastcgi_param SCRIPT_FILENAME /usr/bin/git-cache-handler;
    fastcgi_param PATH_INFO $uri;
    fastcgi_param GITPROXY_CACHE_ROOT /var/cache/gitproxy;

    location / {
        return 200;
    }

    # Health check of the handler, not just of nginx.
    location = /healthz {
        fastcgi_pass gitproxy;
        fastcgi_read_timeout 5;
    }

    location ~ .*/(?:info/refs|git-upload-pack)$ {
        # Must exceed the 300 s lock wait plus the 120 s update cap, or nginx
        # gives up first with a 504.
        fastcgi_read_timeout 500;
        fastcgi_send_timeout 500;

        # A clone's upload-pack POST carries one ~50 byte "want" line per ref,
        # so a repository with ~20k refs needs ~1 MiB and trips nginx's 1m
        # default with a 413. Bounded rather than 0: nginx spools the body to
        # disk, and upload-pack requests are not authenticated.
        client_max_body_size 64m;

        fastcgi_buffers 32 256k;
        fastcgi_buffer_size 512k;

        fastcgi_pass gitproxy;
        fastcgi_intercept_errors on;
    }
}
```

nginx ignores the `fastcgi_param` lines of the server block in a location that
has any of its own.

The handler fetches from whatever host the first path segment names, from the
proxy's own network and with only the caller's credentials. If the proxy can
reach hosts its clients should not, such as internal git servers or services
that trust the proxy's address, restrict the location to the hosts it should
serve, for example
`location ~ ^/github\.com/[^/]+/[^/]+/(?:info/refs|git-upload-pack)$`.

Don't set `fastcgi_keep_conn`: an idle connection counts as a running request
when the server [restarts](#restarts).

With SELinux enforcing, nginx (`httpd_t`) can connect to the server or to
fcgiwrap only if a policy module allows it. [`selinux/gitproxy.cil`](selinux/gitproxy.cil),
which the RPM installs, allows both.

### fcgiwrap

fcgiwrap runs the same binary for each request, with no server to keep
running. To use it, change only the socket in the `upstream` block and reload
nginx.

On a new host, where the server never ran, create the cache directory too:
`sudo install -d -o www-data -g www-data -m 0750 /var/cache/gitproxy`, or with
`nginx` for both on RedHat/Fedora.

```nginx
upstream gitproxy {
    # RedHat/Fedora: unix:/run/fcgiwrap/fcgiwrap-nginx.sock
    server unix:/var/run/fcgiwrap.socket;
}
```

`GITPROXY_CACHE_ROOT` then names the cache root; without it, that is
`/var/www/git-cache`. fcgiwrap serves as many requests at once as it has
processes (`-c`).

Both ways lock and update the mirrors alike, so they can share a cache root,
even at the same time, if they run as the same user.

### Moving from fcgiwrap to the server

1. Install the package, or the binary and the units, as [above](#installing), but don't enable
   the socket yet. Keep fcgiwrap installed.
2. Switch nginx to the configuration above with fcgiwrap's socket in the
   `upstream` block.
3. Move the mirrors, or every repository is cloned from upstream again on its
   first request. Requests fail in between, and fcgiwrap has to stop so that
   nothing writes to them:

   ```sh
   # RedHat/Fedora: fcgiwrap@nginx.socket fcgiwrap@nginx.service
   fcgiwrap="fcgiwrap.socket fcgiwrap.service"
   sudo systemctl stop nginx $fcgiwrap
   sudo mv -T /var/www/git-cache /var/cache/gitproxy
   sudo systemctl start ${fcgiwrap% *} nginx
   ```
4. `sudo systemctl enable --now gitproxy.socket`, put
   `/run/gitproxy/gitproxy.sock` in the `upstream` block and reload nginx.

To go back, put fcgiwrap's socket in the `upstream` block again and reload
nginx.

## Health check

`/healthz` answers 200 if the handler runs and can write to the cache root,
and 503 if not, or during the server's `-drain-delay`. nginx answers 502 or 504
if the handler doesn't, as while a stopping server finishes its requests. The
check leaves upstream out, so that an outage there doesn't take every proxy
behind a load balancer out of service.

## Restarts

On SIGTERM, as from `systemctl restart gitproxy.service`, the server:

1. Fails `/healthz`, but still takes requests for `-drain-delay`. Behind a load
   balancer or a virtual IP, set it to longer than it takes to notice the
   failure and move traffic away. The default is 0.
2. Stops taking requests and gives those running `-drain-timeout` to finish.
   New ones wait on systemd's socket for the next server.
3. Ends what still runs. A clone or update cut short gets a 503 and starts
   over with the next request.

If the two settings add up to more than 100 s, raise `TimeoutStopSec` in
`gitproxy.service` to match, or systemd kills the server first.

## Settings

fcgiwrap runs the handler without arguments, so it uses the defaults, and the
cache root from `GITPROXY_CACHE_ROOT`.

| Setting | Default | Flag |
|---|---|---|
| Cache root | `$GITPROXY_CACHE_ROOT`, or `/var/www/git-cache` if unset; the systemd unit sets `/var/cache/gitproxy` | `-cache-root` |
| Lock wait | 300 s | `-lock-wait` |
| Update cap (existing mirror) | 120 s | `-update-timeout` |
| SIGKILL after the update cap | 10 s | `-update-kill-after` |
| Credential check cap | 30 s, SIGKILL 5 s later | `-probe-timeout` |
| Stall abort | below 1000 bytes/s for 60 s | `-low-speed-time` (seconds) |
| Syslog socket | `/dev/log` | `-syslog-socket` |
| FastCGI socket | none: handle one CGI request | `-listen` (a path, or `systemd` for a socket from systemd) |
| `git-upload-pack` requests served at once, and credential checks run at once (server only) | 32 | `-max-serving` |
| Clones and updates from upstream run at once (server only) | 32 | `-max-updates` |
| Failing health checks before a shutdown (server only) | 0 | `-drain-delay` |
| Letting requests finish in a shutdown (server only) | 60 s | `-drain-timeout` |
| Pack limits | `pack.threads=2`, `pack.windowMemory=64m` | none |
| `Retry-After` on 503 | 30 s | none |

Each `git-upload-pack` request can take 128 MiB for its delta search on top of
the objects it reads, so size `-max-serving` by the host's memory. Two per CPU
is a good start. Clones and updates take memory on top of that, so lower
`-max-updates` too on a small host. Clones have no time cap: while slow ones
hold every slot, `info/refs` requests for other repositories wait, cached or not.

The systemd unit sandboxes the server: apart from temporary files, it can write
only to `/var/cache/gitproxy`. To keep the mirrors on another disk, mount it
there; symbolic links, there or inside, don't work. To use another path, create
the directory, owned by the server's user and not under `/home`, `/root` or a
temporary directory. Set `-cache-root` to it, and allow it with
`sudo systemctl edit gitproxy.service`:

```ini
[Service]
ReadWritePaths=/srv/gitproxy
```

The cache root also holds `<mirror>.lock` and `<mirror>.updated` next to each
mirror.

## Responses

For an `info/refs` request the handler answers with one of these, or hands the
request to `git-http-backend`:

* 503 with `Retry-After: 30`: transient (upstream stalled, unreachable or
  failing in a way not recognized, an update capped or killed, a long lock
  wait), or an internal error such as a failed lock, a failed
  credential-check setup or a local git command in the mirror that could not
  run (failed to start or was killed). Also a server at its `-max-serving`
  or `-max-updates` limit, or shutting down. Retry later.
* 500: the mirror is broken (the cache path is not a git repository, or its
  config could not be repaired) and needs an operator.
* 401: send credentials. Also the answer to a request without credentials for
  a repository upstream does not show, so git retries with stored ones.
* 403: upstream refused the credentials.
* 404: upstream has no such repository, or none these credentials can see.

Only upstream output that positively says it refused the credentials or has
no such repository gets a 4xx. Anything else a client sees, such as nginx's
502 or 504 or a connection dropped mid-pack, does not come from the handler.

## Logging

The handler logs to syslog (`daemon.info`, tag `gitproxy`), one
message per line, along with the output of every upstream git command but a
passing credential check that the request's own update made moot. The lines of
one request carry the same id after the tag: the pid under fcgiwrap, and
`<pid>.<request number>` for the server. `journalctl` displays only the pid,
but `journalctl SYSLOG_PID=<id>` finds a request's lines, and `-o json` shows
the id. The lines to look for:

* `Starting cache git clone of '<url>'` and `Updating cache git of '<url>'`
* `Succeeded in N seconds, refs A -> B`: a ref count that stays the same for
  weeks while upstream moves points at a frozen mirror.
* `Skipped update of '<url>': an update that started N ms after this request arrived succeeded`,
  with ` (credentials checked before waiting for the lock)` appended when it
  reused a passing credential check from before the lock wait
* `Refused before waiting for the lock of '<url>': <why>`, where why is
  `upstream refused the credentials` or `repository not found upstream`,
  followed by the usual `Failed in N seconds` line
* `Credential check before waiting for the lock of '<url>' failed: <reason>, waiting anyway`,
  followed by the check's output, when that check failed without a refusal
  or not-found. The reason is `credential check exceeded the 30s cap`,
  `killed by signal N`, `upstream stalled or timed out`,
  `upstream fetch failed` or
  `could not set up the credential check (<error>)`. Not a failed request:
  it still waits, then updates or checks again.
* `gitproxy: upstream asked for credentials`, in the output of an upstream git
  command: upstream answered 401 and git asked for credentials
* `Failed in N seconds, Requesting WWW-Authenticate` (401) and
  `Failed in N seconds` (403) when upstream refused the credentials
* `Failed in N seconds: repository not found upstream` (404, or 401 without
  credentials)
* `Failed in N seconds: <reason> (rc=N)` for a 503, where the reason is
  `update exceeded the 120s cap`, `credential check exceeded the 30s cap`,
  `killed by signal N`, `upstream stalled or timed out` or
  `upstream fetch failed`, and
  `Failed in N seconds: could not set up the credential check (<error>)`
* `Responding 503 for '<url>': <reason>` and
  `Responding 500 for '<url>': <reason>`
* `Failed to acquire lock for <lock file> within 300 seconds`
* `Waited N ms to serve '<url>'` and
  `Waited N ms to check the credentials for '<url>'`: the server was at its
  `-max-serving` limit. A request that gets no turn to be served logs
  `Responding 503 for '<url>': too many requests`.
* `Waited N ms to update '<url>'`: the server was at its `-max-updates` limit.
  A request that gets no turn logs
  `Responding 503 for '<url>': too many clones and updates`.
* `Cache path '<path>' is not a git repository, refusing to serve`: typically
  a clone that was killed part-way. Remove the directory to let the next
  request clone again.
* `Repairing <key> of '<path>' (was '<old>', now '<new>')`
* `Refusing to serve '<url>': mirror config could not be repaired`
* `Could not run git in '<path>': <error>`: a local git command in the mirror
  failed to start or was killed by a signal, e.g. the OOM killer. Says
  nothing about the mirror itself; the request gets a 503.
* `Removed N tmp_pack files ...` and `Skipped removing tmp_pack files: gc (pid N) is running`

Errors in the handler itself go to stderr as `git-cache-handler: ...`: the
server's are in the journal of `gitproxy.service`, and fcgiwrap passes them to
nginx's error log.

## Building and testing

```sh
go build ./cmd/git-cache-handler
go test ./...
GITPROXY_TEST_MODE=fastcgi go test ./...
```

The end-to-end tests run the handler as a CGI process, or as a FastCGI server
with `GITPROXY_TEST_MODE=fastcgi`, against a local bare upstream with real git,
`git-http-backend` and `flock(2)`. They need Linux, bash, git with `git-http-backend` in `git --exec-path`, and git at
`/usr/bin/git`; they skip themselves when those are missing, and `-short`
skips them too. `go test -race ./...` needs cgo and a C compiler. CI runs
`gofmt`, `go vet` and `go test -race` on the minimum Go version from `go.mod`
and on the latest stable release, and fails if any test skips.

CI also runs the handler as deployed, behind nginx on an Ubuntu runner, once
as the server and once under fcgiwrap, and clones and fetches this repository
from GitHub through it with the workflow's token: a cold clone, an update, parallel clones that share an
update, a fetch, and requests without credentials or with a bad token. It
checks the responses, the refs against GitHub's and the handler's syslog
lines. See `.github/scripts/e2e.sh`.

`.github/scripts/lint.sh` runs the linters, the license header check and a scan
for secrets as CI does. It needs a current Go and shellcheck, and gets the
other tools at the versions in `tools/`. CI also runs `govulncheck`, which
reports known vulnerabilities in the Go standard library.

## Releasing

Push a tag:

```sh
git tag vX.Y.Z
git push origin vX.Y.Z
```

The tag must be on `main`. One with a suffix, such as `vX.Y.Z-rc1`, makes a
prerelease. The release workflow runs the tests, builds static `linux/amd64` and
`linux/arm64` binaries with the version set to the tag, packages them as RPMs
and Debian packages, and publishes a GitHub release with all of them and
`SHA256SUMS`. It signs a build provenance attestation for each file. A known
vulnerability in the Go standard library that the program's code can reach
stops it.

`packaging/build.sh <version>` builds the same files in `dist/`. It needs Go,
Bazel and `rpmbuild`. Bazel only makes the packages; `go build` needs none of
it.

## License

Apache License 2.0; see [LICENSE](LICENSE).
