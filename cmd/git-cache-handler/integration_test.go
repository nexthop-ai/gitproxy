// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

// End-to-end tests: the handler runs as a CGI process or, with
// GITPROXY_TEST_MODE=fastcgi, as a FastCGI server (this test binary,
// re-executed) against a local bare upstream, with real git, real
// git-http-backend and real flock. A stub `git` first on PATH can slow down
// or hang `remote update` or the credential probe, can leave a partial pack
// behind, can SIGKILL an update or a local git command in the mirror, can
// reword the fatal errors of upstream commands, and records updates,
// credential probes and the environment of upstream commands.
// The handler's TMPDIR, which holds the probes' scratch repos, is per fixture.

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const runAsHandler = "GIT_CACHE_HANDLER_TEST_MAIN"

func TestMain(m *testing.M) {
	// git runs this binary as askpass for a handler run in-process too.
	if os.Getenv(runAsHandler) != "" || os.Getenv(askpassEnv) != "" {
		os.Unsetenv(runAsHandler)
		main()
	}
	os.Exit(m.Run())
}

const stubGit = `#!/bin/bash
case " $* " in
  *" clone "*|*" update "*|*" --dry-run "*)
    if [ -n "$REWORD_FATAL" ]; then
      unset REWORD_FATAL
      "$0" "$@" 2>&1 | sed 's/^fatal: .*/fatal: reworded/'
      exit ${PIPESTATUS[0]}
    fi
    echo "${LC_ALL-unset} ${GIT_CONFIG_COUNT-unset} $*" >> "$STUB_OUT/upstream-env" ;;
esac
case "$*" in
  *" rev-parse --git-dir") [ -n "$KILL_REV_PARSE" ] && kill -KILL $$ ;;
  *" config --local --get "*) [ -n "$KILL_CONFIG_GET" ] && kill -KILL $$ ;;
  *" config --local remote."*) [ -n "$KILL_CONFIG_SET" ] && kill -KILL $$ ;;
esac
for a in "$@"; do
  if [ "$a" = update ]; then
    [ -n "$TMP_PACK" ] && : > "$TMP_PACK"
    [ -n "$KILL_UPDATE" ] && kill -KILL $$
    [ -n "$KILL_UPDATE_AFTER" ] && { sleep "$KILL_UPDATE_AFTER"; kill -KILL $$; }
    [ -n "$IGNORE_TERM" ] && trap '' TERM
    if [ -n "$HANG_UPDATE" ]; then echo $$ > "$STUB_OUT/hang.pid"; exec sleep 1000; fi
    [ -n "$SLOW_UPDATE" ] && sleep "$SLOW_UPDATE"
    echo update >> "$STUB_OUT/updates"
    echo update >> "$STUB_OUT/events"
  fi
  [ "$a" = --dry-run ] && [ -n "$KILL_PROBE_AFTER" ] && { sleep "$KILL_PROBE_AFTER"; kill -KILL $$; }
  if [ "$a" = --dry-run ] && [ -n "$HANG_PROBE" ]; then echo $$ > "$STUB_OUT/hang.pid"; exec sleep 1000; fi
  if [ "$a" = --dry-run ]; then
    echo probe >> "$STUB_OUT/probes"
    echo "$*" >> "$STUB_OUT/probe-args"
    [ -n "$SLOW_PROBE" ] && sleep "$SLOW_PROBE"
    "%[1]s" "$@"
    rc=$?
    echo probe-done >> "$STUB_OUT/events"
    exit $rc
  fi
  if [ "$a" = --exec-path ] && [ -n "$FAKE_EXEC_PATH" ]; then echo "$FAKE_EXEC_PATH"; exit 0; fi
done
exec "%[1]s" "$@"
`

type fixture struct {
	t         *testing.T
	dir       string
	cache     string
	work      string
	upstream  string
	gitconfig string
	stubOut   string
	stubDir   string
	tmp       string
	sink      *syslogSink
	flags     []string

	mu      sync.Mutex
	servers map[string]*testServer
}

func newFixture(t *testing.T, flags ...string) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("end-to-end test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	core, err := exec.Command(realGit, "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(string(core)), "git-http-backend")); err != nil {
		t.Skip("no git-http-backend")
	}

	dir := t.TempDir()
	f := &fixture{
		t:         t,
		dir:       dir,
		cache:     filepath.Join(dir, "cache"),
		work:      filepath.Join(dir, "work"),
		upstream:  filepath.Join(dir, "up", "o", "r.git"),
		gitconfig: filepath.Join(dir, "gitconfig"),
		stubOut:   filepath.Join(dir, "stub-out"),
		stubDir:   filepath.Join(dir, "stub"),
		tmp:       filepath.Join(dir, "tmp"),
		sink:      newSyslogSink(t),
		flags:     flags,
	}
	for _, d := range []string{f.cache, f.stubOut, f.stubDir, f.tmp} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.stubDir, "git"), []byte(fmt.Sprintf(stubGit, realGit)), 0o755); err != nil {
		t.Fatal(err)
	}
	f.setInsteadOf("file://" + dir + "/up/")

	f.git("init", "-q", "--bare", f.upstream)
	f.git("clone", "-q", f.upstream, f.work)
	f.commit("one")
	f.git("-C", f.upstream, "symbolic-ref", "HEAD", "refs/heads/main")
	return f
}

func (f *fixture) setInsteadOf(base string) {
	f.t.Helper()
	cfg := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/\n[protocol \"file\"]\n\tallow = always\n"+
		"[user]\n\tname = t\n\temail = t@example.com\n[init]\n\tdefaultBranch = main\n", base)
	if err := os.WriteFile(f.gitconfig, []byte(cfg), 0o666); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) baseEnv() []string {
	return []string{
		"HOME=" + f.dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + f.gitconfig,
	}
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(f.baseEnv(), "PATH="+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) commit(msg string) {
	f.t.Helper()
	f.git("-C", f.work, "commit", "-q", "--allow-empty", "-m", msg)
	f.git("-C", f.work, "push", "-q", "origin", "HEAD:main")
}

func (f *fixture) mirror() string { return filepath.Join(f.cache, "github.com", "o", "r.git") }

// tmpPack is where the stub leaves a partial pack when TMP_PACK is set.
func (f *fixture) tmpPack() string {
	return filepath.Join(f.mirror(), "objects", "pack", "tmp_pack_x")
}

// zeroRefMirror leaves what a clone killed by SIGKILL leaves: a bare repo with
// the full mirror config and no refs.
func (f *fixture) zeroRefMirror() {
	f.t.Helper()
	f.git("init", "-q", "--bare", f.mirror())
	f.git("-C", f.mirror(), "config", "remote.origin.url", "https://github.com/o/r.git")
	f.git("-C", f.mirror(), "config", "remote.origin.fetch", "+refs/*:refs/*")
	f.git("-C", f.mirror(), "config", "remote.origin.mirror", "true")
}

func (f *fixture) stamp() string {
	b, err := os.ReadFile(f.mirror() + ".updated")
	if err != nil {
		return "none"
	}
	return string(b)
}

func stampValue(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func (f *fixture) count(name string) int {
	b, _ := os.ReadFile(filepath.Join(f.stubOut, name))
	return bytes.Count(b, []byte("\n"))
}

func (f *fixture) resetCounts() {
	for _, name := range []string{"updates", "probes", "probe-args", "events"} {
		os.Remove(filepath.Join(f.stubOut, name))
	}
}

func (f *fixture) lines(name string) []string {
	b, _ := os.ReadFile(filepath.Join(f.stubOut, name))
	return strings.Fields(strings.TrimSpace(string(b)))
}

// expectNoScratch checks that no credential check left its scratch repo.
func (f *fixture) expectNoScratch() {
	f.t.Helper()
	entries, err := os.ReadDir(f.tmp)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range entries {
		f.t.Errorf("left in TMPDIR: %s", e.Name())
	}
}

// expectProbesInScratch checks that every credential check ran in a scratch
// repo under TMPDIR, not in the mirror.
func (f *fixture) expectProbesInScratch() {
	f.t.Helper()
	b, _ := os.ReadFile(filepath.Join(f.stubOut, "probe-args"))
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		if !strings.Contains(line, " -C "+f.tmp+"/gitproxy-probe-") || strings.Contains(line, f.mirror()) {
			f.t.Errorf("credential check not run in a scratch repo: %s", line)
		}
	}
}

// snapshot lists the files under dir with their sizes and modification times.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %d %d\n", p, fi.Size(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

type response struct {
	out     string
	rc      int
	elapsed time.Duration
}

func (r response) status() string {
	line, _, _ := strings.Cut(r.out, "\n")
	return line
}

func (r response) served() bool {
	return r.rc == 0 && strings.Contains(r.out, "application/x-git-upload-pack-advertisement")
}

// request sends the handler an info/refs request, as nginx would: through
// fcgiwrap, or to a FastCGI server in that test mode.
func (f *fixture) request(env ...string) response {
	f.t.Helper()
	return f.requestPath("/github.com/o/r.git/info/refs", env...)
}

func (f *fixture) requestPath(pathInfo string, env ...string) response {
	f.t.Helper()
	if fastCGIMode {
		return f.requestFastCGI(pathInfo, env...)
	}
	args := append([]string{"-cache-root", f.cache, "-syslog-socket", f.sink.path}, f.flags...)
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(f.baseEnv(),
		runAsHandler+"=1",
		"PATH="+f.stubDir+":"+os.Getenv("PATH"),
		"STUB_OUT="+f.stubOut,
		"TMPDIR="+f.tmp,
		"PATH_INFO="+pathInfo,
		"REQUEST_METHOD=GET",
		"QUERY_STRING=service=git-upload-pack")
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	r := response{out: stdout.String(), rc: exitStatus(err), elapsed: time.Since(start)}
	if stderr.Len() > 0 {
		f.t.Logf("handler stderr:\n%s", stderr.String())
	}
	return r
}

// requestAsync starts a request and returns a channel delivering its response.
func (f *fixture) requestAsync(env ...string) <-chan response {
	ch := make(chan response, 1)
	go func() { ch <- f.request(env...) }()
	return ch
}

// holdLock takes the mirror's lock as another handler would and returns its
// release function.
func (f *fixture) holdLock() func() {
	f.t.Helper()
	lf, err := openLock(f.mirror() + ".lock")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.t.Fatal(err)
	}
	return func() { lf.Close() }
}

