// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"sync"
	"syscall"
	"time"
)

// tryLock takes an exclusive flock(2) on f if it is free.
func tryLock(f *os.File) (bool, error) {
	err := flockRetry(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// lockWithTimeout takes an exclusive flock(2) on f, giving up after wait.
//
// The wait is a blocking flock in a goroutine rather than a LOCK_NB poll: the
// kernel hands a released lock to a blocked waiter, so a poller would lose
// every race to requests blocked in flock(1) or here. If the wait is given up
// and the lock arrives later, it is released at once.
//
// The goroutine waits on a duplicate of f's descriptor, which shares f's lock.
// The caller may close f once the wait is given up, and the kernel may then
// give its number to another file, whose lock the goroutine would release.
func lockWithTimeout(f *os.File, wait time.Duration) (bool, error) {
	fd, err := dupCloseOnExec(int(f.Fd()))
	if err != nil {
		return false, err
	}
	var mu sync.Mutex
	abandoned := false
	hooks := testLockHooks
	done := make(chan lockResult, 1)
	go func() {
		err := flockRetry(fd, syscall.LOCK_EX)
		mu.Lock()
		defer mu.Unlock()
		// Decided under mu, so a result sent after abandoning never keeps it.
		kept := err == nil && !abandoned
		if err == nil && !kept {
			_ = syscall.Flock(fd, syscall.LOCK_UN)
		}
		// Before reporting: closing f releases a kept lock only once no
		// duplicate is left.
		_ = syscall.Close(fd)
		done <- lockResult{err: err, kept: kept}
		if hooks != nil {
			hooks.reported()
		}
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.kept, r.err
	case <-timer.C:
	}
	mu.Lock()
	abandoned = true
	mu.Unlock()
	if hooks != nil {
		hooks.gaveUp()
	}
	// The lock may have arrived between the timer firing and abandoning it.
	select {
	case r := <-done:
		return r.kept, r.err
	default:
		return false, nil
	}
}

// dupCloseOnExec duplicates fd without leaking the duplicate to a program
// started concurrently.
func dupCloseOnExec(fd int) (int, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	d, err := syscall.Dup(fd)
	if err == nil {
		syscall.CloseOnExec(d)
	}
	return d, err
}

// lockResult is what the waiting goroutine reports; kept means it holds the
// lock for the caller.
type lockResult struct {
	err  error
	kept bool
}

// lockHooks let a test order the lock arriving against the wait being given
// up.
type lockHooks struct {
	gaveUp   func() // after abandoning the wait, before checking for a result
	reported func() // after the waiting goroutine has sent its result
}

// testLockHooks is nil outside tests. lockWithTimeout reads it once on entry,
// so a wait left over from an earlier call never runs a later test's hooks.
var testLockHooks *lockHooks

// flockRetry is flock(2) restarted after signals; the Go runtime's own
// signals would otherwise end a blocking wait early with EINTR.
func flockRetry(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
