// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

// git-cache-handler is the CGI program behind gitproxy's nginx/fcgiwrap
// location. For an info/refs request it brings the bare mirror of the
// requested repository up to date under a per-repo lock; every request then
// ends in git-http-backend, which serves it from the mirror.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
)

type config struct {
	cacheRoot       string
	lockWait        time.Duration
	updateTimeout   time.Duration
	updateKillAfter time.Duration
	probeTimeout    time.Duration
	probeKillAfter  time.Duration
	lowSpeedLimit   int
	lowSpeedTime    int
	syslogSocket    string
	showVersion     bool
}

func defaultConfig() config {
	return config{
		cacheRoot: "/var/www/git-cache",
		// lockWait plus updateTimeout must stay under nginx's
		// fastcgi_read_timeout (500s), or nginx gives up first with a 504.
		lockWait: 300 * time.Second,
		// Hard cap on an update of an existing mirror (normally 1-12s). Every
		// waiter queues behind it.
		updateTimeout:   120 * time.Second,
		updateKillAfter: 10 * time.Second,
		// Cap on each upstream credential check.
		probeTimeout:   30 * time.Second,
		probeKillAfter: 5 * time.Second,
		// Abort a transfer that falls below 1000 B/s for a full minute. A hung
		// connection otherwise holds the repo lock until TCP gives up (10+
		// minutes). 60s, not less: while GitHub prepares a pack, upload-pack
		// sends only keepalives (~1 B/s), and a cold mirror clone can
		// legitimately sit there.
		lowSpeedLimit: 1000,
		lowSpeedTime:  60,
		syslogSocket:  "/dev/log",
	}
}

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// versionString is the version set at link time or, for a binary built by
// `go install ...@vX.Y.Z` without -ldflags, the module version Go recorded.
func versionString() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return version
}

// Search path for a CGI environment without PATH, as a shell would use.
const defaultPath = "/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin"

// askpassEnv set in the environment runs the program as git's askpass.
const askpassEnv = "GITPROXY_ASKPASS"

// askpassMarker is the line askpass writes to stderr.
const askpassMarker = "gitproxy: upstream asked for credentials" //nolint:gosec // Holds no credentials.

