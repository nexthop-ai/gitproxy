// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// repo names the upstream repository of a request and the files that cache it.
type repo struct {
	url      string // upstream, e.g. https://github.com/org/repo.git
	path     string // bare mirror
	lockFile string // flock(2) target serializing updates of the mirror
	stamp    string // start time of the last successful clone or update
}

func isInfoRefs(pathInfo string) bool {
	return strings.HasSuffix(pathInfo, "/info/refs")
}

// newRepo maps PATH_INFO, e.g. /github.com/org/repo.git/info/refs, back to
// the upstream URL and the mirror under cacheRoot.
func newRepo(cacheRoot, pathInfo string) repo {
	p := pathInfo
	for _, suffix := range []string{"/info/refs", "/git-upload-pack"} {
		if strings.HasSuffix(p, suffix) {
			p = strings.TrimSuffix(p, suffix)
			break
		}
	}
	p = strings.TrimLeft(p, "/")
	// Concatenated rather than joined: the mirror must be the directory
	// git-http-backend resolves from GIT_PROJECT_ROOT and PATH_INFO, so the
	// path is not cleaned here either.
	path := cacheRoot + "/" + p
	return repo{
		url:      "https://" + p,
		path:     path,
		lockFile: path + ".lock",
		stamp:    path + ".updated",
	}
}

// parentDir is dirname(1) of p.
func parentDir(p string) string {
	if t := strings.TrimRight(p, "/"); t != "" {
		p = t
	}
	return filepath.Dir(p)
}

// openLock opens the lock file, creating it if needed, and touches it.
func openLock(name string) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	_ = os.Chtimes(name, now, now)
	return f, nil
}

// readStamp returns the epoch nanoseconds in the stamp file, if it holds a
// valid one.
func readStamp(name string) (int64, bool) {
	b, err := os.ReadFile(name)
	if err != nil {
		return 0, false
	}
	s := strings.TrimRight(string(b), "\n")
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

func writeStamp(name string, ns int64) error {
	return os.WriteFile(name, []byte(strconv.FormatInt(ns, 10)+"\n"), 0o666)
}
