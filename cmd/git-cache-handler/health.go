// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"os"
	"syscall"
)

// healthPath can't name a repository: those have a host and a path.
const healthPath = "/healthz"

// health says whether this host can serve requests. It leaves upstream out:
// an outage there would fail every proxy at once.
func health(cfg config) reply {
	const wx = 0x2 | 0x1 // W_OK | X_OK
	if err := syscall.Access(cfg.cacheRoot, wx); err != nil {
		fmt.Fprintf(os.Stderr, "git-cache-handler: health check: %s: %v\n", cfg.cacheRoot, err)
		return unavailable("cache root is not writable")
	}
	return reply{http.StatusOK, [][2]string{{"Content-Type", "text/plain"}}, "ok\n"}
}
