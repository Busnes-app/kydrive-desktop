package main

import (
	"errors"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
)

// A keyring request can wait for a password the user never enters, and go-keyring has no
// deadline. So one request runs at a time, each with a deadline. One that is late still runs:
// until it ends the next ones fail at once, so an old write never follows a newer one.

var ringWait = 30 * time.Second // a variable for tests

var ring struct {
	turn sync.Mutex // one caller at a time
	mu   sync.Mutex // guards late
	late bool       // an abandoned request has not ended yet
}

// ask runs f. undo, if any, runs once an f that was given up on ends after all.
func ask[T any](undo func(), f func() (T, error)) (T, error) {
	ring.turn.Lock()
	defer ring.turn.Unlock()
	var v, none T
	var err error
	ring.mu.Lock()
	busy := ring.late
	ring.mu.Unlock()
	if busy {
		return none, errKeyringUnavailable
	}
	given, done := false, make(chan struct{}) // given: given up on, under ring.mu
	go func() {
		got, gotErr := f()
		ring.mu.Lock()
		if !given {
			v, err = got, gotErr
			close(done)
			ring.mu.Unlock()
			return
		}
		ring.mu.Unlock()
		if undo != nil { // also after an error: the item may be there all the same
			undo()
		}
		ring.mu.Lock()
		ring.late = false
		ring.mu.Unlock()
	}()
	timer := time.NewTimer(ringWait)
	defer timer.Stop()
	select {
	case <-done:
		return v, err
	case <-timer.C:
	}
	ring.mu.Lock()
	defer ring.mu.Unlock()
	select {
	case <-done: // just in time
		return v, err
	default:
	}
	given, ring.late = true, true
	return none, errKeyringUnavailable
}

func ringGet(user string) (string, error) {
	get := migrationGet
	return ask(nil, func() (string, error) { return get(keyringService, user) })
}

func ringDelete(user string) error {
	del := migrationDelete
	_, err := ask(nil, func() (struct{}, error) { return struct{}{}, del(keyringService, user) })
	return err
}

// ringSet stores value and reads it back: a dismissed prompt answers like a stored item.
func ringSet(user, value string) error { return ringPut(nil, user, value) }

// ringNew is ringSet for a new link. One stored too late goes again: the person may never try
// again, and a link given up on has no pass that would remove what is noted.
func ringNew(user, value string) error {
	del := migrationDelete
	return ringPut(func() { del(keyringService, user) }, user, value)
}

func ringPut(undo func(), user, value string) error {
	set := migrationSet
	_, err := ask(undo, func() (struct{}, error) {
		if err := set(keyringService, user, value); err != nil {
			return struct{}{}, err
		}
		if got, err := keyring.Get(keyringService, user); err != nil || got != value {
			return struct{}{}, errors.New("the OS keyring did not store the item")
		}
		return struct{}{}, nil
	})
	return err
}
