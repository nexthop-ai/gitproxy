// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/fcgi"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// server handles requests as a FastCGI server, many at a time in one process.
type server struct {
	cfg      config
	core     string        // git's exec path
	serving  chan struct{} // holds an element per request git-http-backend builds a pack for
	probing  chan struct{} // holds an element per running credential check
	updating chan struct{} // holds an element per running clone or update
	gates    sync.Map      // lock file name to its chan struct{}; see mirrorLock

	stopping atomic.Bool   // health checks fail
	abort    chan struct{} // closed to end upstream git commands and waits
	active   atomic.Int64  // open connections plus running requests
	requests atomic.Uint64
}

func newServer(cfg config) (*server, error) {
	core, err := execPath()
	if err != nil {
		return nil, err
	}
	// git-http-backend runs in another directory.
	if cfg.cacheRoot, err = filepath.Abs(cfg.cacheRoot); err != nil {
		return nil, err
	}
	return &server{
		cfg:      cfg,
		core:     core,
		serving:  make(chan struct{}, cfg.maxServing),
		probing:  make(chan struct{}, cfg.maxServing),
		updating: make(chan struct{}, cfg.maxUpdates),
		abort:    make(chan struct{}),
	}, nil
}

// serve runs the FastCGI server until SIGTERM or SIGINT and returns the exit
// status.
func serve(cfg config) int {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	s, err := newServer(cfg)
	if err == nil {
		var l net.Listener
		if l, err = listen(cfg.listen); err == nil {
			fmt.Fprintf(os.Stderr, "git-cache-handler: %s listening on %s\n", versionString(), l.Addr())
			err = s.run(l, stop)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-cache-handler: %v\n", err)
		return 1
	}
	return 0
}

// listenSystemd as the -listen address takes the socket from systemd.
const listenSystemd = "systemd"

// listen returns the listening Unix socket: the one systemd passed, or a new
// one at addr. There is no TCP: whoever can connect chooses the request's
// params, so access is left to the socket's file permissions.
func listen(addr string) (net.Listener, error) {
	if addr == listenSystemd {
		// sd_listen_fds(3)
		if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
			return nil, errors.New("-listen systemd: systemd passed no socket, or more than one")
		}
		for _, k := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
			os.Unsetenv(k)
		}
		f := os.NewFile(3, "systemd socket")
		defer f.Close()
		return net.FileListener(f)
	}
	// A server that was killed leaves its socket behind. Connecting to one in
	// use can fail too, but not like this.
	if c, err := net.Dial("unix", addr); err == nil {
		c.Close()
	} else if fi, statErr := os.Lstat(addr); errors.Is(err, syscall.ECONNREFUSED) && statErr == nil && fi.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(addr); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(addr, 0o660); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// abortWait is how long requests get to finish after abort is closed, on top
// of the SIGKILL delay of the git commands it ends.
const abortWait = 5 * time.Second

// run serves requests from l until stop delivers, then shuts down: health
// checks fail at once, new requests are still taken for the drain delay, and
// those running then get the drain timeout to finish. After that upstream git
// commands are terminated, so that git removes a partial clone, and run
// returns whatever is left.
func (s *server) run(l net.Listener, stop <-chan os.Signal) error {
	served := make(chan error, 1)
	go func() { served <- fcgi.Serve(&listener{l, s}, s) }()
	select {
	case err := <-served:
		return err
	case <-stop:
	}
	s.stopping.Store(true)
	fmt.Fprintln(os.Stderr, "git-cache-handler: stopping")
	time.Sleep(s.cfg.drainDelay)
	l.Close()
	<-served
	if s.idleWithin(s.cfg.drainTimeout) {
		return nil
	}
	fmt.Fprintf(os.Stderr, "git-cache-handler: ending the requests still running after %s\n", s.cfg.drainTimeout)
	close(s.abort)
	s.idleWithin(s.cfg.updateKillAfter + abortWait)
	return nil
}