// requestAfterUpdate sends a request that queues behind a lock holder which
// stamps a successful update before letting go, so it takes the skip path.
func (f *fixture) requestAfterUpdate(env ...string) response {
	f.t.Helper()
	release := f.holdLock()
	ch := f.requestAsync(env...)
	time.Sleep(500 * time.Millisecond)
	if err := writeStamp(f.mirror()+".updated", time.Now().UnixNano()); err != nil {
		f.t.Fatal(err)
	}
	release()
	return <-ch
}

// logged reports how many messages match the regular expression.
func (f *fixture) logged(re string) int {
	n := 0
	for _, m := range f.sink.messages() {
		if regexp.MustCompile(re).MatchString(m) {
			n++
		}
	}
	return n
}

func (f *fixture) expectLogged(re string) {
	f.t.Helper()
	if f.logged(re) == 0 {
		f.t.Errorf("no log line matches %q; got:\n%s", re, strings.Join(f.sink.messages(), "\n"))
	}
}

// expectEarlyFailure checks that the request logged one failed credential
// check from before the lock wait, for a cause matching the regular
// expression.
func (f *fixture) expectEarlyFailure(cause string) {
	f.t.Helper()
	if n := f.logged(`^Credential check before`); n != 1 {
		f.t.Errorf("%d failed checks from before the lock wait logged, want 1; got:\n%s", n, strings.Join(f.sink.messages(), "\n"))
	}
	f.expectLogged(`^Credential check before waiting for the lock of 'https://github.com/o/r.git' failed: ` + cause + `, waiting anyway$`)
	// Dashboards count lines like these as failed requests.
	if n := f.logged(`(?i)^Credential check before.*responding 50[03]`); n != 0 {
		f.t.Errorf("failed check from before the lock wait reads as a response")
	}
}

func (f *fixture) warm() {
	f.t.Helper()
	if r := f.request(); !r.served() {
		f.t.Fatalf("warm-up not served: rc %d\n%s", r.rc, r.out)
	}
	f.sink.reset()
	f.resetCounts()
}

func pidGone(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("no pid file: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("hung update %d still running", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

const authHeader = "HTTP_AUTHORIZATION=Basic eDp5"

func TestCloneThenUpdate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	r := f.request()
	if !r.served() {
		t.Fatalf("cold clone not served: rc %d\n%s", r.rc, r.out)
	}
	s1 := f.stamp()
	if s1 == "none" {
		t.Fatal("clone wrote no stamp")
	}
	f.expectLogged(`^Starting cache git clone of 'https://github.com/o/r.git'$`)
	f.expectLogged(`^Succeeded in \d+ seconds, refs 0 -> 1$`)

	f.commit("two")
	if r := f.request(); !r.served() {
		t.Fatalf("update not served: rc %d\n%s", r.rc, r.out)
	}
	s2 := f.stamp()
	if n1, n2 := stampValue(s1), stampValue(s2); n2 <= n1 {
		t.Errorf("stamp %q did not advance from %q", s2, s1)
	}
	if got, want := f.git("-C", f.mirror(), "rev-parse", "main"), f.git("-C", f.work, "rev-parse", "HEAD"); got != want {
		t.Errorf("mirror at %s, upstream at %s", got, want)
	}
	f.expectLogged(`^Updating cache git of 'https://github.com/o/r.git'$`)
	f.expectLogged(`^Succeeded in \d+ seconds, refs 1 -> 1$`)
	if n := f.logged(`tmp_pack`); n != 0 {
		t.Errorf("update without leftovers logged %d tmp_pack lines", n)
	}

	// An update upstream refuses answers 401 without credentials, 403 with
	// bad ones, and leaves the stamp alone.
	srv, _ := f.authUpstream()
	f.setInsteadOf(srv.URL + "/")
	f.sink.reset()
	r = f.request()
	want401 := "Status: 401 Unauthorized\nContent-Type: text/html\nWWW-Authenticate: Basic realm=\"Git\", charset=\"UTF-8\"\n\n<html><body>401 Unauthorized</body></html>\n"
	if r.out != want401 || r.rc != 1 {
		t.Errorf("refused update: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^` + askpassMarker + `$`)
	f.expectLogged(`^Failed in \d+ seconds, Requesting WWW-Authenticate$`)
	r = f.request("HTTP_AUTHORIZATION=Basic YmFkOmJhZA==")
	want403 := "Status: 403 Forbidden\nContent-Type: text/html\n\n<html><body>403 Forbidden</body></html>\n"
	if r.out != want403 || r.rc != 1 {
		t.Errorf("refused update with credentials: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Failed in \d+ seconds$`)
	if f.stamp() != s2 {
		t.Errorf("refused update changed the stamp")
	}

	// Any other failure answers 503 either way, and leaves the stamp alone.
	f.setInsteadOf("file://" + f.dir + "/up/")
	if err := os.Rename(f.upstream, f.upstream+".gone"); err != nil {
		t.Fatal(err)
	}
	for _, env := range [][]string{nil, {authHeader}} {
		f.sink.reset()
		r = f.request(env...)
		want503 := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: upstream fetch failed\n"
		if r.out != want503 || r.rc != 1 {
			t.Errorf("failed update, credentials %v: rc %d\n%s", env, r.rc, r.out)
		}
		f.expectLogged(`does not appear to be a git repository$`)
		f.expectLogged(`^Failed in \d+ seconds: upstream fetch failed \(rc=\d+\)$`)
		f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': upstream fetch failed$`)
	}
	if f.stamp() != s2 {
		t.Errorf("failed update changed the stamp")
	}
}

// TestUpstreamGitUntranslated checks that clone, update and credential check
// run git in the C locale, whatever the handler's own locale, so that
// classify sees git's English messages.
func TestUpstreamGitUntranslated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, gitConfigCount string
		env                  []string
	}{
		// Without credentials git inherits the pack limits.
		{"anonymous", "2", nil},
		{"authenticated", "1", []string{authHeader}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			env := append([]string{"LC_ALL=de_DE.UTF-8", "LANGUAGE=de"}, tc.env...)
			if r := f.request(env...); !r.served() {
				t.Fatalf("clone not served: rc %d\n%s", r.rc, r.out)
			}
			f.commit("two")
			if r := f.request(env...); !r.served() {
				t.Fatalf("update not served: rc %d\n%s", r.rc, r.out)
			}
			if r := f.requestAfterUpdate(env...); !r.served() {
				t.Fatalf("skip not served: rc %d\n%s", r.rc, r.out)
			}
			b, _ := os.ReadFile(filepath.Join(f.stubOut, "upstream-env"))
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			for i, cmd := range []string{" clone ", " remote update ", " fetch --dry-run "} {
				if i >= len(lines) {
					t.Errorf("no%sran", cmd)
					continue
				}
				if !strings.Contains(lines[i], cmd) {
					t.Errorf("upstream command %d is %q, want%s", i, lines[i], cmd)
				}
				if want := "C " + tc.gitConfigCount + " "; !strings.HasPrefix(lines[i], want) {
					t.Errorf("upstream command %d run with LC_ALL and GIT_CONFIG_COUNT in %q, want prefix %q", i, lines[i], want)
				}
			}
			if len(lines) != 3 {
				t.Errorf("upstream commands:\n%s", b)
			}
		})
	}
}

// TestCredentialRequestRecognized checks that upstream asking for
// credentials is recognized by git running the handler as askpass, not by
// git's wording, which the stub rewords: in a clone, an update and the check
// before the lock wait, which answers at once.
func TestCredentialRequestRecognized(t *testing.T) {
	t.Parallel()
	srv := statusUpstream(t)
	for _, path := range []string{"clone", "update", "check before the lock wait"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "-lock-wait=10s")
			if path != "clone" {
				f.warm()
			}
			f.setInsteadOf(srv.URL + "/401/")
			for _, tc := range []struct {
				name, env, status, logged string
			}{
				{"anonymous", "", "Status: 401 Unauthorized", `^Failed in \d+ seconds, Requesting WWW-Authenticate$`},
				{"authenticated", authHeader, "Status: 403 Forbidden", `^Failed in \d+ seconds$`},
			} {
				f.sink.reset()
				env := []string{"REWORD_FATAL=1"}
				if tc.env != "" {
					env = append(env, tc.env)
				}
				var r response
				if path == "check before the lock wait" {
					release := f.holdLock()
					r = f.request(env...)
					release()
					if r.elapsed > 3*time.Second {
						t.Errorf("%s: answered after %v", tc.name, r.elapsed)
					}
					f.expectLogged(`^Refused before waiting for the lock of 'https://github.com/o/r.git': upstream refused the credentials$`)
				} else {
					r = f.request(env...)
				}
				if r.rc != 1 || r.status() != tc.status {
					t.Errorf("%s: rc %d %q, want %q", tc.name, r.rc, r.status(), tc.status)
				}
				if challenged := strings.Contains(r.out, "\nWWW-Authenticate: "); challenged != (tc.env == "") {
					t.Errorf("%s: WWW-Authenticate %v:\n%s", tc.name, challenged, r.out)
				}
				f.expectLogged(`^` + askpassMarker + `$`)
				f.expectLogged(`^fatal: reworded$`)
				if n := f.logged(`could not read Username`); n != 0 {
					t.Errorf("%s: git's wording not reworded", tc.name)
				}
				f.expectLogged(tc.logged)
				if n := f.logged(`^Failed in`); n != 1 {
					t.Errorf("%s: %d Failed lines, want 1", tc.name, n)
				}
			}
		})
	}
}

