package main

import "io"

// CGI responses. fcgiwrap turns the Status header into the HTTP status line.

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

func writeUnavailable(w io.Writer, reason string) {
	io.WriteString(w, "Status: 503 Service Unavailable\n"+
		"Retry-After: 30\n"+
		"Content-Type: text/plain\n"+
		"\n"+
		"git cache unavailable: "+reason+"\n")
}
