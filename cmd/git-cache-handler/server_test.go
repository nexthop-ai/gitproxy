// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const uploadPack = "/github.com/o/r.git/git-upload-pack"

// fakeCore returns the environment that makes script the git-http-backend.
func (f *fixture) fakeCore(script string) string {
	f.t.Helper()
	dir := filepath.Join(f.dir, "fake-core")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		f.t.Fatal(err)
	}
	script = "#!/bin/bash\nprintf 'Content-Type: text/plain\\n\\n'\n" + script
	if err := os.WriteFile(filepath.Join(dir, "git-http-backend"), []byte(script), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return "FAKE_EXEC_PATH=" + dir
}

func (s *testServer) health() string {
	return strings.TrimSpace(asCGI(s.t, s.request(healthPath, nil, nil)))
}

// The repository is the one nginx matched its location against, not the one
// the client's spelling of the URL starts with.
func TestServerUsesNormalizedPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	s := f.startServer(nil)
	const path = "/github.com/o/r.git/info/refs"
	out := s.request(path, map[string]string{"REQUEST_URI": "/evil.example.com/x/../../github.com/o/r.git/info/refs?service=git-upload-pack"}, nil)
	if !(response{out: out}).served() {
		t.Errorf("not served:\n%s", out)
	}
	if _, err := os.Stat(f.mirror()); err != nil {
		t.Error(err)
	}
	f.expectLogged(`^Starting cache git clone of 'https://github.com/o/r.git'$`)

	out = s.request(path, map[string]string{"DOCUMENT_URI": ""}, nil)
	if !strings.HasPrefix(out, "Status: 500 ") || !strings.Contains(out, "DOCUMENT_URI") {
		t.Errorf("without DOCUMENT_URI:\n%s", out)
	}
}

// nginx leaves CONTENT_LENGTH empty for a chunked request it doesn't buffer.
func TestServerBodyWithoutLength(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	s := f.startServer([]string{f.fakeCore(`echo "length=$CONTENT_LENGTH"; cat`)})
	body := strings.Repeat("0123456789", 20000)
	out := s.request(uploadPack, map[string]string{"REQUEST_METHOD": "POST", "CONTENT_LENGTH": ""}, []byte(body))
	if !strings.HasSuffix(out, "length=\n"+body) {
		t.Errorf("body lost: got %d bytes", len(out))
	}
	out = s.request(uploadPack, map[string]string{"REQUEST_METHOD": "POST", "CONTENT_LENGTH": "200000"}, []byte(body))
	if !strings.HasSuffix(out, "length=200000\n"+body) {
		t.Errorf("with a length: got %d bytes", len(out))
	}
}

