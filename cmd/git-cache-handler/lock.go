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

// mirrorLock is a request's hold on, or wait for, a mirror's lock file.
type mirrorLock struct {
	*os.File
	// Shared by a server's requests for the mirror, nil for CGI: holds an
	// element while one of them has or waits for the flock. A wait for flock(2)
	// blocks a thread, and goes on after its request gave up, so only one
	// request at a time gets to it; the others wait for the gate.
	gate   chan struct{}
	inGate bool
}

// Close releases the lock. It may be called again.
func (l *mirrorLock) Close() {
	l.File.Close()
	l.leave()
}

func (l *mirrorLock) leave() {
	if l.inGate {
		l.inGate = false
		<-l.gate
	}
}

// try takes the lock if it is free.
func (l *mirrorLock) try() (bool, error) {
	if l.gate != nil {
		select {
		case l.gate <- struct{}{}:
			l.inGate = true
		default:
			return false, nil
		}
	}
	ok, err := tryLock(l.File)
	if !ok {
		l.leave()
	}
	return ok, err
}

// wait takes the lock, giving up after d, or with an error once abort is
// closed.
func (l *mirrorLock) wait(d time.Duration, abort <-chan struct{}) (bool, error) {
	if l.gate == nil {
		return lockWithTimeout(l.File, d, abort, nil)
	}
	deadline := time.Now().Add(d)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case l.gate <- struct{}{}:
	case <-timer.C:
		return false, nil
	case <-abort:
		return false, errStopping
	}
	// If the wait is given up, the gate stays shut until flock(2) returns.
	ok, err := lockWithTimeout(l.File, time.Until(deadline), abort, func() { <-l.gate })
	l.inGate = ok
	return ok, err
}

var errStopping = errors.New("the server is stopping")

// tryLock takes an exclusive flock(2) on f if it is free.
func tryLock(f *os.File) (bool, error) {
	err := flockRetry(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// lockWithTimeout takes an exclusive flock(2) on f, giving up after wait, or
// with an error once abort is closed. If it returns without the lock, ended,
// unless nil, is called when the attempt is over, which can be long after.
//
// The wait is a blocking flock in a goroutine rather than a LOCK_NB poll: the
// kernel hands a released lock to a blocked waiter, so a poller would lose
// every race to requests blocked in flock(1) or here. If the wait is given up
// and the lock arrives later, it is released at once.
//
// The goroutine waits on a duplicate of f's descriptor, which shares f's lock.
// The caller may close f once the wait is given up, and the kernel may then
// give its number to another file, whose lock the goroutine would release.
func lockWithTimeout(f *os.File, wait time.Duration, abort <-chan struct{}, ended func()) (bool, error) {
	if ended == nil {
		ended = func() {}
	}
	fd, err := dupCloseOnExec(int(f.Fd()))
	if err != nil {
		ended()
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
		if !kept {
			ended()
		}
		done <- lockResult{err: err, kept: kept}
		if hooks != nil {
			hooks.reported()
		}
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	var gaveUp error
	select {
	case r := <-done:
		return r.kept, r.err
	case <-timer.C:
	case <-abort:
		gaveUp = errStopping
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
		return false, gaveUp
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
