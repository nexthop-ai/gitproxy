// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// probeResult is the outcome of a credential check.
type probeResult struct {
	out      string
	rc       int
	timedOut bool
	elapsed  time.Duration
	err      error // the check could not be run
}

func (p probeResult) secs() int64 { return int64(p.elapsed / time.Second) }

func (o *operation) probeCapped() string {
	return fmt.Sprintf("credential check exceeded the %ds cap", int(o.cfg.probeTimeout/time.Second))
}

// refusal says why upstream turned the request down: it refused the
// credentials, or said the repository is not there for them. It returns ""
// when the check passed or failed in any other way.
func (o *operation) refusal(p probeResult) string {
	if p.err != nil || p.rc == 0 {
		return ""
	}
	switch v, _ := classify(p.rc, p.timedOut, p.out, o.probeCapped()); v {
	case verdictRefused:
		return "upstream refused the credentials"
	case verdictNotFound:
		return "repository not found upstream"
	}
	return ""
}

// probeFailed logs a failed credential check and answers it like a failed
// update.
func (o *operation) probeFailed(p probeResult) (result, string) {
	if p.err != nil {
		o.log.Printf("Failed in %d seconds: could not set up the credential check (%v)", p.secs(), p.err)
		return resultUnavailable, "could not set up the credential check"
	}
	return o.fail(p.secs(), p.rc, p.timedOut, p.out, o.probeCapped())
}

// logProbe logs the output of a credential check.
func (o *operation) logProbe(p probeResult) {
	if p.out != "" {
		o.log.Lines(p.out)
	}
}

// probeCause says why a credential check that upstream did not turn down
// failed.
func (o *operation) probeCause(p probeResult) string {
	if p.err != nil {
		return fmt.Sprintf("could not set up the credential check (%v)", p.err)
	}
	_, cause := classify(p.rc, p.timedOut, p.out, o.probeCapped())
	return cause
}

// probe checks that upstream accepts the caller's credentials, since serving
// the cache without an update of its own is gated on that. Upstream
// authenticates the info/refs GET, so the fetch asks for a glob that matches
// nothing rather than HEAD, which an empty repo lacks. Under protocol v2
// ls-refs then sends only that prefix and gets no refs back, where ls-remote
// would list every ref of a large repository.
//
// The fetch runs in a throwaway empty repo, not the mirror, so it needs no
// lock: the mirror's tmp_pack_* cleanup relies on no fetch running there
// without one.
func (o *operation) probe() probeResult {
	start := time.Now()
	if o.probing != nil {
		if err := o.startProbing(); err != nil {
			return probeResult{rc: 1, elapsed: time.Since(start), err: err}
		}
		defer func() { <-o.probing }()
	}
	// Under fcgiwrap TMPDIR is unset, so this is /tmp: never inside the cache
	// root, where a request path could name it.
	dir, err := os.MkdirTemp("", "gitproxy-probe-")
	if err == nil {
		defer os.RemoveAll(dir)
		// No template: nothing to copy, and no hooks.
		var out []byte
		out, err = exec.Command("git", "init", "--bare", "--quiet", "--template=", dir).CombinedOutput()
		if err != nil {
			err = fmt.Errorf("git init: %v: %s", err, bytes.TrimSpace(out))
		}
	}
	if err != nil {
		return probeResult{rc: 1, elapsed: time.Since(start), err: err}
	}

	cmd := o.upstreamCmd(o.withLowSpeed("-C", dir,
		"fetch", "--dry-run", "--quiet", "--no-tags", "--no-auto-gc", o.repo.url,
		"refs/heads/gitproxy-probe-*:refs/gitproxy-probe/*")...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	rc, timedOut, err := runCapped(cmd, o.cfg.probeTimeout, o.cfg.probeKillAfter, o.abort)
	if err != nil {
		// git never ran, e.g. fork failed with EAGAIN: a local fault, not a
		// refusal.
		return probeResult{rc: rc, elapsed: time.Since(start), err: fmt.Errorf("start git: %v", err)}
	}
	return probeResult{
		out:      strings.TrimRight(buf.String(), "\n"),
		rc:       rc,
		timedOut: timedOut,
		elapsed:  time.Since(start),
	}
}

// startProbing takes one of the slots that bound a server's concurrent checks.
// Like the wait for the lock, it gives up lockWait after the request arrived.
func (o *operation) startProbing() error {
	// First without waiting: a check after the lock wait may have no time left.
	select {
	case o.probing <- struct{}{}:
		return nil
	default:
	}
	start := time.Now()
	timer := time.NewTimer(time.Until(o.waitUntil))
	defer timer.Stop()
	select {
	case o.probing <- struct{}{}:
		o.log.Printf("Waited %d ms to check the credentials for '%s'", time.Since(start).Milliseconds(), o.repo.url)
		return nil
	case <-timer.C:
		return errors.New("too many credential checks")
	case <-o.abort:
		return errStopping
	}
}