func TestServerStreams(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	s := f.startServer([]string{f.fakeCore("echo keepalive; sleep 2; echo pack")})
	c, err := s.send(nginxParams(uploadPack, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	r := &fcgiStdout{r: c}
	var out string
	buf := make([]byte, 4096)
	for !strings.Contains(out, "keepalive") {
		n, err := r.Read(buf)
		if err != nil {
			t.Fatalf("%v after %q", err, out)
		}
		out += string(buf[:n])
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("first output after %v", d)
	}
	if rest, err := io.ReadAll(r); err != nil || !strings.Contains(string(rest), "pack") {
		t.Errorf("rest %q, %v", rest, err)
	}
}

func TestServerLimitsPacks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	s := f.startServer([]string{f.fakeCore("sleep 1")}, "-max-serving=2", "-lock-wait=1500ms")
	start := time.Now()
	type result struct {
		out     string
		elapsed time.Duration
	}
	ch := make(chan result, 5)
	for i := 0; i < cap(ch); i++ {
		go func() {
			out := s.request(uploadPack, nil, nil)
			ch <- result{out, time.Since(start)}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	if h := s.health(); !strings.HasSuffix(h, "ok") || time.Since(start) > 800*time.Millisecond {
		t.Errorf("health check held up by packs: %q", h)
	}
	// Two at a time, a second each: the fifth would start after two seconds.
	var early, late, refused int
	for i := 0; i < cap(ch); i++ {
		switch r := <-ch; {
		case strings.HasPrefix(r.out, "Status: 503 "):
			refused++
		case r.elapsed < 1500*time.Millisecond:
			early++
		default:
			late++
		}
	}
	if early != 2 || late != 2 || refused != 1 {
		t.Errorf("%d served at once, %d after waiting, %d refused; want 2, 2, 1", early, late, refused)
	}
	waited := f.logged(`^Waited \d{3,4} ms to serve 'https://github.com/o/r.git'$`)
	busy := f.logged(`^Responding 503 for 'https://github.com/o/r.git': too many requests$`)
	if waited != 2 || busy != 1 || len(f.sink.messages()) != 3 {
		t.Errorf("want 2 waits and 1 refusal logged; got:\n%s", strings.Join(f.sink.messages(), "\n"))
	}
}

// The backend runs in another directory than the server.
func TestServerRelativeCacheRoot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Rel(wd, f.cache)
	if err != nil {
		t.Fatal(err)
	}
	s := f.startServer(nil, "-cache-root", root)
	if out := s.request("/github.com/o/r.git/info/refs", nil, nil); !(response{out: out}).served() {
		t.Errorf("got %q", out)
	}
}

// A blocked flock(2) occupies a thread until the lock is released, long after
// its request was answered.
func TestServerLockWaitersShareFlock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	release := f.holdLock()
	defer release()
	s := f.startServer(nil, "-lock-wait=500ms")
	const n = 60
	ch := make(chan string, n)
	for i := 0; i < n; i++ {
		go func() { ch <- s.request("/github.com/o/r.git/info/refs", nil, nil) }()
	}
	for i := 0; i < n; i++ {
		if out := <-ch; !strings.HasPrefix(out, "Status: 503 ") {
			t.Errorf("got %q, want 503", out)
		}
	}
	// Each has a descriptor of its own.
	fds, err := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", s.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	waits := 0
	for _, fd := range fds {
		if name, _ := os.Readlink(fd); strings.HasSuffix(name, ".lock") {
			waits++
		}
	}
	if waits > 2 {
		t.Errorf("%d waits for the lock go on after their requests", waits)
	}
	release()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if out := s.request("/github.com/o/r.git/info/refs", nil, nil); (response{out: out}).served() {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("not served once the lock is free: %q", out)
		}
	}
}

// Neither a lock held by another process nor a queue behind it outlasts the
// drain timeout.
func TestServerAbortsLockWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	defer f.holdLock()()
	s := f.startServer(nil, "-drain-timeout=100ms")
	ch := make(chan string, 3)
	for i := 0; i < cap(ch); i++ {
		go func() { ch <- s.request("/github.com/o/r.git/info/refs", nil, nil) }()
	}
	time.Sleep(time.Second)
	start := time.Now()
	s.stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stopped after %v", d)
	}
	for i := 0; i < cap(ch); i++ {
		if out := <-ch; !strings.HasPrefix(out, "Status: 503 ") {
			t.Errorf("got %q, want 503", out)
		}
	}
	if n := f.logged(`^Failed to acquire lock`); n != 0 {
		t.Errorf("shutdown logged as %d lock timeouts", n)
	}
}

func TestServerLimitsChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	defer f.holdLock()()
	s := f.startServer([]string{"SLOW_PROBE=1"}, "-max-serving=1", "-lock-wait=1500ms")
	start := time.Now()
	ch := make(chan string, 6)
	for i := 0; i < cap(ch); i++ {
		go func() { ch <- s.request("/github.com/o/r.git/info/refs", nil, nil) }()
	}
	for i := 0; i < cap(ch); i++ {
		if out := <-ch; !strings.HasPrefix(out, "Status: 503 ") {
			t.Errorf("got %q, want 503", out)
		}
	}
	// The second check starts within the lock wait and ends after it.
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("answered after %v", d)
	}
	if n := f.count("probes"); n > 2 {
		t.Errorf("%d credential checks, want at most 2", n)
	}
	f.expectLogged(`^Waited \d{3,4} ms to check the credentials for 'https://github.com/o/r.git'$`)
	f.expectLogged(`failed: could not set up the credential check \(too many credential checks\), waiting anyway$`)
}