func main() {
	// Only upstreamCmd sets askpassEnv: a CGI request can't, and
	// git-http-backend never sees it.
	if os.Getenv(askpassEnv) != "" {
		os.Exit(askpass())
	}
	cfg, err := parseConfig(os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	if cfg.showVersion {
		fmt.Println(versionString())
		os.Exit(0)
	}
	os.Exit(run(cfg, os.Stdout))
}

// askpass runs as GIT_ASKPASS of the upstream git commands, which call it
// when upstream answers 401 and git needs credentials. How git words that
// failure differs between versions and settings, so the handler doubles as
// askpass to have git report it with a line of the handler's own. git passes
// askpass's stderr through to its own, where upstream() captures it. Nothing
// on stdout, and the failure, make git give up without credentials.
func askpass() int {
	fmt.Fprintln(os.Stderr, askpassMarker)
	return 1
}

// parseConfig applies flags to the defaults. fcgiwrap runs the program
// without arguments; the flags exist for tests.
func parseConfig(args []string) (config, error) {
	cfg := defaultConfig()
	fs := flag.NewFlagSet("git-cache-handler", flag.ContinueOnError)
	fs.StringVar(&cfg.cacheRoot, "cache-root", cfg.cacheRoot, "directory holding the mirrors")
	fs.DurationVar(&cfg.lockWait, "lock-wait", cfg.lockWait, "how long to wait for the per-repo lock")
	fs.DurationVar(&cfg.updateTimeout, "update-timeout", cfg.updateTimeout, "cap on updating an existing mirror")
	fs.DurationVar(&cfg.updateKillAfter, "update-kill-after", cfg.updateKillAfter, "SIGKILL this long after SIGTERM at the update cap")
	fs.DurationVar(&cfg.probeTimeout, "probe-timeout", cfg.probeTimeout, "cap on each upstream credential check")
	fs.IntVar(&cfg.lowSpeedTime, "low-speed-time", cfg.lowSpeedTime, "http.lowSpeedTime for upstream transfers, in seconds")
	fs.StringVar(&cfg.syslogSocket, "syslog-socket", cfg.syslogSocket, "local syslog socket")
	fs.BoolVar(&cfg.showVersion, "version", false, "print the version and exit")
	return cfg, fs.Parse(args)
}

// run handles one CGI request. It returns only if the request ends without
// git-http-backend, with the exit status to use.
func run(cfg config, stdout io.Writer) int {
	// fcgiwrap passes only the FastCGI params as the environment, which
	// normally leaves PATH unset.
	if _, ok := os.LookupEnv("PATH"); !ok {
		os.Setenv("PATH", defaultPath)
	}
	setPackLimits()

	log := openSyslog(cfg.syslogSocket)
	req := request{pathInfo: os.Getenv("PATH_INFO"), auth: os.Getenv("HTTP_AUTHORIZATION")}
	if isInfoRefs(req.pathInfo) {
		if !refresh(cfg, req, log, func(r reply) { r.writeCGI(stdout) }) {
			log.Close()
			return 1
		}
	}
	log.Close()
	return execBackend(cfg.cacheRoot)
}

// setPackLimits caps the memory of the pack-objects that git-http-backend
// forks per clone. CI checkouts are shallow, which defeats reachability
// bitmaps and forces a full delta search; with pack.windowMemory unset that
// can take ~1.9GiB RSS each, and a burst of them can OOM-kill the host.
// windowMemory is a PER THREAD budget, so the delta-search footprint is
// threads * windowMemory.
//
// This must be GIT_CONFIG_COUNT and not GIT_CONFIG: the latter is honoured
// only by the `git config` command, never by the config read path of
// git-http-backend or pack-objects. GIT_CONFIG_COUNT is inherited, so it
// reaches upload-pack and pack-objects too.
func setPackLimits() {
	os.Setenv("GIT_CONFIG_COUNT", "2")
	os.Setenv("GIT_CONFIG_KEY_0", "pack.threads")
	os.Setenv("GIT_CONFIG_VALUE_0", "2")
	os.Setenv("GIT_CONFIG_KEY_1", "pack.windowMemory")
	os.Setenv("GIT_CONFIG_VALUE_1", "64m")
}

// request is what the handler itself reads from a request.
type request struct {
	pathInfo string // e.g. /github.com/org/repo.git/info/refs
	auth     string // Authorization header, empty if none
}

// refresh brings the mirror up to date for an info/refs request. It reports
// whether to go on and serve the request; if not, it has sent a reply.
func refresh(cfg config, req request, log *syslogWriter, respond func(reply)) (serve bool) {
	r := newRepo(cfg.cacheRoot, req.pathInfo)
	// A 503 with Retry-After tells clients the proxy is busy and they can
	// back off, unlike an empty reply's ambiguous 502 or an auth failure's
	// 401/403.
	retryLater := func(reason string) {
		respond(unavailable(reason))
		log.Printf("Responding 503 for '%s': %s", r.url, reason)
	}
	// Unlike a 503, not worth retrying until someone fixes the mirror.
	broken := func(reason string) {
		respond(internalError(reason))
		log.Printf("Responding 500 for '%s': %s", r.url, reason)
	}
	// Without a CGI response nginx answers 502, which hides the cause.
	failed := func(err any) {
		fmt.Fprintf(os.Stderr, "git-cache-handler: %v\n", err)
		retryLater(fmt.Sprintf("cache operation failed (%v)", err))
	}
	defer func() {
		if p := recover(); p != nil {
			os.Stderr.Write(debug.Stack())
			failed(p)
			serve = false
		}
	}()

	if err := os.MkdirAll(parentDir(r.path), 0o777); err != nil {
		fmt.Fprintf(os.Stderr, "git-cache-handler: %v\n", err)
	}
	lock, err := openLock(r.lockFile)
	if err != nil {
		failed(err)
		return false
	}
	defer lock.Close()

	// Taken before waiting for the lock: an update that starts after this
	// moment is at least as fresh as one this request would run itself.
	// The lock wait needs the monotonic clock; stamps are wall-clock ns.
	arrivedAt := time.Now()
	arrival := arrivedAt.UnixNano()

	op := operation{
		cfg:     cfg,
		repo:    r,
		log:     log,
		respond: respond,
		auth:    req.auth,
		arrival: arrival,
	}

	locked, err := tryLock(lock)
	if err != nil {
		failed(err)
		return false
	}
	var early *probeResult
	if !locked {
		// Only a request that has to wait checks its credentials first. The
		// waiters queued behind an update then check theirs in parallel,
		// rather than one by one under the lock when they skip. The first
		// waiter behind an update that was already fetching when it arrived
		// runs its own update, which makes its check moot, so every contended
		// burst costs one upstream round trip more than it needs.
		if isDir(r.path) && op.gitRepo(nil, nil, "rev-parse", "--git-dir") == nil {
			p := op.probe()
			// The update would be refused the same way, so waiting gains nothing.
			if why := op.refusal(p); why != "" {
				log.Printf("Refused before waiting for the lock of '%s': %s", r.url, why)
				op.logProbe(p)
				op.probeFailed(p)
				return false
			}
			// Nothing else logs this check: an update makes it moot, and the
			// skip runs a fresh one.
			if p.rc != 0 {
				log.Printf("Credential check before waiting for the lock of '%s' failed: %s, waiting anyway",
					r.url, op.probeCause(p))
				op.logProbe(p)
			}
			early = &p
		}
		// Counted from arrival: the check comes out of the wait, so lockWait
		// plus updateTimeout still bounds the request for nginx.
		locked, err = lockWithTimeout(lock, cfg.lockWait-time.Since(arrivedAt))
		if err != nil {
			failed(err)
			return false
		}
		if !locked {
			log.Printf("Failed to acquire lock for %s within %d seconds", r.lockFile, int(cfg.lockWait/time.Second))
			retryLater("timed out waiting for another update of this repository")
			return false
		}
	}

	op.lock = lock
	res, reason := op.run(early)
	lock.Close()

	switch res {
	case resultServe:
		return true
	case resultUnavailable:
		retryLater(reason)
	case resultBroken:
		broken(reason)
	}
	return false
}

// execBackend replaces this process with git-http-backend, which implements
// the server side of git's smart HTTP protocol over the mirrors.
func execBackend(cacheRoot string) int {
	// git's exec path is where it installs git-http-backend and the programs
	// that git-http-backend runs: /usr/libexec/git-core on RedHat,
	// /usr/lib/git-core on Debian.
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-cache-handler: git --exec-path: %v\n", err)
		return 127
	}
	core := strings.TrimRight(string(out), "\n")

	os.Setenv("GIT_PROJECT_ROOT", cacheRoot)
	os.Setenv("GIT_HTTP_EXPORT_ALL", "1")
	os.Setenv("PATH", core+":"+os.Getenv("PATH"))

	backend := core + "/git-http-backend"
	err = syscall.Exec(backend, []string{backend}, os.Environ())
	fmt.Fprintf(os.Stderr, "git-cache-handler: exec %s: %v\n", backend, err)
	return 126
}