// TestLocalFailureWithoutCredentials checks that an update failing on the
// proxy's side, here on a stale ref lock in the mirror, answers a request
// without credentials with a 503, not with a 401 that would not help.
func TestLocalFailureWithoutCredentials(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.commit("two")
	stale := filepath.Join(f.mirror(), "refs", "heads", "main.lock")
	if err := os.MkdirAll(filepath.Dir(stale), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	before := f.stamp()

	r := f.request()
	want := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: upstream fetch failed\n"
	if r.out != want || r.rc != 1 {
		t.Errorf("rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`main\.lock': File exists`)
	f.expectLogged(`^Failed in \d+ seconds: upstream fetch failed \(rc=\d+\)$`)
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': upstream fetch failed$`)
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("stale ref lock: %v", err)
	}
	if f.stamp() != before {
		t.Errorf("failed update changed the stamp")
	}
}

func TestQueuedRequestsCoalesce(t *testing.T) {
	f := newFixture(t)
	f.warm()

	// a and b queue behind a lock holder; once it lets go, one updates and
	// the other only checks its credentials.
	release := f.holdLock()
	a := f.requestAsync()
	time.Sleep(300 * time.Millisecond)
	b := f.requestAsync()
	time.Sleep(1700 * time.Millisecond)
	release()
	ra, rb := <-a, <-b
	if !ra.served() || !rb.served() {
		t.Fatalf("not served: a rc %d, b rc %d", ra.rc, rb.rc)
	}
	if n := f.count("updates"); n != 1 {
		t.Errorf("%d upstream updates, want 1", n)
	}
	// Both checked their credentials before queueing; the updater's check
	// went unused.
	if n := f.count("probes"); n != 2 {
		t.Errorf("%d credential probes, want 2", n)
	}
	if n := f.logged(`^Skipped update of 'https://github.com/o/r.git': an update that started \d+ ms after this request arrived succeeded \(credentials checked before waiting for the lock\)$`); n != 1 {
		t.Errorf("%d skips logged, want 1", n)
	}
	f.expectNoScratch()
}

func TestLateArrivalDoesNotSkip(t *testing.T) {
	f := newFixture(t)
	f.warm()

	// b and c arrive after a's update started, so it may not stand in for
	// theirs: one of them updates again and the other skips.
	slow := "SLOW_UPDATE=2"
	a := f.requestAsync(slow)
	time.Sleep(500 * time.Millisecond)
	b := f.requestAsync(slow)
	time.Sleep(200 * time.Millisecond)
	c := f.requestAsync(slow)
	for _, ch := range []<-chan response{a, b, c} {
		if r := <-ch; !r.served() {
			t.Errorf("not served: rc %d\n%s", r.rc, r.out)
		}
	}
	if n := f.count("updates"); n != 2 {
		t.Errorf("%d upstream updates, want 2", n)
	}
	if n := f.logged(`^Skipped update`); n != 1 {
		t.Errorf("%d skips logged, want 1", n)
	}
}

func TestSkipChecksCredentials(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()

	if err := os.Rename(f.upstream, f.upstream+".gone"); err != nil {
		t.Fatal(err)
	}
	// A check that fails without a refusal is answered like such an update.
	if r := f.requestAfterUpdate(); r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("failed probe on skip path: %q, want 503", r.status())
	}
	if f.logged(`^Skipped update`) != 0 {
		t.Error("failed probe logged a skip")
	}
	f.expectLogged(`^Failed in \d+ seconds: upstream fetch failed \(rc=\d+\)$`)
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': upstream fetch failed$`)
	f.expectEarlyFailure(`upstream fetch failed`)
	if err := os.Rename(f.upstream+".gone", f.upstream); err != nil {
		t.Fatal(err)
	}
	if r := f.requestAfterUpdate(); !r.served() {
		t.Errorf("skip with good probe not served: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Skipped update of 'https://github.com/o/r.git'`)
	if n := f.count("updates"); n != 0 {
		t.Errorf("%d updates on the skip path", n)
	}
}

// authUpstream serves the fixture's upstreams over smart HTTP, but only to
// authHeader's credentials; anything else gets a 401 challenge, as from
// GitHub. It returns the server and the upload-pack POST response bodies.
func (f *fixture) authUpstream() (*httptest.Server, func() []string) {
	f.t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		f.t.Fatal(err)
	}
	backend := &cgi.Handler{
		Path: realGit,
		Args: []string{"http-backend"},
		Env:  append(f.baseEnv(), "GIT_PROJECT_ROOT="+filepath.Join(f.dir, "up"), "GIT_HTTP_EXPORT_ALL=1"),
	}
	var mu sync.Mutex
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic eDp5" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			backend.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		backend.ServeHTTP(rec, r)
		mu.Lock()
		posts = append(posts, rec.Body.String())
		mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	}))
	f.t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), posts...)
	}
}

func TestSkipProbeUpstreamAuth(t *testing.T) {
	t.Parallel()
	for _, empty := range []bool{true, false} {
		name := "with commits"
		if empty {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if empty {
				// No commits: the default branch is unborn, so there is no HEAD.
				if err := os.RemoveAll(f.upstream); err != nil {
					t.Fatal(err)
				}
				f.git("init", "-q", "--bare", f.upstream)
			}
			f.warm()
			srv, posts := f.authUpstream()
			f.setInsteadOf(srv.URL + "/")

			for _, tc := range []struct {
				creds, env, status string
			}{
				{"valid", authHeader, ""},
				{"no", "", "Status: 401 Unauthorized"},
				{"bad", "HTTP_AUTHORIZATION=Basic YmFkOmJhZA==", "Status: 403 Forbidden"},
			} {
				f.sink.reset()
				var env []string
				if tc.env != "" {
					env = append(env, tc.env)
				}
				r := f.requestAfterUpdate(env...)
				if tc.status == "" {
					if !r.served() {
						t.Errorf("%s credentials: rc %d %q, want served", tc.creds, r.rc, r.status())
					}
					f.expectLogged(`^Skipped update of 'https://github.com/o/r.git'`)
					continue
				}
				if r.rc != 1 || r.status() != tc.status {
					t.Errorf("%s credentials: rc %d %q, want %q", tc.creds, r.rc, r.status(), tc.status)
				}
				if f.logged(`^Skipped update|upstream stalled`) != 0 {
					t.Errorf("%s credentials: refused probe logged as a skip or as unavailable", tc.creds)
				}
			}
			if n := f.count("probes"); n != 3 {
				t.Errorf("%d credential probes, want 3", n)
			}
			if n := f.count("updates"); n != 0 {
				t.Errorf("%d updates on the skip path", n)
			}
			// Under protocol v2 the probe's ls-refs matches no ref, and no
			// pack is requested.
			if got := posts(); len(got) != 1 || got[0] != "0000" {
				t.Errorf("upload-pack POST responses %q, want one bare flush", got)
			}
		})
	}
}

func TestUncontendedNoEarlyProbe(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()

	// The lock is free: the request updates without checking its credentials
	// separately.
	f.commit("two")
	if r := f.request(); !r.served() {
		t.Fatalf("not served: rc %d\n%s", r.rc, r.out)
	}
	if n := f.count("updates"); n != 1 {
		t.Errorf("%d upstream updates, want 1", n)
	}
	if n := f.count("probes"); n != 0 {
		t.Errorf("%d credential probes, want 0", n)
	}

	// Waiting for a mirror that does not exist yet checks nothing early
	// either: the request clones.
	if err := os.RemoveAll(f.mirror()); err != nil {
		t.Fatal(err)
	}
	f.resetCounts()
	release := f.holdLock()
	ch := f.requestAsync()
	time.Sleep(500 * time.Millisecond)
	release()
	if r := <-ch; !r.served() {
		t.Fatalf("clone not served: rc %d\n%s", r.rc, r.out)
	}
	if n := f.count("probes"); n != 0 {
		t.Errorf("%d credential probes, want 0", n)
	}
	f.expectLogged(`^Starting cache git clone of 'https://github.com/o/r.git'$`)
	f.expectNoScratch()
}

