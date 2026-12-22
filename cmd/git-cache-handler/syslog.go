// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// LOG_DAEMON | LOG_INFO
const syslogPriority = 3<<3 | 6

// syslogWriter logs like `logger -p daemon.info -t gitproxy --id=<pid>`: one
// message per line, in the local syslog format, to the local socket.
type syslogWriter struct {
	conn   net.Conn
	stream bool
	id     string // in place of the pid
}

func openSyslog(socket, id string) *syslogWriter {
	s := &syslogWriter{id: id}
	if c, err := net.Dial("unixgram", socket); err == nil {
		s.conn = c
	} else if c, err := net.Dial("unix", socket); err == nil {
		s.conn, s.stream = c, true
	} else {
		fmt.Fprintf(os.Stderr, "git-cache-handler: syslog: %v\n", err)
	}
	return s
}

func (s *syslogWriter) Printf(format string, args ...any) {
	s.Lines(fmt.Sprintf(format, args...))
}

// Lines logs each line of text as a message of its own.
func (s *syslogWriter) Lines(text string) {
	for _, line := range strings.Split(text, "\n") {
		s.send(line)
	}
}

func (s *syslogWriter) send(msg string) {
	if s.conn != nil {
		m := fmt.Sprintf("<%d>%s gitproxy[%s]: %s", syslogPriority, time.Now().Format(time.Stamp), s.id, msg)
		if s.stream {
			m += "\n"
		}
		if _, err := s.conn.Write([]byte(m)); err == nil {
			return
		}
	}
	fmt.Fprintf(os.Stderr, "gitproxy[%s]: %s\n", s.id, msg)
}

func (s *syslogWriter) Close() {
	if s.conn != nil {
		s.conn.Close()
	}
}