// Slots for clones and updates are shared by all repositories. Holding them
// doesn't keep cached packs from being served.
func TestServerLimitsUpdates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	f.git("clone", "-q", "--bare", f.upstream, filepath.Join(filepath.Dir(f.upstream), "r2.git"))
	f.sink.reset()
	s := f.startServer([]string{"SLOW_UPDATE=2", f.fakeCore("echo served")}, "-max-updates=1")
	update := make(chan string, 1)
	go func() { update <- s.request("/github.com/o/r.git/info/refs", nil, nil) }()
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	if out := s.request(uploadPack, nil, nil); !strings.HasSuffix(out, "served\n") || time.Since(start) > time.Second {
		t.Errorf("pack held up by an update: %v, %q", time.Since(start), out)
	}
	if out := s.request("/github.com/o/r2.git/info/refs", nil, nil); !strings.HasSuffix(out, "served\n") {
		t.Errorf("clone after waiting: %q", out)
	}
	if out := <-update; !strings.HasSuffix(out, "served\n") {
		t.Errorf("update: %q", out)
	}
	f.expectLogged(`^Waited \d{3,4} ms to update 'https://github.com/o/r2.git'$`)
}

func TestServerRefusesUpdates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	s := f.startServer([]string{"SLOW_UPDATE=2"}, "-max-updates=1", "-lock-wait=500ms")
	update := make(chan string, 1)
	go func() { update <- s.request("/github.com/o/r.git/info/refs", nil, nil) }()
	time.Sleep(500 * time.Millisecond)
	if out := s.request("/github.com/o/r2.git/info/refs", nil, nil); !strings.HasPrefix(out, "Status: 503 ") {
		t.Errorf("got %q, want 503", out)
	}
	f.expectLogged(`^Responding 503 for 'https://github.com/o/r2.git': too many clones and updates$`)
	if out := <-update; !strings.HasPrefix(out, "Status: 200 ") {
		t.Errorf("update: %q", out)
	}
}

func TestServerDrains(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	s := f.startServer([]string{f.fakeCore("sleep 2; echo done")}, "-drain-delay=1s")
	if h := s.health(); h != "Content-Type: text/plain\n\nok" {
		t.Errorf("health: %q", h)
	}
	running := make(chan string, 2)
	request := func() { running <- s.request(uploadPack, nil, nil) }
	go request()
	time.Sleep(300 * time.Millisecond)
	s.signal()
	time.Sleep(200 * time.Millisecond)
	if h := s.health(); !strings.HasPrefix(h, "Status: 503 ") {
		t.Errorf("health while stopping: %q", h)
	}
	go request() // still taken during the drain delay
	for i := 0; i < cap(running); i++ {
		if out := <-running; !strings.HasSuffix(out, "done\n") {
			t.Errorf("request cut off by the shutdown: %q", out)
		}
	}
	s.stop()
}