func TestQueuedSkipsCheckCredentialsInParallel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()

	// n requests queue behind a lock holder, each after a credential check
	// that takes 1s. Checked one by one under the lock, the skips would take
	// n-1 seconds after the update.
	const n = 4
	env := []string{"SLOW_PROBE=1", "SLOW_UPDATE=1", authHeader}
	release := f.holdLock()
	var chans []<-chan response
	for i := 0; i < n; i++ {
		chans = append(chans, f.requestAsync(env...))
	}
	time.Sleep(1500 * time.Millisecond)
	release()
	var finished []time.Time
	for _, ch := range chans {
		r := <-ch
		if !r.served() {
			t.Errorf("not served: rc %d\n%s", r.rc, r.out)
		}
		finished = append(finished, time.Now())
	}
	if n := f.count("updates"); n != 1 {
		t.Errorf("%d upstream updates, want 1", n)
	}
	if got := f.count("probes"); got != n {
		t.Errorf("%d credential probes, want %d", got, n)
	}
	if got := f.logged(`^Skipped update of 'https://github.com/o/r.git': an update that started \d+ ms after this request arrived succeeded \(credentials checked before waiting for the lock\)$`); got != n-1 {
		t.Errorf("%d skips logged, want %d", got, n-1)
	}
	// Every check finished before the update did, so no skip talked to
	// upstream while it held the lock.
	want := strings.Repeat("probe-done ", n) + "update"
	if got := strings.Join(f.lines("events"), " "); got != want {
		t.Errorf("events %q, want %q", got, want)
	}
	first, last := finished[0], finished[0]
	for _, t := range finished {
		if t.Before(first) {
			first = t
		}
		if t.After(last) {
			last = t
		}
	}
	// Responses arrive in channel order, so this bounds the spread from above.
	if d := last.Sub(first); d > 1500*time.Millisecond {
		t.Errorf("responses spread over %v", d)
	}
	f.expectProbesInScratch()
	f.expectNoScratch()
}

func TestRefusedBeforeWaiting(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-lock-wait=10s")
	f.warm()
	srv, _ := f.authUpstream()
	status := statusUpstream(t)
	before := snapshot(t, f.mirror())

	// Refused credentials, or a repository they can't see, are answered
	// without waiting for the lock, which the holder keeps throughout.
	release := f.holdLock()
	defer release()
	const (
		refused  = "upstream refused the credentials"
		notFound = "repository not found upstream"
	)
	for _, tc := range []struct{ base, env, status, why, logged string }{
		{srv.URL + "/", "HTTP_AUTHORIZATION=Basic YmFkOmJhZA==", "Status: 403 Forbidden", refused, `^Failed in \d+ seconds$`},
		{srv.URL + "/", "", "Status: 401 Unauthorized", refused, `^Failed in \d+ seconds, Requesting WWW-Authenticate$`},
		{status.URL + "/404/", authHeader, "Status: 404 Not Found", notFound, `^Failed in \d+ seconds: repository not found upstream$`},
		{status.URL + "/404/", "", "Status: 401 Unauthorized", notFound, `^Failed in \d+ seconds: repository not found upstream$`},
	} {
		f.setInsteadOf(tc.base)
		f.sink.reset()
		var env []string
		if tc.env != "" {
			env = append(env, tc.env)
		}
		r := f.request(env...)
		if r.rc != 1 || r.status() != tc.status {
			t.Errorf("rc %d %q, want %q", r.rc, r.status(), tc.status)
		}
		if r.elapsed > 3*time.Second {
			t.Errorf("answered after %v", r.elapsed)
		}
		f.expectLogged(`^Refused before waiting for the lock of 'https://github.com/o/r.git': ` + tc.why + `$`)
		f.expectLogged(tc.logged)
		if n := f.logged(`^Skipped update|upstream stalled|Failed to acquire lock`); n != 0 {
			t.Errorf("refusal logged as a skip, a stall or a lock timeout")
		}
	}
	if n := f.count("updates"); n != 0 {
		t.Errorf("%d updates", n)
	}
	if after := snapshot(t, f.mirror()); after != before {
		t.Errorf("mirror changed:\n%s\nwas\n%s", after, before)
	}
	f.expectProbesInScratch()
	f.expectNoScratch()
}

func TestEarlyProbeUnavailableKeepsWaiting(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-probe-timeout=1s")
	f.warm()

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{
		Path: realGit,
		Args: []string{"http-backend"},
		Env:  append(f.baseEnv(), "GIT_PROJECT_ROOT="+filepath.Join(f.dir, "up"), "GIT_HTTP_EXPORT_ALL=1"),
	}
	// Cuts every ref advertisement short.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			w = &cutWriter{w, 20}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	status := statusUpstream(t)
	fileBase := "file://" + f.dir + "/up/"

	// A check that fails in any way but a refusal does not end the wait. The
	// skip then checks again: it serves the request if upstream has recovered
	// since, and otherwise answers the fresh failure like a failed update.
	for _, tc := range []struct {
		name      string
		base      string
		env       []string
		recovered bool
		logged    string
		reason    string
		early     string // why the check from before the wait failed
	}{
		{"cap", fileBase, []string{"HANG_PROBE=1", authHeader}, false, `^Failed in \d+ seconds: credential check exceeded the 1s cap \(rc=124\)$`, "upstream fetch stalled or timed out", `credential check exceeded the 1s cap`},
		{"cut", srv.URL + "/", []string{authHeader}, false, `^Failed in \d+ seconds: upstream stalled or timed out \(rc=\d+\)$`, "upstream fetch stalled or timed out", `upstream stalled or timed out`},
		{"cut then recovered", srv.URL + "/", []string{authHeader}, true, "", "", `upstream stalled or timed out`},
		// Without credentials, as a refusal would be answered with a 401.
		{"unrecognized", status.URL + "/418/", nil, false, `^Failed in \d+ seconds: upstream fetch failed \(rc=\d+\)$`, "upstream fetch failed", `upstream fetch failed`},
	} {
		f.setInsteadOf(tc.base)
		f.sink.reset()
		f.resetCounts()
		release := f.holdLock()
		ch := f.requestAsync(tc.env...)
		time.Sleep(3 * time.Second)
		select {
		case r := <-ch:
			t.Fatalf("%s: answered %q while the lock was held", tc.name, r.status())
		default:
		}
		if tc.recovered {
			f.setInsteadOf(fileBase)
		}
		if err := writeStamp(f.mirror()+".updated", time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
		released := time.Now()
		release()
		r := <-ch
		f.expectEarlyFailure(tc.early)
		if tc.recovered {
			// Only the check from before the wait failed, so this is its output.
			f.expectLogged(`transfer closed with outstanding read data remaining$`)
			if !r.served() {
				t.Errorf("%s: rc %d %q, want served", tc.name, r.rc, r.status())
			}
			f.expectLogged(`^Skipped update of 'https://github.com/o/r.git': an update that started \d+ ms after this request arrived succeeded$`)
			if n := f.logged(`^Failed|^Responding`); n != 0 {
				t.Errorf("%s: logged a failure", tc.name)
			}
		} else {
			if r.status() != "Status: 503 Service Unavailable" {
				t.Errorf("%s: %q, want 503", tc.name, r.status())
			}
			f.expectLogged(tc.logged)
			f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': ` + tc.reason + `$`)
			if n := f.logged(`^Skipped update`); n != 0 {
				t.Errorf("%s: logged a skip", tc.name)
			}
		}
		if n := f.logged(`^Refused before waiting`); n != 0 {
			t.Errorf("%s: logged a refusal", tc.name)
		}
		// The stub records no hung check, but the check from before the wait
		// was capped long before the lock was let go.
		if tc.name == "cap" {
			if d := time.Since(released); d < time.Second {
				t.Errorf("%s: answered %v after the lock was let go, before a fresh check could hit its cap", tc.name, d)
			}
		} else if n := f.count("probes"); n != 2 {
			t.Errorf("%s: %d credential probes, want 2", tc.name, n)
		}
		switch tc.name {
		case "cap":
			pidGone(t, filepath.Join(f.stubOut, "hang.pid"))
		case "cut":
			f.expectLogged(`transfer closed with outstanding read data remaining$`)
		case "unrecognized":
			f.expectLogged(`returned error: 418$`)
		}
		if n := f.count("updates"); n != 0 {
			t.Errorf("%s: %d updates", tc.name, n)
		}
		f.expectNoScratch()
	}
}

func TestWaiterUpdatesDespiteFailedCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, env, early string }{
		{"hung", "HANG_PROBE=1", `credential check exceeded the 1s cap`},
		{"killed", "KILL_PROBE_AFTER=0", `killed by signal 9`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "-probe-timeout=1s")
			f.warm()
			f.commit("two")

			// A check that fails as if upstream were unavailable does not end
			// the wait. The holder lets go without a successful update, so the
			// waiter runs its own and ignores the check, which is logged only
			// as failed.
			release := f.holdLock()
			ch := f.requestAsync(tc.env, authHeader)
			time.Sleep(2 * time.Second)
			release()
			r := <-ch
			if !r.served() {
				t.Fatalf("not served: rc %d\n%s", r.rc, r.out)
			}
			if r.elapsed > 5*time.Second {
				t.Errorf("returned after %v", r.elapsed)
			}
			if n := f.count("updates"); n != 1 {
				t.Errorf("%d upstream updates, want 1", n)
			}
			if got, want := f.git("-C", f.mirror(), "rev-parse", "main"), f.git("-C", f.work, "rev-parse", "HEAD"); got != want {
				t.Errorf("mirror at %s, upstream at %s", got, want)
			}
			f.expectLogged(`^Succeeded in \d+ seconds, refs 1 -> 1$`)
			f.expectEarlyFailure(tc.early)
			if n := f.logged(`^Skipped update|^Failed`); n != 0 {
				t.Errorf("the unused credential check was logged as a skip or a failure")
			}
			if tc.name == "hung" {
				pidGone(t, filepath.Join(f.stubOut, "hang.pid"))
			}
			f.expectNoScratch()
		})
	}
}

