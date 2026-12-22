// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fastCGIMode runs the end-to-end tests against FastCGI servers.
var fastCGIMode = os.Getenv("GITPROXY_TEST_MODE") == "fastcgi"

// testServer is a handler process running as a FastCGI server.
type testServer struct {
	t      *testing.T
	cmd    *exec.Cmd
	socket string
	stderr bytes.Buffer
	exited chan struct{}
	rc     int
}

// startServer starts a server with env on top of the fixture's environment.
func (f *fixture) startServer(env []string, flags ...string) *testServer {
	f.t.Helper()
	dir, err := os.MkdirTemp("/tmp", "gp") // sun_path holds 108 bytes
	if err != nil {
		f.t.Fatal(err)
	}
	s := &testServer{t: f.t, socket: filepath.Join(dir, "s.sock"), exited: make(chan struct{})}
	args := append([]string{"-cache-root", f.cache, "-syslog-socket", f.sink.path, "-listen", s.socket}, f.flags...)
	s.cmd = exec.Command(os.Args[0], append(args, flags...)...)
	s.cmd.Env = append(append(f.baseEnv(),
		runAsHandler+"=1",
		"PATH="+f.stubDir+":"+os.Getenv("PATH"),
		"STUB_OUT="+f.stubOut,
		"TMPDIR="+f.tmp), env...)
	s.cmd.Stderr = &s.stderr
	if err := s.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	go func() {
		s.rc = exitStatus(s.cmd.Wait())
		close(s.exited)
	}()
	f.t.Cleanup(func() {
		s.stop()
		os.RemoveAll(dir)
		f.t.Logf("server stderr:\n%s", s.stderr.String())
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if c, err := net.Dial("unix", s.socket); err == nil {
			c.Close()
			return s
		}
		if time.Now().After(deadline) {
			f.t.Fatal("server did not start")
		}
	}
}

func (s *testServer) signal() { s.cmd.Process.Signal(syscall.SIGTERM) }

// stop terminates the server and checks that it exits cleanly.
func (s *testServer) stop() {
	s.t.Helper()
	s.signal()
	select {
	case <-s.exited:
	case <-time.After(20 * time.Second):
		s.cmd.Process.Kill()
		<-s.exited
		s.t.Error("server did not stop on SIGTERM")
	}
	if s.rc != 0 {
		s.t.Errorf("server exited with %d", s.rc)
	}
}

// requestFastCGI sends a request to a server with the non-CGI part of env in
// its environment. Requests with the same environment share a server.
func (f *fixture) requestFastCGI(path string, env ...string) response {
	f.t.Helper()
	params := map[string]string{}
	var serverEnv []string
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "HTTP_") {
			params[k] = v
		} else {
			serverEnv = append(serverEnv, kv)
		}
	}
	sort.Strings(serverEnv)
	key := strings.Join(serverEnv, "\x00")
	f.mu.Lock()
	s := f.servers[key]
	if s == nil {
		s = f.startServer(serverEnv)
		if f.servers == nil {
			f.servers = map[string]*testServer{}
		}
		f.servers[key] = s
	}
	f.mu.Unlock()

	start := time.Now()
	out := s.request(path, params, nil)
	r := response{out: asCGI(f.t, out), elapsed: time.Since(start)}
	// The status that a CGI process exits with after a reply of its own.
	if st := r.status(); strings.HasPrefix(st, "Status: ") && st != "Status: 200 OK" {
		r.rc = 1
	}
	return r
}

// asCGI undoes what fcgi changes about a response's header: line ends, order,
// Date, and an explicit 200.
func asCGI(t *testing.T, out string) string {
	t.Helper()
	br := bufio.NewReader(strings.NewReader(out))
	h, err := textproto.NewReader(br).ReadMIMEHeader()
	if err != nil {
		t.Errorf("response header: %v\n%q", err, out)
		return out
	}
	body, _ := io.ReadAll(br)
	h.Del("Date")
	var b strings.Builder
	order := []string{"Status", "Retry-After", "Content-Type"}
	if h.Get("Status") == "200 OK" {
		order = order[1:]
		h.Del("Status")
	}
	for k := range h {
		if k != "Status" && k != "Retry-After" && k != "Content-Type" {
			order = append(order, k)
		}
	}
	for _, k := range order {
		if v := h.Get(k); v != "" {
			name := k
			if k == "Www-Authenticate" {
				name = "WWW-Authenticate"
			}
			fmt.Fprintf(&b, "%s: %s\n", name, v)
		}
	}
	return b.String() + "\n" + string(body)
}

// nginxParams are what nginx's fastcgi_params passes for a request for path.
func nginxParams(path string, extra map[string]string) map[string]string {
	p := map[string]string{
		"REQUEST_METHOD":  "GET",
		"SERVER_PROTOCOL": "HTTP/1.1",
		"HTTP_HOST":       "gitproxy.example.com",
		"QUERY_STRING":    "service=git-upload-pack",
		"REQUEST_URI":     path + "?service=git-upload-pack",
		"DOCUMENT_URI":    path,
		"PATH_INFO":       path,
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

// request returns the response's stdout stream.
func (s *testServer) request(path string, extra map[string]string, body []byte) string {
	s.t.Helper()
	c, err := s.send(nginxParams(path, extra), body)
	if err != nil {
		s.t.Errorf("request: %v", err)
		return ""
	}
	defer c.Close()
	out, err := io.ReadAll(&fcgiStdout{r: c})
	if err != nil {
		s.t.Errorf("response: %v", err)
	}
	return string(out)
}

// send starts a request the way nginx does, on a connection of its own.
func (s *testServer) send(params map[string]string, body []byte) (net.Conn, error) {
	c, err := net.Dial("unix", s.socket)
	if err != nil {
		return nil, err
	}
	var b, kv bytes.Buffer
	record := func(typ byte, p []byte) {
		for first := true; first || len(p) > 0; first = false {
			n := len(p)
			if n > 32768 {
				n = 32768
			}
			b.Write([]byte{1, typ, 0, 1, byte(n >> 8), byte(n), 0, 0})
			b.Write(p[:n])
			p = p[n:]
		}
	}
	record(1, []byte{0, 1, 0, 0, 0, 0, 0, 0}) // BEGIN_REQUEST, responder
	for k, v := range params {
		binary.Write(&kv, binary.BigEndian, uint32(len(k))|1<<31)
		binary.Write(&kv, binary.BigEndian, uint32(len(v))|1<<31)
		kv.WriteString(k + v)
	}
	record(4, kv.Bytes())
	record(4, nil)
	if len(body) > 0 {
		record(5, body)
	}
	record(5, nil)
	if _, err := c.Write(b.Bytes()); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// fcgiStdout reads the stdout stream of the one request on a connection.
type fcgiStdout struct {
	r    io.Reader
	left []byte
}

func (f *fcgiStdout) Read(p []byte) (int, error) {
	for len(f.left) == 0 {
		var h [8]byte
		if _, err := io.ReadFull(f.r, h[:]); err != nil {
			return 0, fmt.Errorf("no END_REQUEST: %v", err)
		}
		content := make([]byte, int(binary.BigEndian.Uint16(h[4:]))+int(h[6]))
		if _, err := io.ReadFull(f.r, content); err != nil {
			return 0, err
		}
		switch content = content[:binary.BigEndian.Uint16(h[4:])]; h[1] {
		case 3:
			return 0, io.EOF
		case 6:
			f.left = content
		}
	}
	n := copy(p, f.left)
	f.left = f.left[n:]
	return n, nil
}
