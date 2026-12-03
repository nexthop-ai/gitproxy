package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type result int

const (
	resultServe       result = iota // serve the request from the mirror
	resultDenied                    // a 401, 403 or 404 response has been written
	resultUnavailable               // answer 503: worth retrying later
	resultBroken                    // answer 500: the mirror needs an operator
)

// operation clones or updates one mirror. It runs under the per-repo lock,
// which also serializes the stamp file.
type operation struct {
	cfg     config
	repo    repo
	log     *syslogWriter
	w       io.Writer
	auth    string // the caller's Authorization header
	arrival int64  // epoch ns at which the request arrived, before it queued for the lock
	lock    *os.File
}

// run updates the mirror, or skips that if another request's update covers
// this one. early is the credential check run before waiting for the lock, if
// any; an update makes it moot. For a 503 or 500 it also returns the reason
// to give.
func (o *operation) run(early *probeResult) (result, string) {
	start := time.Now()
	refsBefore := 0
	var rc int
	var out string
	// Describes the wall-clock cap of the upstream command that ran, if it
	// had one.
	var capped string
	// Set if that cap fired.
	var timedOut bool
	// Set once a fetch into the existing mirror has run under the lock.
	fetched := false

	if !isDir(o.repo.path) {
		o.log.Printf("Starting cache git clone of '%s'", o.repo.url)
		// No wall-clock cap: a cold mirror of a large repo can take over 10
		// minutes.
		fetchStart := time.Now().UnixNano()
		out, rc, _ = o.upstream(0, 0, o.withLowSpeed("clone", "--quiet", "--mirror", o.repo.url, o.repo.path)...)
		if rc == 0 {
			o.markUpdated(fetchStart)
		}
	} else if err := o.gitRepo(nil, nil, "rev-parse", "--git-dir"); err != nil && !exited(err) {
		// Only rev-parse's own exit status says the path is not a repository.
		// A failed start (fork's EAGAIN) or a signal (the OOM killer) does not.
		return o.gitUnrun(err)
	} else if err != nil {
		// Typically a clone that was killed part-way. Left alone deliberately:
		// this path comes from the request URL, so reclaiming it automatically
		// is not something to do unattended. Remove it by hand to let the
		// clone restart.
		o.log.Printf("Cache path '%s' is not a git repository, refusing to serve", o.repo.path)
		return resultBroken, "cache path is not a git repository"
	} else if stamp, ok := o.updatedSinceArrival(); ok {
		return o.skip(stamp, early)
	} else {
		// A token persisted in the mirror config would shadow the one passed
		// via env, so none may be left there.
		_ = o.gitRepo(nil, nil, "config", "--local", "--unset-all", "http.extraheader")

		rc = 0
		for _, kv := range [][2]string{
			{"remote.origin.url", o.repo.url},
			{"remote.origin.fetch", "+refs/*:refs/*"},
			{"remote.origin.mirror", "true"},
		} {
			ok, err := o.ensureConfig(kv[0], kv[1])
			if err != nil {
				return o.gitUnrun(err)
			}
			if !ok {
				rc = 1
			}
		}

		refsBefore = o.countRefs()

		if rc == 0 {
			o.log.Printf("Updating cache git of '%s'", o.repo.url)
			// A mirror without refs is typically a clone killed by SIGKILL,
			// which skips git's cleanup. Its update is a cold fetch of the
			// whole repo, so it is left uncapped like a clone; capped, it
			// would die on every attempt.
			var limit, killAfter time.Duration
			if refsBefore > 0 {
				capped = fmt.Sprintf("update exceeded the %ds cap", int(o.cfg.updateTimeout/time.Second))
				limit, killAfter = o.cfg.updateTimeout, o.cfg.updateKillAfter
			}
			o.removePartialPacks("left by an earlier fetch")
			fetched = true
			// --prune: clone --mirror does not enable pruning, so without it
			// every ref ever deleted upstream (merge-queue, bot and stale
			// branches) piles up here forever and gets advertised to, and
			// requested by, every clone.
			fetchStart := time.Now().UnixNano()
			out, rc, timedOut = o.upstream(limit, killAfter,
				o.withLowSpeed(o.inMirror("remote", "update", "--prune")...)...)
			if rc == 0 {
				o.markUpdated(fetchStart)
			}
		} else {
			o.log.Printf("Refusing to serve '%s': mirror config could not be repaired", o.repo.url)
			return resultBroken, "mirror config could not be repaired"
		}
	}

	secs := time.Now().Unix() - start.Unix()

	if rc != 0 {
		// A cap kill, a stall abort or a dropped connection mid-pack all
		// leave a partial pack. A failed clone needs no cleanup: git removes
		// its directory.
		if fetched {
			o.removePartialPacks("left by the failed fetch")
		}
		return o.fail(secs, rc, timedOut, out, capped)
	}

	// Ref counts make a silently-frozen mirror greppable: a cache reporting
	// the same count for weeks while upstream moves is otherwise invisible.
	o.log.Printf("Succeeded in %d seconds, refs %d -> %d", secs, refsBefore, o.countRefs())
	return resultServe, ""
}