func TestLockWaitCountsFromArrival(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		lockWait  string
		slowProbe string
	}{
		// The check takes half of the wait.
		{"part", "2s", "1"},
		// The check takes all of it, leaving no wait.
		{"all", "1s", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "-lock-wait="+tc.lockWait)
			f.warm()

			release := f.holdLock()
			defer release()
			r := f.request("SLOW_PROBE="+tc.slowProbe, authHeader)
			if r.status() != "Status: 503 Service Unavailable" || r.rc != 1 {
				t.Errorf("rc %d %q, want 503", r.rc, r.status())
			}
			if r.elapsed < 2*time.Second || r.elapsed > 2800*time.Millisecond {
				t.Errorf("gave up after %v, want about 2s", r.elapsed)
			}
			if n := f.count("probes"); n != 1 {
				t.Errorf("%d credential probes, want 1", n)
			}
			f.expectLogged(`^Failed to acquire lock for ` + regexp.QuoteMeta(f.mirror()) + `\.lock within ` + strings.TrimSuffix(tc.lockWait, "s") + ` seconds$`)
			f.expectNoScratch()
		})
	}
}

func TestEarlyProbeLeavesMirrorAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	before := snapshot(t, f.mirror())

	if r := f.requestAfterUpdate(authHeader); !r.served() {
		t.Fatalf("not served: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`\(credentials checked before waiting for the lock\)$`)
	if n := f.logged(`^Credential check before`); n != 0 {
		t.Errorf("passing check from before the lock wait logged as failed")
	}
	if n := f.count("probes"); n != 1 {
		t.Errorf("%d credential probes, want 1", n)
	}
	if after := snapshot(t, f.mirror()); after != before {
		t.Errorf("mirror changed:\n%s\nwas\n%s", after, before)
	}
	f.expectProbesInScratch()
	f.expectNoScratch()
}

// A request that gets the lock at once may still find an update that started
// after it arrived. It then checks its credentials there and then, after
// letting the lock go. Run in-process to place the stamp in that window.
func TestSkipWithoutWaitChecksCredentials(t *testing.T) {
	f := newFixture(t)
	f.warm()
	for _, kv := range append(f.baseEnv(),
		"PATH="+f.stubDir+":"+os.Getenv("PATH"),
		"STUB_OUT="+f.stubOut,
		"TMPDIR="+f.tmp) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}

	srv, _ := f.authUpstream()
	for _, tc := range []struct {
		name   string
		refuse bool
		want   result
		logged string
	}{
		{"accepted", false, resultServe, `^Skipped update of 'https://github.com/o/r.git': an update that started \d+ ms after this request arrived succeeded$`},
		{"refused", true, resultDenied, `^Failed in \d+ seconds, Requesting WWW-Authenticate$`},
	} {
		if tc.refuse {
			f.setInsteadOf(srv.URL + "/")
		}
		f.sink.reset()
		f.resetCounts()
		lf, err := openLock(f.mirror() + ".lock")
		if err != nil {
			t.Fatal(err)
		}
		lock := &mirrorLock{File: lf}
		if ok, err := lock.try(); !ok || err != nil {
			t.Fatalf("lock: %v %v", ok, err)
		}
		arrival := time.Now().Add(-time.Second).UnixNano()
		if err := writeStamp(f.mirror()+".updated", time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
		log := openSyslog(f.sink.path, "1")
		var replies []reply
		op := &operation{cfg: defaultConfig(), repo: newRepo(f.cache, "/github.com/o/r.git/info/refs"),
			log: log, respond: func(r reply) { replies = append(replies, r) }, arrival: arrival, lock: lock}
		got, _ := op.run(nil)
		log.Close()

		if got != tc.want {
			t.Errorf("%s: result %d, want %d; replies %+v", tc.name, got, tc.want, replies)
		}
		f.expectLogged(tc.logged)
		if n := f.count("probes"); n != 1 {
			t.Errorf("%s: %d credential probes, want 1", tc.name, n)
		}
		if n := f.count("updates"); n != 0 {
			t.Errorf("%s: %d updates", tc.name, n)
		}
		// The skip let the lock go.
		other := lockedBy(t, f.mirror()+".lock")
		other.Close()
		lock.Close()
		f.expectProbesInScratch()
		f.expectNoScratch()
	}
}

func TestFutureStampUpdates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()

	// A stamp later than now, as left behind when the clock steps back, must
	// not stand in for an update.
	f.commit("two")
	if err := writeStamp(f.mirror()+".updated", time.Now().Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	r := f.request()
	now := time.Now().UnixNano()
	if !r.served() {
		t.Fatalf("not served: rc %d\n%s", r.rc, r.out)
	}
	if n := f.count("updates"); n != 1 {
		t.Errorf("%d upstream updates, want 1", n)
	}
	if n := f.count("probes"); n != 0 {
		t.Errorf("%d credential probes, want 0", n)
	}
	if f.logged(`^Skipped update`) != 0 {
		t.Error("future stamp skipped the update")
	}
	if s := stampValue(f.stamp()); s <= 0 || s > now {
		t.Errorf("stamp %d not rewritten to a time <= %d", s, now)
	}
	if got, want := f.git("-C", f.mirror(), "rev-parse", "main"), f.git("-C", f.work, "rev-parse", "HEAD"); got != want {
		t.Errorf("mirror at %s, upstream at %s", got, want)
	}
	if n := f.logged(`^Ignoring update stamp in the future \(clock stepped back\?\)$`); n != 1 {
		t.Errorf("%d future-stamp lines logged, want 1", n)
	}
	f.expectLogged(`^Updating cache git of 'https://github.com/o/r.git'$`)
}

func TestLockTimeout(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-lock-wait=2s")
	f.warm()

	release := f.holdLock()
	r := f.request()
	release()
	want := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\n" +
		"git cache unavailable: timed out waiting for another update of this repository\n"
	if r.out != want || r.rc != 1 {
		t.Errorf("rc %d\n%s", r.rc, r.out)
	}
	if r.elapsed < 2*time.Second || r.elapsed > 4*time.Second {
		t.Errorf("gave up after %v", r.elapsed)
	}
	f.expectLogged(`^Failed to acquire lock for ` + regexp.QuoteMeta(f.mirror()) + `\.lock within 2 seconds$`)
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': timed out waiting for another update of this repository$`)
}

func TestHungUpdateCapped(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-update-timeout=2s")
	f.warm()
	s0 := f.stamp()

	r := f.request("HANG_UPDATE=1", "TMP_PACK="+f.tmpPack(), authHeader)
	if r.status() != "Status: 503 Service Unavailable" || !strings.Contains(r.out, "\nRetry-After: 30\n") {
		t.Errorf("hung update: %q, want 503", r.out)
	}
	if r.elapsed > 4*time.Second {
		t.Errorf("returned after %v", r.elapsed)
	}
	if f.stamp() != s0 {
		t.Error("stamp changed")
	}
	pidGone(t, filepath.Join(f.stubOut, "hang.pid"))
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("partial pack left after a cap kill: %v", err)
	}
	f.expectLogged(`^Removed 1 tmp_pack files left by the failed fetch$`)
	f.expectLogged(`^Failed in \d+ seconds: update exceeded the 2s cap \(rc=124\)$`)
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': upstream fetch stalled or timed out$`)
	if n := f.logged(`upstream stalled or timed out \(rc=`); n != 0 {
		t.Errorf("cap kill also logged as a stall")
	}
}

func TestHungUpdateIgnoringTermKilled(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-update-timeout=2s", "-update-kill-after=1s")
	f.warm()
	s0 := f.stamp()

	r := f.request("HANG_UPDATE=1", "IGNORE_TERM=1", "TMP_PACK="+f.tmpPack(), authHeader)
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("hung update: %q, want 503", r.status())
	}
	if r.elapsed < 3*time.Second || r.elapsed > 5*time.Second {
		t.Errorf("returned after %v", r.elapsed)
	}
	if f.stamp() != s0 {
		t.Error("stamp changed")
	}
	pidGone(t, filepath.Join(f.stubOut, "hang.pid"))
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("partial pack left after a cap kill: %v", err)
	}
	f.expectLogged(`^Failed in \d+ seconds: update exceeded the 2s cap \(rc=137\)$`)
}

func TestSkipProbeCapped(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-probe-timeout=2s")
	f.warm()

	// Capped twice: the check before the lock wait, then the fresh one on
	// the skip.
	r := f.requestAfterUpdate("HANG_PROBE=1", authHeader)
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("hung probe: %q, want 503", r.status())
	}
	if r.elapsed > 6*time.Second {
		t.Errorf("returned after %v", r.elapsed)
	}
	pidGone(t, filepath.Join(f.stubOut, "hang.pid"))
	f.expectLogged(`^Failed in \d+ seconds: credential check exceeded the 2s cap \(rc=124\)$`)
	f.expectEarlyFailure(`credential check exceeded the 2s cap`)
}

