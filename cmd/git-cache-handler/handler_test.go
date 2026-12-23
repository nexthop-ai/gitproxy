// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestNewRepo(t *testing.T) {
	for _, tc := range []struct {
		pathInfo, url, path string
	}{
		{"/github.com/o/r.git/info/refs", "https://github.com/o/r.git", "/c/github.com/o/r.git"},
		{"/github.com/o/r.git/git-upload-pack", "https://github.com/o/r.git", "/c/github.com/o/r.git"},
		{"///github.com/o/r/info/refs", "https://github.com/o/r", "/c/github.com/o/r"},
		{"/github.com/o/r.git", "https://github.com/o/r.git", "/c/github.com/o/r.git"},
		// Only one suffix is stripped.
		{"/h/o/r/info/refs/info/refs", "https://h/o/r/info/refs", "/c/h/o/r/info/refs"},
		{"", "https://", "/c/"},
	} {
		r := newRepo("/c", tc.pathInfo)
		if r.url != tc.url || r.path != tc.path || r.lockFile != tc.path+".lock" || r.stamp != tc.path+".updated" {
			t.Errorf("newRepo(%q) = %+v, want url %q path %q", tc.pathInfo, r, tc.url, tc.path)
		}
	}
}

func TestIsInfoRefs(t *testing.T) {
	for in, want := range map[string]bool{
		"/github.com/o/r.git/info/refs":       true,
		"/github.com/o/r.git/git-upload-pack": false,
		"/github.com/o/r.git/info/refs/":      false,
		"":                                    false,
	} {
		if got := isInfoRefs(in); got != want {
			t.Errorf("isInfoRefs(%q) = %v", in, got)
		}
	}
}

