// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// Exit statuses as a shell reports them. Failure classification and the
// "rc=" in log lines are in these terms.
const (
	rcTimedOut = 124 // timeout(1): the command ended after SIGTERM at the deadline
	rcKilled   = 128 + int(syscall.SIGKILL)
	rcNotFound = 127
	// The command was terminated on shutdown.
	rcTerminated = 128 + int(syscall.SIGTERM)
)

// runCapped runs cmd like `timeout --kill-after=killAfter limit cmd`: at the
// deadline the command's whole process group gets SIGTERM, then SIGKILL
// killAfter later. The group matters because the transfer itself runs in
// git-remote-https, a child of git. A zero limit runs cmd without a cap.
//
// timedOut reports whether the deadline fired. The status can't tell: a
// command killed from outside before it, e.g. by the OOM killer, also ends
// with rcKilled, and a command may exit 124 by itself.
//
// Closing abort, unless it is nil, ends the command the same way, reported as
// killed by SIGTERM.
func runCapped(cmd *exec.Cmd, limit, killAfter time.Duration, abort <-chan struct{}) (rc int, timedOut bool, err error) {
	select {
	case <-abort:
		return rcTerminated, false, nil
	default:
	}
	if limit > 0 || abort != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := cmd.Start(); err != nil {
		return rcNotFound, false, err
	}
	if limit <= 0 && abort == nil {
		return exitStatus(cmd.Wait()), false, nil
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	pgid := cmd.Process.Pid

	var deadline <-chan time.Time
	if limit > 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		deadline = timer.C
	}
	aborted := false
	select {
	case err := <-done:
		return exitStatus(err), false, nil
	case <-deadline:
	case <-abort:
		aborted = true
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)

	kill := time.NewTimer(killAfter)
	defer kill.Stop()
	select {
	case <-done:
		if aborted {
			return rcTerminated, false, nil
		}
		return rcTimedOut, true, nil
	case <-kill.C:
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	<-done
	return rcKilled, !aborted, nil
}

// exitStatus converts the result of cmd.Wait to a shell's $?.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 1
}

// exited reports whether err, from running a command, means the command ran
// and exited with a status, rather than failing to start or being killed by a
// signal.
func exited(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.Exited()
}