// Without TMPDIR the credential check can't set up its scratch repo. That is
// a local fault, not a refusal: the request waits, and the skip answers 503.
func TestSkipProbeSetupFailed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	if err := os.RemoveAll(f.tmp); err != nil {
		t.Fatal(err)
	}

	r := f.requestAfterUpdate(authHeader)
	want := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: could not set up the credential check\n"
	if r.out != want || r.rc != 1 {
		t.Errorf("rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': could not set up the credential check$`)
	if n := f.logged(`^Failed in 0 seconds: could not set up the credential check \(.*no such file or directory\)$`); n != 1 {
		t.Errorf("%d setup failures logged, want 1; got:\n%s", n, strings.Join(f.sink.messages(), "\n"))
	}
	if n := f.logged(`^Refused before waiting|^Skipped update`); n != 0 {
		t.Errorf("setup failure logged as a refusal or a skip")
	}
	f.expectEarlyFailure(`could not set up the credential check \(.*no such file or directory\)`)
	if n := f.count("probes") + f.count("updates"); n != 0 {
		t.Errorf("%d upstream commands", n)
	}
}

// A check before the lock wait that can't set up its scratch repo does not
// end the wait. The skip checks again, so the request is served if TMPDIR is
// back by then.
func TestEarlyProbeSetupFailedKeepsWaiting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	if err := os.RemoveAll(f.tmp); err != nil {
		t.Fatal(err)
	}

	release := f.holdLock()
	defer release()
	ch := f.requestAsync(authHeader)
	time.Sleep(time.Second)
	select {
	case r := <-ch:
		t.Fatalf("answered %q while the lock was held", r.status())
	default:
	}
	if err := os.MkdirAll(f.tmp, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := writeStamp(f.mirror()+".updated", time.Now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	release()
	if r := <-ch; !r.served() {
		t.Errorf("rc %d %q, want served", r.rc, r.status())
	}
	f.expectLogged(`^Skipped update of 'https://github.com/o/r.git': an update that started \d+ ms after this request arrived succeeded$`)
	if n := f.logged(`^Refused before waiting|^Failed|^Responding`); n != 0 {
		t.Errorf("logged a refusal or a failure")
	}
	f.expectEarlyFailure(`could not set up the credential check \(.*no such file or directory\)`)
	if n := f.count("probes"); n != 1 {
		t.Errorf("%d credential probes, want 1", n)
	}
	f.expectProbesInScratch()
	f.expectNoScratch()
}

// A credential check whose fetch can't be started never asked upstream, so it
// is not a refusal: the request waits, and the skip answers 503. Linux caps
// each environment string at 32 pages, and the fetch passes the credentials
// in a longer one than HTTP_AUTHORIZATION, so this header fits the handler
// and its git init but not the fetch, whose start fails with E2BIG.
func TestProbeStartFailed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()

	const name = "HTTP_AUTHORIZATION="
	auth := name + "Basic " + strings.Repeat("x", 32*os.Getpagesize()-len(name+"Basic ")-8)
	r := f.requestAfterUpdate(auth)
	want := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: could not set up the credential check\n"
	if r.out != want || r.rc != 1 {
		t.Errorf("rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': could not set up the credential check$`)
	if n := f.logged(`^Failed in 0 seconds: could not set up the credential check \(start git: .*argument list too long\)$`); n != 1 {
		t.Errorf("%d start failures logged, want 1; got:\n%s", n, strings.Join(f.sink.messages(), "\n"))
	}
	if n := f.logged(`^Refused before waiting|^Skipped update`); n != 0 {
		t.Errorf("start failure logged as a refusal or a skip")
	}
	f.expectEarlyFailure(`could not set up the credential check \(start git: .*argument list too long\)`)
	if n := f.count("probes") + f.count("updates"); n != 0 {
		t.Errorf("%d upstream commands", n)
	}
	f.expectNoScratch()
}

func TestStalledUpstreamAborted(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-low-speed-time=2")
	f.warm()
	s0 := f.stamp()

	// Answers with headers, then goes silent.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.Read(make([]byte, 65536))
				c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/x-git-upload-pack-advertisement\r\nTransfer-Encoding: chunked\r\n\r\n"))
				<-stop
			}()
		}
	}()
	f.setInsteadOf("http://" + ln.Addr().String() + "/")

	r := f.request(authHeader, "TMP_PACK="+f.tmpPack())
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("stalled update: %q, want 503", r.out)
	}
	if r.elapsed > 10*time.Second {
		t.Errorf("returned after %v, not by the low-speed abort", r.elapsed)
	}
	if f.stamp() != s0 {
		t.Error("stamp changed")
	}
	f.expectLogged(`Operation too slow`)
	f.expectLogged(`^Failed in \d+ seconds: upstream stalled or timed out \(rc=\d+\)$`)
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("partial pack left after a stall abort: %v", err)
	}
	f.expectLogged(`^Removed 1 tmp_pack files left by the failed fetch$`)
}

// statusUpstream answers every request with the status that starts its path,
// with a challenge for a 401, or with a ref advertisement that is not one for
// "garbage".
func statusUpstream(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := strings.Split(r.URL.Path, "/")[1]
		if first == "garbage" {
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("hello world\n"))
			return
		}
		code, _ := strconv.Atoi(first)
		if code == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUpstreamErrorStatus(t *testing.T) {
	t.Parallel()
	srv := statusUpstream(t)
	const (
		stalled  = `^Failed in \d+ seconds: upstream stalled or timed out \(rc=\d+\)$`
		failed   = `^Failed in \d+ seconds: upstream fetch failed \(rc=\d+\)$`
		notFound = `^Failed in \d+ seconds: repository not found upstream$`
		askAuth  = `^Failed in \d+ seconds, Requesting WWW-Authenticate$`
		refused  = `^Failed in \d+ seconds$`
	)
	cases := []struct {
		base   string
		creds  bool
		status string
		output string // what git says
		logged string
		reason string // of a 503
	}{
		{"http://127.0.0.1:1/", true, "503 Service Unavailable", `Failed to connect`, stalled, "upstream fetch stalled or timed out"},
		{srv.URL + "/502/", true, "503 Service Unavailable", `returned error: 502$`, stalled, "upstream fetch stalled or timed out"},
		{srv.URL + "/503/", true, "503 Service Unavailable", `returned error: 503$`, stalled, "upstream fetch stalled or timed out"},
		{srv.URL + "/418/", true, "503 Service Unavailable", `returned error: 418$`, failed, "upstream fetch failed"},
		{srv.URL + "/418/", false, "503 Service Unavailable", `returned error: 418$`, failed, "upstream fetch failed"},
		{srv.URL + "/garbage/", true, "503 Service Unavailable", `/info/refs not valid: is this a git repository\?$`, failed, "upstream fetch failed"},
		{srv.URL + "/garbage/", false, "503 Service Unavailable", `/info/refs not valid: is this a git repository\?$`, failed, "upstream fetch failed"},
		{srv.URL + "/401/", false, "401 Unauthorized", `^` + askpassMarker + `$`, askAuth, ""},
		{srv.URL + "/401/", true, "403 Forbidden", `^` + askpassMarker + `$`, refused, ""},
		{srv.URL + "/403/", false, "401 Unauthorized", `returned error: 403$`, askAuth, ""},
		{srv.URL + "/403/", true, "403 Forbidden", `returned error: 403$`, refused, ""},
		{srv.URL + "/404/", false, "401 Unauthorized", `^fatal: repository '.*/404/o/r.git/' not found$`, notFound, ""},
		{srv.URL + "/404/", true, "404 Not Found", `^fatal: repository '.*/404/o/r.git/' not found$`, notFound, ""},
	}

	// The same answers for an update and for a clone.
	for _, cold := range []bool{false, true} {
		f := newFixture(t)
		if !cold {
			f.warm()
		}
		for _, tc := range cases {
			name := fmt.Sprintf("%s, credentials %v, cold %v", strings.TrimPrefix(tc.base, srv.URL), tc.creds, cold)
			f.setInsteadOf(tc.base)
			f.sink.reset()
			env := []string{"TMP_PACK=" + f.tmpPack()}
			if tc.creds {
				env = append(env, authHeader)
			}
			r := f.request(env...)
			if r.status() != "Status: "+tc.status || r.rc != 1 {
				t.Errorf("%s: rc %d %q, want %q", name, r.rc, r.status(), tc.status)
			}
			if cold {
				f.expectLogged(`^Starting cache git clone of 'https://github.com/o/r.git'$`)
			} else {
				f.expectLogged(`^Updating cache git of 'https://github.com/o/r.git'$`)
			}
			f.expectLogged(tc.output)
			if f.logged(`^Failed in`) != 1 || f.logged(tc.logged) != 1 {
				t.Errorf("%s: want one Failed line matching %q", name, tc.logged)
			}
			if tc.reason != "" {
				want := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: " + tc.reason + "\n"
				if r.out != want {
					t.Errorf("%s: got\n%s", name, r.out)
				}
				f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': ` + tc.reason + `$`)
			} else {
				if strings.Contains(r.out, "Retry-After") {
					t.Errorf("%s: %s with Retry-After", name, tc.status)
				}
				if n := f.logged(`^Responding`); n != 0 {
					t.Errorf("%s: %s logged as a 503 or 500", name, tc.status)
				}
			}
			if tc.status == "404 Not Found" && r.out != "Status: 404 Not Found\nContent-Type: text/html\n\n<html><body>404 Not Found</body></html>\n" {
				t.Errorf("%s: got\n%s", name, r.out)
			}
			if tc.status == "401 Unauthorized" && !strings.Contains(r.out, "\nWWW-Authenticate: ") {
				t.Errorf("%s: 401 without a challenge:\n%s", name, r.out)
			}
			// Any failed update cleans up, whatever the answer.
			if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
				t.Errorf("%s: partial pack left after a failed update: %v", name, err)
			}
			if cold && isDir(f.mirror()) {
				t.Errorf("%s: failed clone left the mirror", name)
			}
		}
	}
}

