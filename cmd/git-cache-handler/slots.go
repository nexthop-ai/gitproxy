// Copyright Nexthop Systems Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"time"
)

var errNoSlot = errors.New("no slot came free")

// takeSlot puts an element in slots, whose capacity bounds how many requests
// do something at once. It gives up with errNoSlot at the deadline, or with
// errStopping once abort is closed. waited is zero if a slot was free.
func takeSlot(slots chan struct{}, deadline time.Time, abort <-chan struct{}) (waited time.Duration, err error) {
	// First without waiting: after a wait for the lock the deadline may have
	// passed.
	select {
	case slots <- struct{}{}:
		return 0, nil
	default:
	}
	start := time.Now()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
	case <-timer.C:
		err = errNoSlot
	case <-abort:
		err = errStopping
	}
	return time.Since(start), err
}
