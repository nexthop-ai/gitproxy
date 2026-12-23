// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"strconv"
)

// reply is a response of the handler's own, as opposed to one from
// git-http-backend.
//
// What a client may infer from the handler's status:
//   - 503 with Retry-After: transient, or an internal error; retry after 30 s.
//   - 500: the mirror is broken and needs an operator.
//   - 401: send credentials.
//   - 403: upstream refused the credentials.
//   - 404: upstream has no such repository, or none these credentials can see.
type reply struct {
	status int
	header [][2]string
	body   string
}

// writeCGI writes the reply as a CGI response. fcgiwrap turns the Status
// header into the HTTP status line.
func (r reply) writeCGI(w io.Writer) {
	s := "Status: " + strconv.Itoa(r.status) + " " + http.StatusText(r.status) + "\n"
	for _, h := range r.header {
		s += h[0] + ": " + h[1] + "\n"
	}
	io.WriteString(w, s+"\n"+r.body)
}

func (r reply) writeHTTP(w http.ResponseWriter) {
	for _, h := range r.header {
		w.Header().Set(h[0], h[1])
	}
	w.WriteHeader(r.status)
	io.WriteString(w, r.body)
}

func unauthorized() reply {
	return reply{http.StatusUnauthorized, [][2]string{
		{"Content-Type", "text/html"},
		{"WWW-Authenticate", `Basic realm="Git", charset="UTF-8"`},
	}, "<html><body>401 Unauthorized</body></html>\n"}
}

func forbidden() reply {
	return reply{http.StatusForbidden, [][2]string{{"Content-Type", "text/html"}},
		"<html><body>403 Forbidden</body></html>\n"}
}

func notFound() reply {
	return reply{http.StatusNotFound, [][2]string{{"Content-Type", "text/html"}},
		"<html><body>404 Not Found</body></html>\n"}
}

func internalError(reason string) reply {
	return reply{http.StatusInternalServerError, [][2]string{{"Content-Type", "text/plain"}},
		"git cache broken: " + reason + "\n"}
}

func unavailable(reason string) reply {
	return reply{http.StatusServiceUnavailable, [][2]string{
		{"Retry-After", "30"},
		{"Content-Type", "text/plain"},
	}, "git cache unavailable: " + reason + "\n"}
}