// cutWriter passes through the first n bytes of a response, then drops the
// connection without ending the chunked body, as a clean FIN mid-response.
type cutWriter struct {
	http.ResponseWriter
	n int
}

func (w *cutWriter) Write(p []byte) (int, error) {
	if len(p) < w.n {
		w.n -= len(p)
		return w.ResponseWriter.Write(p)
	}
	w.ResponseWriter.Write(p[:w.n])
	w.ResponseWriter.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

func TestUpstreamClosesMidResponse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	// A pack well over the 1 MB the server lets through.
	big := make([]byte, 2<<20)
	rand.Read(big)
	if err := os.WriteFile(filepath.Join(f.work, "big"), big, 0o666); err != nil {
		t.Fatal(err)
	}
	f.git("-C", f.work, "add", "big")
	f.commit("big")
	s0 := f.stamp()

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{
		Path: realGit,
		Args: []string{"http-backend"},
		Env:  append(f.baseEnv(), "GIT_PROJECT_ROOT="+filepath.Join(f.dir, "up"), "GIT_HTTP_EXPORT_ALL=1"),
	}
	// The first path component picks what to cut: the upload-pack response
	// after 1 MB, or the ref advertisement after 20 bytes.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		r.URL.Path = "/" + rest
		switch {
		case mode == "pack" && r.Method == http.MethodPost:
			w = &cutWriter{w, 1 << 20}
		case mode == "refs" && strings.HasSuffix(rest, "/info/refs"):
			w = &cutWriter{w, 20}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct{ mode, logged string }{
		{"pack", `^error: RPC failed; curl 18 transfer closed with outstanding read data remaining$`},
		{"refs", `^fatal: unable to access '.*': transfer closed with outstanding read data remaining$`},
	} {
		f.setInsteadOf(srv.URL + "/" + tc.mode + "/")
		f.sink.reset()
		r := f.request(authHeader, "TMP_PACK="+f.tmpPack())
		if r.status() != "Status: 503 Service Unavailable" {
			t.Errorf("%s cut: %q, want 503", tc.mode, r.out)
		}
		f.expectLogged(tc.logged)
		f.expectLogged(`^Failed in \d+ seconds: upstream stalled or timed out \(rc=\d+\)$`)
		if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
			t.Errorf("%s cut: partial pack left: %v", tc.mode, err)
		}
		if f.stamp() != s0 {
			t.Errorf("%s cut: stamp changed", tc.mode)
		}
	}

	// The same server serves the update when nothing is cut.
	f.setInsteadOf(srv.URL + "/ok/")
	if r := f.request(authHeader); !r.served() {
		t.Errorf("uncut update: %q, want served", r.out)
	}
	if got, want := f.git("-C", f.mirror(), "rev-parse", "main"), f.git("-C", f.work, "rev-parse", "HEAD"); got != want {
		t.Errorf("mirror at %s, want %s", got, want)
	}
}

func TestGcRunningKeepsPartialPacks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.setInsteadOf("http://127.0.0.1:1/")

	// A gc --auto that `remote update` daemonized may still be writing it.
	gc := exec.Command("sleep", "60")
	if err := gc.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.mirror(), "gc.pid"), []byte(fmt.Sprintf("%d somehost", gc.Process.Pid)), 0o666); err != nil {
		t.Fatal(err)
	}
	if r := f.request(authHeader, "TMP_PACK="+f.tmpPack()); r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("got %q, want 503", r.status())
	}
	if _, err := os.Stat(f.tmpPack()); err != nil {
		t.Errorf("partial pack removed while gc runs: %v", err)
	}
	f.expectLogged(fmt.Sprintf(`^Skipped removing tmp_pack files: gc \(pid %d\) is running$`, gc.Process.Pid))

	// Once it is gone, gc.pid is stale and both cleanups go ahead: the kept
	// pack goes before the update, the one it leaves after it.
	gc.Process.Kill()
	gc.Wait()
	f.sink.reset()
	f.request(authHeader, "TMP_PACK="+f.tmpPack())
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("partial pack left after gc exited: %v", err)
	}
	f.expectLogged(`^Removed 1 tmp_pack files left by an earlier fetch$`)
	f.expectLogged(`^Removed 1 tmp_pack files left by the failed fetch$`)
}

// A clone killed by SIGKILL leaves a 0-ref mirror and the partial pack it was
// writing. The update that follows succeeds, so only the cleanup before it
// can remove that pack.
func TestKilledCloneLeftoverRemoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.zeroRefMirror()
	if err := os.WriteFile(f.tmpPack(), nil, 0o666); err != nil {
		t.Fatal(err)
	}

	if r := f.request(); !r.served() {
		t.Fatalf("0-ref mirror not served: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Succeeded in \d+ seconds, refs 0 -> 1$`)
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("killed clone's partial pack left: %v", err)
	}
	f.expectLogged(`^Removed 1 tmp_pack files left by an earlier fetch$`)
	if n := f.logged(`failed fetch`); n != 0 {
		t.Errorf("successful update logged %d failed-fetch cleanups", n)
	}
}

func TestKilledCloneLeftoverKeptWhileGcRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.zeroRefMirror()
	if err := os.WriteFile(f.tmpPack(), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	gc := exec.Command("sleep", "60")
	if err := gc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gc.Process.Kill(); gc.Wait() })
	if err := os.WriteFile(filepath.Join(f.mirror(), "gc.pid"), []byte(fmt.Sprintf("%d somehost", gc.Process.Pid)), 0o666); err != nil {
		t.Fatal(err)
	}

	if r := f.request(); !r.served() {
		t.Fatalf("0-ref mirror not served: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Succeeded in \d+ seconds, refs 0 -> 1$`)
	if _, err := os.Stat(f.tmpPack()); err != nil {
		t.Errorf("partial pack removed while gc runs: %v", err)
	}
	f.expectLogged(fmt.Sprintf(`^Skipped removing tmp_pack files: gc \(pid %d\) is running$`, gc.Process.Pid))
	if n := f.logged(`^Removed `); n != 0 {
		t.Errorf("logged %d removals while gc runs", n)
	}
}

func TestZeroRefMirrorUpdateUncapped(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-update-timeout=1s", "-update-kill-after=1s")
	f.zeroRefMirror()

	// Its update is a cold fetch of the whole repo, so the cap must not cut it
	// short.
	if r := f.request("SLOW_UPDATE=3"); !r.served() {
		t.Fatalf("0-ref mirror not served: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Updating cache git of 'https://github.com/o/r.git'$`)
	f.expectLogged(`^Succeeded in \d+ seconds, refs 0 -> 1$`)

	// With refs, the same update hits the cap.
	f.sink.reset()
	if r := f.request("SLOW_UPDATE=3"); r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("slow update with refs: %q, want 503", r.status())
	}
	f.expectLogged(`^Failed in \d+ seconds: update exceeded the 1s cap \(rc=124\)$`)
}

func TestUpdateKilledBySignal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.zeroRefMirror()

	// Uncapped, so SIGKILL came from outside, e.g. the OOM killer.
	r := f.request("KILL_UPDATE=1", "TMP_PACK="+f.tmpPack(), authHeader)
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("killed update: %q, want 503", r.status())
	}
	f.expectLogged(`^Failed in \d+ seconds: killed by signal 9 \(rc=137\)$`)
	if n := f.logged(`cap|upstream stalled`); n != 0 {
		t.Errorf("killed update logged as a cap kill or stall")
	}
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("partial pack left after a killed update: %v", err)
	}
	f.expectLogged(`^Removed 1 tmp_pack files left by the failed fetch$`)
}

func TestCappedUpdateKilledBySignal(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-update-timeout=10s")
	f.warm()

	// SIGKILL well before the cap is not a cap kill, though the status is the
	// same as after the kill-after.
	r := f.request("KILL_UPDATE_AFTER=1", "TMP_PACK="+f.tmpPack(), authHeader)
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("killed update: %q, want 503", r.status())
	}
	if r.elapsed > 5*time.Second {
		t.Errorf("returned after %v", r.elapsed)
	}
	f.expectLogged(`^Failed in \d+ seconds: killed by signal 9 \(rc=137\)$`)
	if n := f.logged(`cap|upstream stalled`); n != 0 {
		t.Errorf("killed update logged as a cap kill or stall")
	}
	if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
		t.Errorf("partial pack left after a killed update: %v", err)
	}
}