func TestParentDir(t *testing.T) {
	for in, want := range map[string]string{
		"/c/github.com/o/r.git":  "/c/github.com/o",
		"/c/github.com/o/r.git/": "/c/github.com/o",
		"/c/":                    "/",
	} {
		if got := parentDir(in); got != want {
			t.Errorf("parentDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig(nil)
	if err != nil || cfg != defaultConfig() {
		t.Errorf("no args: %+v, %v; want the defaults", cfg, err)
	}
	cfg, err = parseConfig([]string{"-version"})
	if err != nil || !cfg.showVersion {
		t.Errorf("-version: showVersion %v, err %v", cfg.showVersion, err)
	}
	if _, err = parseConfig([]string{"-max-serving=0"}); err == nil {
		t.Error("-max-serving=0 accepted")
	}
	if _, err = parseConfig([]string{"-max-updates=0"}); err == nil {
		t.Error("-max-updates=0 accepted")
	}

	t.Setenv(cacheRootEnv, "/env")
	if cfg, _ = parseConfig(nil); cfg.cacheRoot != "/env" {
		t.Errorf("cache root %q, want the environment's", cfg.cacheRoot)
	}
	if cfg, _ = parseConfig([]string{"-cache-root=/flag"}); cfg.cacheRoot != "/flag" {
		t.Errorf("cache root %q, want the flag's", cfg.cacheRoot)
	}
}

// -version prints the version and exits before handling any request.
func TestVersionFlag(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-version")
	cmd.Env = append(os.Environ(), runAsHandler+"=1", "PATH_INFO=/github.com/o/r.git/info/refs")
	out, err := cmd.Output()
	if want := versionString() + "\n"; err != nil || string(out) != want {
		t.Errorf("-version: %q, %v; want %q", out, err, want)
	}
}

// A version set at link time wins over the module version in the build info.
func TestVersionString(t *testing.T) {
	defer func(v string) { version = v }(version)
	version = "v9.9.9"
	if got := versionString(); got != "v9.9.9" {
		t.Errorf("versionString() = %q; want %q", got, "v9.9.9")
	}
}

func TestUpstreamUnavailable(t *testing.T) {
	for out, want := range map[string]bool{
		"fatal: unable to access 'https://github.com/o/r/': Operation too slow. Less than 1000 bytes/sec transferred the last 60 seconds":    true,
		"error: RPC failed; curl 56 Recv failure: Connection reset by peer":                                                                  true,
		"fatal: unable to access 'https://github.com/o/r/': Failed to connect to github.com port 443 after 2 ms: Couldn't connect to server": true,
		"fatal: unable to access 'https://github.com/o/r/': Could not resolve host: github.com":                                              true,
		"fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 502":                                           true,
		"fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 503":                                           true,
		"fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 403":                                           false,
		"fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 404":                                           false,
		"remote: Repository not found.\nfatal: repository 'https://github.com/o/r/' not found":                                               false,
		"remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/o/r/'":                                     false,
		"fatal: could not read Username for 'https://github.com': No such device or address":                                                 false,
		// Upstream closes the connection mid-pack (HTTP/1.1 FIN; HTTP/2 FIN or
		// GOAWAY; HTTP/2 RST_STREAM), or ends the response early.
		"error: RPC failed; curl 18 transfer closed with outstanding read data remaining\n" +
			"error: 572 bytes of body are still expected\n" +
			"fetch-pack: unexpected disconnect while reading sideband packet\n" +
			"fatal: early EOF\n" +
			"fatal: fetch-pack: invalid index-pack output": true,
		"error: RPC failed; curl 18 Transferred a partial file":                                     true,
		"error: RPC failed; curl 92 HTTP/2 stream 5 was not closed cleanly: INTERNAL_ERROR (err 2)": true,
		"fetch-pack: unexpected disconnect while reading sideband packet\n" +
			"fatal: early EOF\n" +
			"fatal: unpack-objects failed": true,
		// The same during the ref listing.
		"fatal: unable to access 'https://github.com/o/r/': transfer closed with 99966 bytes remaining to read":                         true,
		"fatal: unable to access 'https://github.com/o/r/': transfer closed with outstanding read data remaining":                       true,
		"fatal: unable to access 'https://github.com/o/r/': Transferred a partial file":                                                 true,
		"fatal: unable to access 'https://github.com/o/r/': HTTP/2 stream 1 was not closed cleanly: INTERNAL_ERROR (err 2)":             true,
		"fatal: unable to access 'https://github.com/o/r/': HTTP/2 stream 1 was not closed cleanly before end of the underlying stream": true,
		// Credentials refused on the upload-pack POST, after which git says it
		// hung up: that phrase alone must not read as unavailable.
		"error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403\nfatal: the remote end hung up unexpectedly": false,
		"": false,
	} {
		if got := upstreamUnavailable(out); got != want {
			t.Errorf("upstreamUnavailable(%q) = %v", out, got)
		}
	}
}

func TestClassify(t *testing.T) {
	const capped = "update exceeded the 120s cap"
	for _, tc := range []struct {
		name     string
		rc       int
		timedOut bool
		out      string
		want     verdict
		cause    string
	}{
		{"cap", rcTimedOut, true, "", verdictStalled, capped},
		{"cap, killed", rcKilled, true, "fatal: could not read Username for 'https://github.com': No such device or address", verdictStalled, capped},
		{"signal", rcKilled, false, "", verdictStalled, "killed by signal 9"},
		{"signal wins over a refusal", rcKilled, false, "fatal: Authentication failed for 'https://github.com/o/r/'", verdictStalled, "killed by signal 9"},
		{"stall", 128, false, "fatal: unable to access 'https://github.com/o/r/': Operation too slow. Less than 1000 bytes/sec transferred the last 60 seconds", verdictStalled, "upstream stalled or timed out"},
		{"5xx", 128, false, "fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 502", verdictStalled, "upstream stalled or timed out"},
		{"stall wins over a refusal", 128, false, "fatal: could not read Username for 'https://github.com': No such device or address\nerror: RPC failed; curl 56 Recv failure: Connection reset by peer", verdictStalled, "upstream stalled or timed out"},
		{"stall wins over not found", 128, false, "fatal: repository 'https://github.com/o/r/' not found\nfatal: early EOF", verdictStalled, "upstream stalled or timed out"},
		{"not found", 128, false, "remote: Repository not found.\nfatal: repository 'https://github.com/o/r/' not found", verdictNotFound, ""},
		{"not found wins over a refusal", 128, false, "fatal: repository 'https://github.com/o/r/' not found\nfatal: Authentication failed for 'https://github.com/o/r/'", verdictNotFound, ""},
		{"no credentials", 128, false, "fatal: could not read Username for 'https://github.com': No such device or address", verdictRefused, ""},
		{"no password", 128, false, "fatal: could not read Password for 'https://x@github.com': No such device or address", verdictRefused, ""},
		{"bad credentials", 128, false, "remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/o/r/'", verdictRefused, ""},
		{"401", 128, false, "fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 401", verdictRefused, ""},
		{"403", 128, false, "fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 403", verdictRefused, ""},
		{"403 on the pack request", 128, false, "error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403\nfatal: the remote end hung up unexpectedly", verdictRefused, ""},
		{"askpass", 128, false, askpassMarker, verdictRefused, ""},
		{"askpass, reworded", 128, false, "error: whatever\n" + askpassMarker + "\nfatal: whatever", verdictRefused, ""},
		{"askpass in a line", 128, false, "fatal: no " + askpassMarker, verdictFailed, "upstream fetch failed"},
		{"cap wins over askpass", rcTimedOut, true, askpassMarker, verdictStalled, capped},
		{"signal wins over askpass", rcKilled, false, askpassMarker, verdictStalled, "killed by signal 9"},
		{"stall wins over askpass", 128, false, askpassMarker + "\nfatal: unable to access 'https://github.com/o/r/': Recv failure: Connection reset by peer", verdictStalled, "upstream stalled or timed out"},
		{"HTTP/2 framing error", 128, false, "fatal: unable to access 'https://github.com/o/r.git/': Error in the HTTP2 framing layer", verdictFailed, "upstream fetch failed"},
		{"404 as a plain error", 128, false, "fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 404", verdictFailed, "upstream fetch failed"},
		{"other 4xx", 128, false, "fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 418", verdictFailed, "upstream fetch failed"},
		{"bad ref advertisement", 128, false, "fatal: https://github.com/o/r/info/refs not valid: is this a git repository?", verdictFailed, "upstream fetch failed"},
		{"protocol error", 128, false, "fatal: protocol error: bad line length character: hell", verdictFailed, "upstream fetch failed"},
		{"not a repository", 128, false, "fatal: '/x/o/r.git' does not appear to be a git repository", verdictFailed, "upstream fetch failed"},
		{"no output", 1, false, "", verdictFailed, "upstream fetch failed"},
	} {
		v, cause := classify(tc.rc, tc.timedOut, tc.out, capped)
		if v != tc.want || cause != tc.cause {
			t.Errorf("%s: classify = %d %q, want %d %q", tc.name, v, cause, tc.want, tc.cause)
		}
	}
}

func TestResponses(t *testing.T) {
	for _, tc := range []struct {
		reply reply
		want  string
	}{
		{unauthorized(),
			"Status: 401 Unauthorized\nContent-Type: text/html\nWWW-Authenticate: Basic realm=\"Git\", charset=\"UTF-8\"\n\n<html><body>401 Unauthorized</body></html>\n"},
		{forbidden(),
			"Status: 403 Forbidden\nContent-Type: text/html\n\n<html><body>403 Forbidden</body></html>\n"},
		{notFound(),
			"Status: 404 Not Found\nContent-Type: text/html\n\n<html><body>404 Not Found</body></html>\n"},
		{internalError("cache path is not a git repository"),
			"Status: 500 Internal Server Error\nContent-Type: text/plain\n\ngit cache broken: cache path is not a git repository\n"},
		{unavailable("upstream fetch stalled or timed out"),
			"Status: 503 Service Unavailable\nRetry-After: 30\nContent-Type: text/plain\n\ngit cache unavailable: upstream fetch stalled or timed out\n"},
	} {
		var b bytes.Buffer
		tc.reply.writeCGI(&b)
		if b.String() != tc.want {
			t.Errorf("got %q, want %q", b.String(), tc.want)
		}
	}
}

func TestReadStamp(t *testing.T) {
	name := filepath.Join(t.TempDir(), "stamp")
	if _, ok := readStamp(name); ok {
		t.Error("missing stamp read as valid")
	}
	for content, want := range map[string]bool{
		"1761650000123456789\n": true,
		"1761650000123456789":   true,
		"":                      false,
		"\n":                    false,
		"12a\n":                 false,
		"-5\n":                  false,
		"1\n2\n":                false,
		"99999999999999999999":  false,
	} {
		if err := os.WriteFile(name, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
		if _, ok := readStamp(name); ok != want {
			t.Errorf("readStamp(%q) ok = %v", content, ok)
		}
	}
	if err := writeStamp(name, 42); err != nil {
		t.Fatal(err)
	}
	if n, ok := readStamp(name); !ok || n != 42 {
		t.Errorf("round trip = %d, %v", n, ok)
	}
}

func TestRunCapped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		script       string
		limit        time.Duration
		want         int
		wantTimedOut bool
		maxTime      time.Duration
	}{
		{"success", "exit 0", 0, 0, false, time.Second},
		{"exit status", "exit 3", 0, 3, false, time.Second},
		{"signaled", "kill -KILL $$", 0, 137, false, time.Second},
		{"within cap", "exit 5", 5 * time.Second, 5, false, time.Second},
		{"within cap, exits 124", "exit 124", 5 * time.Second, 124, false, time.Second},
		{"within cap, signaled", "sleep 0.2; kill -KILL $$", 5 * time.Second, 137, false, time.Second},
		{"cap, ends on SIGTERM", "sleep 30", 200 * time.Millisecond, 124, true, 2 * time.Second},
		// SIG_IGN is inherited, so the sleep ignores SIGTERM as well.
		{"cap, ignores SIGTERM", "trap '' TERM; sleep 30", 200 * time.Millisecond, 137, true, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			rc, timedOut, err := runCapped(exec.Command("sh", "-c", tc.script), tc.limit, 500*time.Millisecond, nil)
			if rc != tc.want || timedOut != tc.wantTimedOut || err != nil {
				t.Errorf("rc %d timedOut %v err %v, want %d %v", rc, timedOut, err, tc.want, tc.wantTimedOut)
			}
			if d := time.Since(start); d > tc.maxTime {
				t.Errorf("took %v", d)
			}
		})
	}
	rc, _, err := runCapped(exec.Command(filepath.Join(t.TempDir(), "missing")), 0, 0, nil)
	if rc != rcNotFound || err == nil {
		t.Errorf("missing command: rc %d err %v", rc, err)
	}
}

func TestRunCappedAborted(t *testing.T) {
	t.Parallel()
	abort := make(chan struct{})
	time.AfterFunc(200*time.Millisecond, func() { close(abort) })
	start := time.Now()
	for _, script := range []string{
		// Without a cap, and with the transfer in a child, as in a clone.
		"sleep 30 & wait",
		// Not started once aborted.
		"sleep 30",
	} {
		rc, timedOut, err := runCapped(exec.Command("sh", "-c", script), 0, 5*time.Second, abort)
		if rc != rcTerminated || timedOut || err != nil {
			t.Errorf("%s: rc %d timedOut %v err %v, want %d", script, rc, timedOut, err, rcTerminated)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
}

// lockedBy takes the lock through a new open file. It retries briefly: a
// closed descriptor's lock lingers while a concurrent fork in another test
// still shares it.
func lockedBy(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := openLock(name)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLockWithTimeout(t *testing.T) {
	t.Parallel()
	name := filepath.Join(t.TempDir(), "r.git.lock")

	f, err := openLock(name)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := lockWithTimeout(f, time.Second, nil, nil); !ok || err != nil {
		t.Fatalf("free lock: %v %v", ok, err)
	}
	f.Close()

	holder := lockedBy(t, name)
	g, _ := openLock(name)
	defer g.Close()
	start := time.Now()
	if ok, err := lockWithTimeout(g, 300*time.Millisecond, nil, nil); ok || err != nil {
		t.Fatalf("held lock: %v %v", ok, err)
	}
	if d := time.Since(start); d < 300*time.Millisecond || d > 2*time.Second {
		t.Errorf("gave up after %v", d)
	}
	// The abandoned wait gets the lock once released and must drop it.
	holder.Close()
	lockedBy(t, name).Close()

	holder = lockedBy(t, name)
	time.AfterFunc(200*time.Millisecond, func() { holder.Close() })
	h, _ := openLock(name)
	defer h.Close()
	if ok, err := lockWithTimeout(h, 5*time.Second, nil, nil); !ok || err != nil {
		t.Fatalf("released during wait: %v %v", ok, err)
	}

	// tryLock does not wait.
	k, _ := openLock(name)
	defer k.Close()
	if ok, err := tryLock(k); ok || err != nil {
		t.Errorf("tryLock on a held lock: %v %v", ok, err)
	}
	h.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ok, err := tryLock(k)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			break
		}
		// The wait abandoned above may still hold it for a moment.
		if time.Now().After(deadline) {
			t.Fatal("tryLock on a free lock failed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A lock that arrives after the wait is given up but before the result is
// checked is released, so it must not be reported as held. Not parallel: it
// sets package hooks.
func TestLockWithTimeoutLateLock(t *testing.T) {
	name := filepath.Join(t.TempDir(), "r.git.lock")
	holder := lockedBy(t, name)
	defer holder.Close()
	reported := make(chan struct{})
	testLockHooks = &lockHooks{
		gaveUp: func() {
			// LOCK_UN rather than Close: a forked child may share the descriptor.
			if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
				t.Error(err)
			}
			<-reported
		},
		reported: func() { close(reported) },
	}
	t.Cleanup(func() { testLockHooks = nil })

	g, _ := openLock(name)
	defer g.Close()
	if ok, err := lockWithTimeout(g, 100*time.Millisecond, nil, nil); ok || err != nil {
		t.Fatalf("lock arriving after giving up: %v %v", ok, err)
	}
	other, _ := openLock(name)
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("lock not released after giving up: %v", err)
	}
}

// The caller closes its file once it gives up, and the kernel hands the
// descriptor number to the next file opened. The lock arriving later must not
// touch that file's lock. Not parallel: it sets package hooks.
func TestLockWithTimeoutReusedDescriptor(t *testing.T) {
	dir := t.TempDir()
	holder := lockedBy(t, filepath.Join(dir, "a.lock"))
	defer holder.Close()
	reported := make(chan struct{})
	testLockHooks = &lockHooks{gaveUp: func() {}, reported: func() { close(reported) }}
	t.Cleanup(func() { testLockHooks = nil })

	g, err := openLock(filepath.Join(dir, "a.lock"))
	if err != nil {
		t.Fatal(err)
	}
	fd := g.Fd()
	if ok, err := lockWithTimeout(g, 100*time.Millisecond, nil, nil); ok || err != nil {
		t.Fatalf("held lock: %v %v", ok, err)
	}
	g.Close()

	name := filepath.Join(dir, "b.lock")
	var reused *os.File
	for i := 0; reused == nil; i++ {
		if i == 100 {
			t.Fatalf("descriptor %d not reused", fd)
		}
		f, err := openLock(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if f.Fd() == fd {
			reused = f
		}
	}
	if ok, err := tryLock(reused); !ok || err != nil {
		t.Fatalf("free lock: %v %v", ok, err)
	}

	// LOCK_UN rather than Close: a forked child may share the descriptor.
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	<-reported
	other, err := openLock(name)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if ok, err := tryLock(other); ok || err != nil {
		t.Errorf("the abandoned wait released another file's lock: %v %v", ok, err)
	}
}

// syslogSink collects the messages sent to a local syslog socket.
type syslogSink struct {
	path string
	mu   sync.Mutex
	msgs []string
	ids  map[string]bool
	n    int
}

var syslogHeader = regexp.MustCompile(`(?s)^<30>[A-Z][a-z]{2} [ 0-9][0-9] \d\d:\d\d:\d\d gitproxy\[([\d.]+)\]: (.*)$`)

func newSyslogSink(t *testing.T) *syslogSink {
	t.Helper()
	dir := t.TempDir()
	if len(dir) > 90 { // sun_path holds 108 bytes
		var err error
		if dir, err = os.MkdirTemp("/tmp", "gp"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
	}
	s := &syslogSink{path: filepath.Join(dir, "log.sock"), ids: map[string]bool{}}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: s.path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 1<<20)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			m := syslogHeader.FindSubmatch(buf[:n])
			s.mu.Lock()
			s.n++
			if m == nil {
				s.msgs = append(s.msgs, "BAD HEADER: "+string(buf[:n]))
			} else {
				s.ids[string(m[1])] = true
				s.msgs = append(s.msgs, string(m[2]))
			}
			s.mu.Unlock()
		}
	}()
	return s
}

// messages returns what has arrived once the socket has been quiet briefly.
func (s *syslogSink) messages() []string {
	last := -1
	for {
		s.mu.Lock()
		n := s.n
		s.mu.Unlock()
		if n == last {
			break
		}
		last = n
		time.Sleep(50 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.msgs...)
}

func (s *syslogSink) reset() {
	s.messages()
	s.mu.Lock()
	s.msgs = nil
	s.mu.Unlock()
}

func TestSyslogFormat(t *testing.T) {
	sink := newSyslogSink(t)
	w := openSyslog(sink.path, "42.7")
	w.Printf("Succeeded in %d seconds, refs %d -> %d", 3, 10, 12)
	w.Lines("fatal: one\n\nfatal: two")
	w.Close()
	want := []string{"Succeeded in 3 seconds, refs 10 -> 12", "fatal: one", "", "fatal: two"}
	if got := sink.messages(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
	if !sink.ids["42.7"] || len(sink.ids) != 1 {
		t.Errorf("ids %v, want only 42.7", sink.ids)
	}
}