func (s *server) idleWithin(d time.Duration) bool {
	for deadline := time.Now().Add(d); s.active.Load() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// listener keeps fcgi.Serve, which returns on any error from Accept, going
// through transient ones such as running out of descriptors, and counts open
// connections as active.
type listener struct {
	net.Listener
	s *server
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err == nil {
			l.s.active.Add(1)
			return &conn{Conn: c, s: l.s}, nil
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Temporary() { //nolint:staticcheck // Deprecated, but how net/http.Server decides too.
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "git-cache-handler: %v, retrying\n", err)
		time.Sleep(100 * time.Millisecond)
	}
}

type conn struct {
	net.Conn
	s      *server
	closed sync.Once
}

func (c *conn) Close() error {
	c.closed.Do(func() { c.s.active.Add(-1) })
	return c.Conn.Close()
}

// ServeHTTP handles one request like run in main.go handles a CGI request.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The connection closes under a request whose client went away, but its
	// update of the mirror goes on.
	s.active.Add(1)
	defer s.active.Add(-1)

	out := &flushWriter{ResponseWriter: w}
	respond := func(r reply) { r.writeHTTP(out) }
	// fcgi doesn't recover, so a panic would end every other request too.
	defer func() {
		if p := recover(); p != nil {
			fmt.Fprintf(os.Stderr, "git-cache-handler: %v\n%s", p, debug.Stack())
			if !out.wrote {
				respond(unavailable("internal error"))
			}
		}
	}()

	// nginx's $uri: decoded, with dot segments resolved, and what its
	// locations are matched against. r.URL comes from $request_uri, the
	// client's own spelling, which can match one repository's location and
	// name another. fcgi.ProcessEnv leaves PATH_INFO out.
	path := fcgi.ProcessEnv(r)["DOCUMENT_URI"]
	if path == "" {
		fmt.Fprintln(os.Stderr, "git-cache-handler: request without DOCUMENT_URI; nginx's fastcgi_params sets it")
		respond(internalError("the web server did not pass DOCUMENT_URI"))
		return
	}
	if path == healthPath {
		if s.stopping.Load() {
			respond(unavailable("shutting down"))
		} else {
			respond(health(s.cfg))
		}
		return
	}

	if isInfoRefs(path) {
		log := s.openLog()
		defer log.Close()
		req := request{pathInfo: path, auth: r.Header.Get("Authorization"), gate: s.gate, probing: s.probing, updating: s.updating, abort: s.abort}
		if !refresh(s.cfg, req, log, respond) {
			return
		}
	} else {
		if err := s.startServing(newRepo(s.cfg.cacheRoot, path).url); err != nil {
			respond(unavailable(err.Error()))
			return
		}
		defer func() { <-s.serving }()
	}

	r.URL.Path = path
	// 0 also stands for a request without CONTENT_LENGTH, whose body the
	// handler below would drop. -1 has git-http-backend read up to its end.
	if r.ContentLength == 0 {
		r.ContentLength = -1
	}
	// fcgi gives every request without a body the same reader, whose WriteTo
	// is not safe for concurrent use. Its Read is; leave only that.
	r.Body = struct{ io.ReadCloser }{r.Body}
	backend := cgi.Handler{
		Path:   s.core + "/git-http-backend",
		Dir:    s.core,
		Env:    append(os.Environ(), backendEnv(s.cfg.cacheRoot, s.core)...),
		Logger: log.New(os.Stderr, "git-cache-handler: ", 0),
	}
	backend.ServeHTTP(out, r)
}

// openLog opens the log of one request. The process's pid alone would not tell
// concurrent requests apart.
func (s *server) openLog() *syslogWriter {
	return openSyslog(s.cfg.syslogSocket, fmt.Sprintf("%d.%d", os.Getpid(), s.requests.Add(1)))
}

// gate returns the lock file's gate. There is one for each lock file, which
// are never removed either.
func (s *server) gate(lockFile string) chan struct{} {
	g, _ := s.gates.LoadOrStore(lockFile, make(chan struct{}, 1))
	return g.(chan struct{})
}

// startServing takes one of the slots that bound the memory and CPU spent on
// building packs. It gives up when nginx is about to. Only a request that has
// to wait is logged.
func (s *server) startServing(url string) error {
	waited, err := takeSlot(s.serving, time.Now().Add(s.cfg.lockWait), s.abort)
	if err == nil && waited == 0 {
		return nil
	}
	log := s.openLog()
	defer log.Close()
	if err == nil {
		log.Printf("Waited %d ms to serve '%s'", waited.Milliseconds(), url)
		return nil
	}
	if err == errNoSlot {
		err = errors.New("too many requests")
	}
	log.Printf("Responding 503 for '%s': %v", url, err)
	return err
}

// flushWriter sends every write on at once. fcgi would hold back up to 64 KB,
// and with it the keepalives upload-pack sends while it prepares a pack, so
// nginx would give up on a slow one.
type flushWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *flushWriter) WriteHeader(status int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *flushWriter) Write(p []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(p)
	w.ResponseWriter.(http.Flusher).Flush()
	return n, err
}