// skip serves a request whose update another one already covered, provided
// upstream accepts the caller's credentials. The check touches neither the
// mirror nor the stamp, so the lock is let go first: the requests queued
// behind this one need not wait for it.
func (o *operation) skip(stamp int64, early *probeResult) (result, string) {
	o.lock.Close()
	var p probeResult
	how := ""
	// Reuse only a check from before the wait that passed. A refusal was
	// answered then, and any other failure may have passed by now.
	if early != nil && early.rc == 0 {
		p = *early
		how = " (credentials checked before waiting for the lock)"
	} else {
		p = o.probe()
	}
	o.logProbe(p)
	if p.rc == 0 {
		o.log.Printf("Skipped update of '%s': an update that started %d ms after this request arrived succeeded%s",
			o.repo.url, (stamp-o.arrival)/1000000, how)
		return resultServe, ""
	}
	return o.probeFailed(p)
}

// verdict is how a failed upstream command is answered. Only output that
// positively says upstream turned the request down gets a 403 or 404, which
// clients must not retry; anything else gets a 503 and Retry-After, or a 401
// without credentials.
type verdict int

const (
	verdictStalled      verdict = iota // 503: capped, killed, or upstream unavailable
	verdictNotFound                    // 401 without credentials, 404 with
	verdictRefused                     // 401 without credentials, 403 with
	verdictFailed                      // 503: a failure not recognized, with credentials
	verdictUnrecognized                // 401: a failure not recognized, without credentials
)

// classify says how to answer an upstream command that ended with rc. For a
// 503 it also returns the cause to log.
func classify(rc int, timedOut bool, out, capped string) (verdict, string) {
	// Decided by whether the deadline fired, not by rc: a command the OOM
	// killer took down mid-cap ends with rcKilled too.
	if timedOut {
		return verdictStalled, capped
	}
	// Any other death by signal came from outside, e.g. the OOM killer.
	if rc > 128 {
		return verdictStalled, fmt.Sprintf("killed by signal %d", rc-128)
	}
	if upstreamUnavailable(out) {
		return verdictStalled, "upstream stalled or timed out"
	}
	if notFoundRE.MatchString(out) {
		return verdictNotFound, ""
	}
	if refusedRE.MatchString(out) {
		return verdictRefused, ""
	}
	return verdictFailed, "upstream fetch failed"
}

// classify is the package's classify, except that a request without
// credentials that failed in a way not recognized is asked for them: that
// costs a client with stored credentials one round trip, while a 503 for a
// message classify fails to match would lock anonymous clients out of
// private repositories.
func (o *operation) classify(rc int, timedOut bool, out, capped string) (verdict, string) {
	v, cause := classify(rc, timedOut, out, capped)
	if v == verdictFailed && o.auth == "" {
		return verdictUnrecognized, "unrecognized upstream failure without credentials"
	}
	return v, cause
}

// fail logs a failed upstream command and, if upstream turned the request
// down or a request without credentials failed in a way not recognized,
// writes the 401, 403 or 404. For a 503 it returns the reason to give.
func (o *operation) fail(secs int64, rc int, timedOut bool, out, capped string) (result, string) {
	v, cause := o.classify(rc, timedOut, out, capped)
	switch v {
	case verdictStalled:
		o.log.Printf("Failed in %d seconds: %s (rc=%d)", secs, cause, rc)
		return resultUnavailable, "upstream fetch stalled or timed out"
	case verdictFailed:
		o.log.Printf("Failed in %d seconds: %s (rc=%d)", secs, cause, rc)
		return resultUnavailable, "upstream fetch failed"
	case verdictUnrecognized:
		writeUnauthorized(o.w)
		o.log.Printf("Failed in %d seconds, Requesting WWW-Authenticate after an unrecognized upstream failure (rc=%d)", secs, rc)
		return resultDenied, ""
	}
	// Without credentials, a 401 lets git retry with those it has stored.
	switch {
	case v == verdictNotFound:
		if o.auth == "" {
			writeUnauthorized(o.w)
		} else {
			writeNotFound(o.w)
		}
		o.log.Printf("Failed in %d seconds: repository not found upstream", secs)
	case o.auth == "":
		writeUnauthorized(o.w)
		o.log.Printf("Failed in %d seconds, Requesting WWW-Authenticate", secs)
	default:
		writeForbidden(o.w)
		o.log.Printf("Failed in %d seconds", secs)
	}
	return resultDenied, ""
}

