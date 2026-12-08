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
)

// runCapped runs cmd like `timeout --kill-after=killAfter limit cmd`: at the
// deadline the command's whole process group gets SIGTERM, then SIGKILL
// killAfter later. The group matters because the transfer itself runs in
// git-remote-https, a child of git. A zero limit runs cmd without a cap.
//
// timedOut reports whether the deadline fired. The status can't tell: a
// command killed from outside before it, e.g. by the OOM killer, also ends
// with rcKilled, and a command may exit 124 by itself.
func runCapped(cmd *exec.Cmd, limit, killAfter time.Duration) (rc int, timedOut bool, err error) {
	if limit > 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := cmd.Start(); err != nil {
		return rcNotFound, false, err
	}
	if limit <= 0 {
		return exitStatus(cmd.Wait()), false, nil
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	pgid := cmd.Process.Pid

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case err := <-done:
		return exitStatus(err), false, nil
	case <-timer.C:
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)

	kill := time.NewTimer(killAfter)
	defer kill.Stop()
	select {
	case <-done:
		return rcTimedOut, true, nil
	case <-kill.C:
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	<-done
	return rcKilled, true, nil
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
