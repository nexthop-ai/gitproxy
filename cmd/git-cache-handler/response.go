// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import "io"

// CGI responses. fcgiwrap turns the Status header into the HTTP status line.
//
// What a client may infer from the handler's status:
//   - 503 with Retry-After: transient, or an internal error; retry after 30 s.
//   - 500: the mirror is broken and needs an operator.
//   - 401: send credentials.
//   - 403: upstream refused the credentials.
//   - 404: upstream has no such repository, or none these credentials can see.

func writeUnauthorized(w io.Writer) {
	io.WriteString(w, "Status: 401 Unauthorized\n"+
		"Content-Type: text/html\n"+
		"WWW-Authenticate: Basic realm=\"Git\", charset=\"UTF-8\"\n"+
		"\n"+
		"<html><body>401 Unauthorized</body></html>\n")
}

func writeForbidden(w io.Writer) {
	io.WriteString(w, "Status: 403 Forbidden\n"+
		"Content-Type: text/html\n"+
		"\n"+
		"<html><body>403 Forbidden</body></html>\n")
}

func writeNotFound(w io.Writer) {
	io.WriteString(w, "Status: 404 Not Found\n"+
		"Content-Type: text/html\n"+
		"\n"+
		"<html><body>404 Not Found</body></html>\n")
}

func writeInternalError(w io.Writer, reason string) {
	io.WriteString(w, "Status: 500 Internal Server Error\n"+
		"Content-Type: text/plain\n"+
		"\n"+
		"git cache broken: "+reason+"\n")
}

func writeUnavailable(w io.Writer, reason string) {
	io.WriteString(w, "Status: 503 Service Unavailable\n"+
		"Retry-After: 30\n"+
		"Content-Type: text/plain\n"+
		"\n"+
		"git cache unavailable: "+reason+"\n")
}