var unavailableRE = regexp.MustCompile(
	`Operation too slow|Recv failure|Failed to connect|Could not resolve host` +
		`|transfer closed|Transferred a partial file|early EOF|unexpected disconnect` +
		`|curl 92|not closed cleanly|returned error: 5[0-9][0-9]`)

// git's message for an upstream 404. GitHub answers a private repository the
// credentials can't see with one too.
var notFoundRE = regexp.MustCompile(`fatal: repository '[^']*' not found`)

// git's messages for an upstream 401, after which it asks for credentials it
// has no way to get or gives up on those it sent, and for a 401 or 403 it
// reports as is.
var refusedRE = regexp.MustCompile(
	`could not read Username|could not read Password|Authentication failed for` +
		`|The requested URL returned error: 40[13]`)

// upstreamUnavailable reports whether the output of a failed upstream command
// means upstream is unavailable rather than that it refused the credentials:
// a stall abort, a connection that drops or closes mid-response (reset HTTP/2
// streams included), an unreachable host or an upstream 5xx.
func upstreamUnavailable(out string) bool {
	return unavailableRE.MatchString(out)
}

// removePartialPacks deletes the tmp_pack_* files that fetches leave behind,
// which git only removes in a gc two weeks later. It runs before an update,
// for those of a fetch killed along with its handler (e.g. a clone killed by
// SIGKILL), and after a failed fetch, for its own; why says which in the log.
// Safe under the per-repo lock: git-http-backend's upload-pack, which serves
// without the lock, never writes into the repo. `remote update` can start a
// gc --auto that daemonizes and outlives the lock, though, and its
// pack-objects renames a tmp_pack_* only when done, so they are left alone
// while that gc runs.
func (o *operation) removePartialPacks(why string) {
	if pid, ok := o.gcRunning(); ok {
		o.log.Printf("Skipped removing tmp_pack files: gc (pid %d) is running", pid)
		return
	}
	dir := filepath.Join(o.repo.path, "objects", "pack")
	entries, _ := os.ReadDir(dir)
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "tmp_pack_") && os.Remove(filepath.Join(dir, e.Name())) == nil {
			n++
		}
	}
	if n > 0 {
		o.log.Printf("Removed %d tmp_pack files %s", n, why)
	}
}

// gcRunning returns the pid in the mirror's gc.pid ("<pid> <hostname>") if
// that process is alive. A stale file whose pid was reused only means a
// cleanup is skipped.
func (o *operation) gcRunning() (int, bool) {
	b, err := os.ReadFile(filepath.Join(o.repo.path, "gc.pid"))
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, syscall.Kill(pid, 0) == nil
}

// updatedSinceArrival returns the stamp if an update that started after this
// request arrived has succeeded: that fetch already reflects upstream as of
// the arrival, so this request need not run its own. Nanosecond stamps and a
// strict comparison mean a tie still updates.
func (o *operation) updatedSinceArrival() (int64, bool) {
	stamp, ok := readStamp(o.repo.stamp)
	if !ok || stamp <= o.arrival {
		return 0, false
	}
	// A stamp later than now means the clock stepped back since it was
	// written, so it can't be trusted. The update this falls through to
	// rewrites it.
	if stamp > time.Now().UnixNano() {
		o.log.Printf("Ignoring update stamp in the future (clock stepped back?)")
		return 0, false
	}
	return stamp, true
}

func (o *operation) markUpdated(ns int64) {
	if err := writeStamp(o.repo.stamp, ns); err != nil {
		os.Stderr.WriteString("git-cache-handler: " + err.Error() + "\n")
		o.log.Printf("Could not write %s", o.repo.stamp)
	}
}