// An update goes on when its client goes away, so it holds up the shutdown
// like one whose client is still there.
func TestServerDrainsAbandonedUpdate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.warm()
	s := f.startServer([]string{"SLOW_UPDATE=2"})
	c, err := s.send(nginxParams("/github.com/o/r.git/info/refs", nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	c.Close()
	s.stop()
	f.expectLogged(`^Succeeded in`)
}

// Past the drain timeout a clone is terminated rather than killed, so that git
// removes what it has so far; a partial mirror would need an operator.
func TestServerAbortsClone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hang, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hang.Close()
	f.setInsteadOf("http://" + hang.Addr().String() + "/")

	s := f.startServer(nil, "-drain-timeout=500ms")
	ch := make(chan string, 2)
	for i := 0; i < cap(ch); i++ {
		go func() { ch <- s.request("/github.com/o/r.git/info/refs", nil, nil) }()
	}
	for deadline := time.Now().Add(5 * time.Second); f.logged(`^Starting cache git clone`) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no clone started")
		}
	}
	s.stop()
	for i := 0; i < cap(ch); i++ {
		if out := <-ch; !strings.HasPrefix(out, "Status: 503 ") {
			t.Errorf("got %q, want 503", out)
		}
	}
	if _, err := os.Stat(f.mirror()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("partial clone left behind: %v", err)
	}
	f.expectLogged(`^Failed in \d+ seconds: killed by signal 15 \(rc=143\)$`)
}

func TestHealthCacheRoot(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	f := newFixture(t)
	if r := f.requestPath(healthPath); r.out != "Status: 200 OK\nContent-Type: text/plain\n\nok\n" && !fastCGIMode {
		t.Errorf("got %q", r.out)
	}
	if err := os.Chmod(f.cache, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(f.cache, 0o777)
	if r := f.requestPath(healthPath); r.status() != "Status: 503 Service Unavailable" {
		t.Errorf("read-only cache root: %q", r.out)
	}
}

func TestListen(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "gp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	name := filepath.Join(dir, "s.sock")
	l, err := listen(name)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(name); err != nil || fi.Mode().Perm() != 0o660 {
		t.Errorf("socket mode %v, %v", fi.Mode(), err)
	}
	if _, err := listen(name); err == nil {
		t.Error("took over the socket of a running server")
	}
	// As after a kill: the socket stays.
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	// A child another test is starting may hold the listener for a moment.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if l, err = listen(name); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("stale socket: %v", err)
		}
	}
	l.Close()

	if err := os.WriteFile(name, []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(name); err == nil {
		t.Error("replaced a file that is not a socket")
	}
}

func TestListenSystemd(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir, err := os.MkdirTemp("/tmp", "gp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	s := &testServer{t: t, socket: filepath.Join(dir, "s.sock"), exited: make(chan struct{})}
	l, err := net.Listen("unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	lf, err := l.(*net.UnixListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	s.cmd = exec.Command("sh", "-c", `LISTEN_PID=$$ LISTEN_FDS=1 exec "$0" -listen systemd -cache-root "$1"`, os.Args[0], f.cache)
	s.cmd.Env = append(f.baseEnv(), runAsHandler+"=1", "PATH="+f.stubDir+":"+os.Getenv("PATH"),
		"STUB_OUT="+f.stubOut, f.fakeCore("env"))
	s.cmd.ExtraFiles = []*os.File{lf}
	s.cmd.Stderr = &s.stderr
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		s.rc = exitStatus(s.cmd.Wait())
		close(s.exited)
	}()
	if out := s.request(uploadPack, nil, nil); !strings.Contains(out, "GIT_PROJECT_ROOT=") || strings.Contains(out, "LISTEN_") {
		t.Errorf("got\n%s", out)
	}
	s.stop()
	// systemd keeps the socket for the next server.
	if c, err := net.Dial("unix", s.socket); err != nil {
		t.Errorf("socket gone after the server stopped: %v", err)
	} else {
		c.Close()
	}
}

// flakyListener fails with EMFILE before each connection.
type flakyListener struct {
	net.Listener
	fail bool
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fail = !l.fail; l.fail {
		return nil, &net.OpError{Op: "accept", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

func TestAcceptRetries(t *testing.T) {
	t.Parallel()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{}
	l := &listener{&flakyListener{Listener: inner}, s}
	client, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	c.Close()
	if n := s.active.Load(); n != 0 {
		t.Errorf("%d active after closing twice", n)
	}
	inner.Close()
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("closed listener: %v", err)
	}
}