func TestSkipProbeKilledBySignal(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "-probe-timeout=10s")
	f.warm()

	r := f.requestAfterUpdate("KILL_PROBE_AFTER=1", authHeader)
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("killed probe: %q, want 503", r.status())
	}
	if r.elapsed > 5*time.Second {
		t.Errorf("returned after %v", r.elapsed)
	}
	f.expectEarlyFailure(`killed by signal 9`)
	f.expectLogged(`^Failed in \d+ seconds: killed by signal 9 \(rc=137\)$`)
	if n := f.logged(`cap|upstream stalled`); n != 0 {
		t.Errorf("killed probe logged as a cap kill or stall")
	}
}

// expectBroken checks that a request is answered with a 500 for reason, with
// or without credentials, and runs no upstream command.
func (f *fixture) expectBroken(reason string) {
	f.t.Helper()
	want := "Status: 500 Internal Server Error\nContent-Type: text/plain\n\ngit cache broken: " + reason + "\n"
	for _, env := range [][]string{nil, {authHeader}} {
		f.sink.reset()
		if r := f.request(env...); r.out != want || r.rc != 1 {
			f.t.Errorf("credentials %v: rc %d\n%s", env, r.rc, r.out)
		}
		f.expectLogged(`^Responding 500 for 'https://github.com/o/r.git': ` + reason + `$`)
		if n := f.logged(`^Failed in|^Responding 503`); n != 0 {
			f.t.Errorf("credentials %v: logged as an upstream failure", env)
		}
	}
	if n := f.count("updates") + f.count("probes"); n != 0 {
		f.t.Errorf("%d upstream commands", n)
	}
}

func TestNotAGitRepositoryRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := os.MkdirAll(f.mirror(), 0o777); err != nil {
		t.Fatal(err)
	}
	f.expectBroken("cache path is not a git repository")
	f.expectLogged(`^Cache path '` + regexp.QuoteMeta(f.mirror()) + `' is not a git repository, refusing to serve$`)
}

func TestMirrorConfigNotRepaired(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.git("-C", f.mirror(), "config", "--unset", "remote.origin.mirror")
	// git config then fails to take its lock.
	if err := os.WriteFile(filepath.Join(f.mirror(), "config.lock"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	f.expectBroken("mirror config could not be repaired")
	f.expectLogged(`^Refusing to serve 'https://github.com/o/r.git': mirror config could not be repaired$`)
}

// expectGitUnrun checks that a request whose local git command in the mirror
// was killed gets a 503 with Retry-After, not a 500, and runs no upstream
// command.
func (f *fixture) expectGitUnrun(env ...string) {
	f.t.Helper()
	want := "Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: could not run git in the mirror\n"
	if r := f.request(env...); r.out != want || r.rc != 1 {
		f.t.Errorf("rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r.git': could not run git in the mirror$`)
	if n := f.logged(`^Could not run git in '` + regexp.QuoteMeta(f.mirror()) + `': signal: killed$`); n != 1 {
		f.t.Errorf("%d killed git commands logged, want 1; got:\n%s", n, strings.Join(f.sink.messages(), "\n"))
	}
	// Dashboards count lines like these as failed requests or refusals; the
	// Responding 503 line already covers this one.
	if n := f.logged(`^Failed in [0-9]+ seconds(:|$)|(?i)responding 50[03]`); n != 1 {
		f.t.Errorf("%d lines read as a failed request, want 1", n)
	}
	if n := f.logged(`^Refus(ing|ed before waiting)|^Cache path|^Responding 500`); n != 0 {
		f.t.Errorf("killed git command logged as a broken mirror or a refusal")
	}
	if n := f.count("updates") + f.count("probes"); n != 0 {
		f.t.Errorf("%d upstream commands", n)
	}
}

func TestRevParseKilled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	before := snapshot(t, f.mirror())

	f.expectGitUnrun("KILL_REV_PARSE=1", authHeader)
	if after := snapshot(t, f.mirror()); after != before {
		t.Errorf("mirror changed:\n%s\nwant:\n%s", after, before)
	}
	if r := f.request(); !r.served() {
		t.Errorf("mirror not served afterwards: rc %d\n%s", r.rc, r.out)
	}
}

func TestConfigGetKilled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.git("-C", f.mirror(), "config", "--unset", "remote.origin.mirror")
	config, err := os.ReadFile(filepath.Join(f.mirror(), "config"))
	if err != nil {
		t.Fatal(err)
	}

	f.expectGitUnrun("KILL_CONFIG_GET=1", authHeader)
	if n := f.logged(`^Repairing`); n != 0 {
		t.Errorf("repaired a key whose value git could not read")
	}
	if got, _ := os.ReadFile(filepath.Join(f.mirror(), "config")); !bytes.Equal(got, config) {
		t.Errorf("config written:\n%s\nwant:\n%s", got, config)
	}
}

func TestConfigSetKilled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.git("-C", f.mirror(), "config", "--unset", "remote.origin.mirror")

	f.expectGitUnrun("KILL_CONFIG_SET=1", authHeader)
	f.expectLogged(`^Repairing remote.origin.mirror of '` + regexp.QuoteMeta(f.mirror()) + `' \(was 'unset', now 'true'\)$`)
}

func TestMirrorConfigRepaired(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.git("-C", f.mirror(), "config", "--unset", "remote.origin.mirror")
	f.git("-C", f.mirror(), "config", "remote.origin.url", "https://github.com/o/other.git")
	f.git("-C", f.mirror(), "config", "http.extraheader", "Authorization: stale")

	f.commit("two")
	if r := f.request(); !r.served() {
		t.Fatalf("not served: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`^Repairing remote.origin.url of '` + regexp.QuoteMeta(f.mirror()) +
		`' \(was 'https://github.com/o/other.git', now 'https://github.com/o/r.git'\)$`)
	f.expectLogged(`^Repairing remote.origin.mirror of '` + regexp.QuoteMeta(f.mirror()) + `' \(was 'unset', now 'true'\)$`)
	if n := f.logged(`^Repairing remote.origin.fetch`); n != 0 {
		t.Errorf("repaired an intact key")
	}
	if got, want := f.git("-C", f.mirror(), "rev-parse", "main"), f.git("-C", f.work, "rev-parse", "HEAD"); got != want {
		t.Errorf("mirror at %s, upstream at %s", got, want)
	}
	cmd := exec.Command("git", "-C", f.mirror(), "config", "--get-all", "http.extraheader")
	cmd.Env = append(f.baseEnv(), "PATH="+os.Getenv("PATH"))
	if out, _ := cmd.Output(); len(out) != 0 {
		t.Errorf("persisted header left in place: %q", out)
	}
}

// A stand-in git-http-backend that reports what it was started with.
const fakeBackend = `#!/bin/bash
echo "Status: 200 OK"
echo
echo "argv0=$0"
env | grep -E '^(GIT_|PATH=)' | sort
ls -l /proc/$$/fd | grep -c '\.lock$' | sed 's/^/lockfds=/'
`

func TestBackendEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	fake := filepath.Join(f.dir, "fake-core")
	if err := os.MkdirAll(fake, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, "git-http-backend"), []byte(fakeBackend), 0o755); err != nil {
		t.Fatal(err)
	}

	r := f.request("FAKE_EXEC_PATH="+fake, authHeader)
	for _, want := range []string{
		"argv0=" + fake + "/git-http-backend",
		"GIT_PROJECT_ROOT=" + f.cache,
		"GIT_HTTP_EXPORT_ALL=1",
		"PATH=" + fake + ":" + f.stubDir + ":",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=pack.threads",
		"GIT_CONFIG_VALUE_0=2",
		"GIT_CONFIG_KEY_1=pack.windowMemory",
		"GIT_CONFIG_VALUE_1=64m",
		"lockfds=0",
	} {
		if !strings.Contains(r.out, "\n"+want) {
			t.Errorf("backend output lacks %q:\n%s", want, r.out)
		}
	}
	f.expectLogged(`^Succeeded in`)

	// upload-pack requests go straight to the backend.
	f.sink.reset()
	f.resetCounts()
	r = f.requestPath("/github.com/o/r.git/git-upload-pack", "FAKE_EXEC_PATH="+fake)
	if r.rc != 0 || !strings.Contains(r.out, "\nGIT_PROJECT_ROOT="+f.cache) {
		t.Errorf("upload-pack not handed to the backend: rc %d\n%s", r.rc, r.out)
	}
	if n := len(f.sink.messages()) + f.count("updates") + f.count("probes"); n != 0 {
		t.Errorf("upload-pack touched upstream or logged: %d", n)
	}
}

func TestWithoutPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, err := exec.LookPath("/usr/bin/git"); err != nil {
		t.Skip("git not in the default search path")
	}
	// As under fcgiwrap: the environment holds only the CGI params.
	args := []string{"-cache-root", f.cache, "-syslog-socket", f.sink.path}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(f.baseEnv(),
		runAsHandler+"=1",
		"PATH_INFO=/github.com/o/r.git/info/refs",
		"REQUEST_METHOD=GET",
		"QUERY_STRING=service=git-upload-pack")
	out, err := cmd.Output()
	if r := (response{out: string(out), rc: exitStatus(err)}); !r.served() {
		t.Errorf("not served without PATH: rc %d\n%s", r.rc, r.out)
	}
}