// ensureConfig sets a mirror config key that is missing or wrong. A mirror
// that has lost its origin remote still answers `git remote update` with
// success while fetching nothing, so it serves stale refs indefinitely and the
// exit status alone never notices. Re-asserting the remote before every update
// lets the state self-correct, and every repair is logged.
//
// It reports whether the key holds want. A non-nil error means git could not
// be run, which says nothing about the config.
func (o *operation) ensureConfig(key, want string) (bool, error) {
	var buf bytes.Buffer
	// An unset key exits 1, which the repair below handles.
	if err := o.gitRepo(&buf, nil, "config", "--local", "--get", key); err != nil && !exited(err) {
		return false, err
	}
	have := strings.TrimRight(buf.String(), "\n")
	if have == want {
		return true, nil
	}
	shown := have
	if shown == "" {
		shown = "unset"
	}
	o.log.Printf("Repairing %s of '%s' (was '%s', now '%s')", key, o.repo.path, shown, want)
	err := o.gitRepo(os.Stderr, os.Stderr, "config", "--local", key, want)
	if err != nil && !exited(err) {
		return false, err
	}
	return err == nil, nil
}

// gitUnrun answers a local git command in the mirror that failed to start or
// was killed by a signal: a fault of the host, not of the mirror.
func (o *operation) gitUnrun(err error) (result, string) {
	o.log.Printf("Could not run git in '%s': %v", o.repo.path, err)
	return resultUnavailable, "could not run git in the mirror"
}

func (o *operation) countRefs() int {
	var buf bytes.Buffer
	_ = o.gitRepo(&buf, os.Stderr, "for-each-ref", "--format=%(refname)")
	return bytes.Count(buf.Bytes(), []byte("\n"))
}

func (o *operation) withLowSpeed(args ...string) []string {
	return append([]string{
		"-c", "http.lowSpeedLimit=" + strconv.Itoa(o.cfg.lowSpeedLimit),
		"-c", "http.lowSpeedTime=" + strconv.Itoa(o.cfg.lowSpeedTime),
	}, args...)
}

// inMirror prefixes args with the options that run git in the mirror.
func (o *operation) inMirror(args ...string) []string {
	return append(o.mirrorOpts(), args...)
}

// Cache repos are owned by the web user, but git still refuses to operate in
// a directory it considers "dubious" (uid change, a manual poke from another
// account). These are disposable caches, so trust the path explicitly rather
// than depending on a global safe.directory we don't manage.
func (o *operation) mirrorOpts() []string {
	return []string{"-c", "safe.directory=" + o.repo.path, "-C", o.repo.path}
}

// gitRepo runs a local git command in the mirror. Output not wanted is
// discarded; nothing goes to stdout, which carries the CGI response.
func (o *operation) gitRepo(stdout, stderr io.Writer, args ...string) error {
	cmd := exec.Command("git", o.inMirror(args...)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.ExtraFiles = o.inheritLock()
	return cmd.Run()
}

// upstream runs a git command that talks to upstream with the caller's
// credentials, under a cap unless limit is zero. Its combined output is logged
// and returned for classifying a failure, with its exit status as a shell
// reports it and whether the cap fired.
func (o *operation) upstream(limit, killAfter time.Duration, args ...string) (string, int, bool) {
	cmd := o.upstreamCmd(args...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.ExtraFiles = o.inheritLock()

	rc, timedOut, err := runCapped(cmd, limit, killAfter)
	if err != nil {
		buf.WriteString(err.Error())
	}
	out := strings.TrimRight(buf.String(), "\n")
	if out != "" {
		o.log.Lines(out)
	}
	return out, rc, timedOut
}

func (o *operation) upstreamCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	// classify matches git's English messages, so they must not be
	// translated. Appended last, this overrides an inherited LC_ALL.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if o.auth != "" {
		// Passes the caller's Authorization to GitHub without persisting it.
		// Env is readable only by this uid, unlike argv (via /proc) or the
		// repo config (on disk). For these commands this replaces the
		// pack-limit GIT_CONFIG_* entries.
		cmd.Env = append(cmd.Env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: "+o.auth)
	}
	return cmd
}

// inheritLock hands the lock to git, so a git process that outlives this one
// still keeps other requests off the mirror.
func (o *operation) inheritLock() []*os.File {
	if o.lock == nil {
		return nil
	}
	return []*os.File{o.lock}
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
