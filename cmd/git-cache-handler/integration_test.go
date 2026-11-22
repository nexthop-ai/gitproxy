package main

// End-to-end tests: the handler runs as a CGI process (this test binary,
// re-executed) against a local bare upstream, with real git, real
// git-http-backend and real flock. A stub `git` first on PATH can slow down
// or hang `remote update` or the credential probe, can leave a partial pack
// behind, can SIGKILL an update, and records updates and credential probes.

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
	if os.Getenv(runAsHandler) != "" {
		os.Unsetenv(runAsHandler)
		main()
	}
	os.Exit(m.Run())
}

const stubGit = `#!/bin/bash
for a in "$@"; do
  if [ "$a" = update ]; then
    [ -n "$TMP_PACK" ] && : > "$TMP_PACK"
    [ -n "$KILL_UPDATE" ] && kill -KILL $$
    [ -n "$KILL_UPDATE_AFTER" ] && { sleep "$KILL_UPDATE_AFTER"; kill -KILL $$; }
    [ -n "$IGNORE_TERM" ] && trap '' TERM
    if [ -n "$HANG_UPDATE" ]; then echo $$ > "$STUB_OUT/hang.pid"; exec sleep 1000; fi
    [ -n "$SLOW_UPDATE" ] && sleep "$SLOW_UPDATE"
    echo update >> "$STUB_OUT/updates"
  fi
  [ "$a" = --dry-run ] && [ -n "$KILL_PROBE_AFTER" ] && { sleep "$KILL_PROBE_AFTER"; kill -KILL $$; }
  if [ "$a" = --dry-run ] && [ -n "$HANG_PROBE" ]; then echo $$ > "$STUB_OUT/hang.pid"; exec sleep 1000; fi
  [ "$a" = --dry-run ] && echo probe >> "$STUB_OUT/probes"
  if [ "$a" = --exec-path ] && [ -n "$FAKE_EXEC_PATH" ]; then echo "$FAKE_EXEC_PATH"; exit 0; fi
done
exec %s "$@"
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
	sink      *syslogSink
	flags     []string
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
		sink:      newSyslogSink(t),
		flags:     flags,
	}
	for _, d := range []string{f.cache, f.stubOut, f.stubDir} {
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
	os.Remove(filepath.Join(f.stubOut, "updates"))
	os.Remove(filepath.Join(f.stubOut, "probes"))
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

// request runs the handler for an info/refs request, as fcgiwrap would.
func (f *fixture) request(env ...string) response {
	f.t.Helper()
	return f.requestPath("/github.com/o/r.git/info/refs", env...)
}

func (f *fixture) requestPath(pathInfo string, env ...string) response {
	f.t.Helper()
	args := append([]string{"-cache-root", f.cache, "-syslog-socket", f.sink.path}, f.flags...)
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(f.baseEnv(),
		runAsHandler+"=1",
		"PATH="+f.stubDir+":"+os.Getenv("PATH"),
		"STUB_OUT="+f.stubOut,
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

	// A failed update answers 401 without credentials, 403 with, and leaves
	// the stamp alone.
	if err := os.Rename(f.upstream, f.upstream+".gone"); err != nil {
		t.Fatal(err)
	}
	f.sink.reset()
	r = f.request()
	want401 := "Status: 401 Unauthorized\nContent-Type: text/html\nWWW-Authenticate: Basic realm=\"Git\", charset=\"UTF-8\"\n\n<html><body>401 Unauthorized</body></html>\n"
	if r.out != want401 || r.rc != 1 {
		t.Errorf("failed update: rc %d\n%s", r.rc, r.out)
	}
	f.expectLogged(`does not appear to be a git repository$`)
	f.expectLogged(`^Failed in \d+ seconds, Requesting WWW-Authenticate$`)
	r = f.request(authHeader)
	if r.status() != "Status: 403 Forbidden" {
		t.Errorf("failed update with credentials: %q", r.status())
	}
	f.expectLogged(`^Failed in \d+ seconds$`)
	if f.stamp() != s2 {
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
	if n := f.count("probes"); n != 1 {
		t.Errorf("%d credential probes, want 1", n)
	}
	if n := f.logged(`^Skipped update of 'https://github.com/o/r.git': an update that started \d+ ms after this request arrived succeeded$`); n != 1 {
		t.Errorf("%d skips logged, want 1", n)
	}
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
	if r := f.requestAfterUpdate(); r.status() != "Status: 401 Unauthorized" {
		t.Errorf("failed probe on skip path: %q, want 401", r.status())
	}
	if f.logged(`^Skipped update`) != 0 {
		t.Error("failed probe logged a skip")
	}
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

	r := f.requestAfterUpdate("HANG_PROBE=1", authHeader)
	if r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("hung probe: %q, want 503", r.status())
	}
	if r.elapsed > 4*time.Second {
		t.Errorf("returned after %v", r.elapsed)
	}
	pidGone(t, filepath.Join(f.stubOut, "hang.pid"))
	f.expectLogged(`^Failed in \d+ seconds: credential check exceeded the 2s cap \(rc=124\)$`)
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

func TestUnavailableUpstream(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()

	// Answers every request with the status that starts its path.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[1])
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		base, status, logged string
	}{
		{"http://127.0.0.1:1/", "Status: 503 Service Unavailable", `Failed to connect`},
		{srv.URL + "/502/", "Status: 503 Service Unavailable", `returned error: 502$`},
		{srv.URL + "/503/", "Status: 503 Service Unavailable", `returned error: 503$`},
		{srv.URL + "/403/", "Status: 403 Forbidden", `returned error: 403$`},
		{srv.URL + "/404/", "Status: 403 Forbidden", `not found$`},
	} {
		f.setInsteadOf(tc.base)
		f.sink.reset()
		r := f.request(authHeader, "TMP_PACK="+f.tmpPack())
		if r.status() != tc.status || r.rc != 1 {
			t.Errorf("%s: rc %d %q, want %q", tc.base, r.rc, r.status(), tc.status)
		}
		f.expectLogged(tc.logged)
		unavailable := f.logged(`^Failed in \d+ seconds: upstream stalled or timed out \(rc=\d+\)$`) == 1
		if want := tc.status != "Status: 403 Forbidden"; unavailable != want {
			t.Errorf("%s: logged as unavailable %v, want %v", tc.base, unavailable, want)
		}
		// Any failed update cleans up, the auth path included.
		if _, err := os.Stat(f.tmpPack()); !os.IsNotExist(err) {
			t.Errorf("%s: partial pack left after a failed update: %v", tc.base, err)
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
	f.expectLogged(`^Failed in \d+ seconds: killed by signal 9 \(rc=137\)$`)
	if n := f.logged(`cap|upstream stalled`); n != 0 {
		t.Errorf("killed probe logged as a cap kill or stall")
	}
}

func TestNotAGitRepositoryRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := os.MkdirAll(f.mirror(), 0o777); err != nil {
		t.Fatal(err)
	}
	if r := f.request(authHeader); r.status() != "Status: 403 Forbidden" {
		t.Errorf("got %q, want 403", r.status())
	}
	f.expectLogged(`^Cache path '` + regexp.QuoteMeta(f.mirror()) + `' is not a git repository, refusing to serve$`)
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
