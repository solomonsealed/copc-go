package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// stopSignals are the signals that ask a command to stop: Ctrl-C, SIGTERM, and on Unix a
// terminal that closes.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// untilSignal returns a context that ends when one of stopSignals comes, for a command that
// has files to remove before it stops. Once they are gone, end lets the signal end the
// process as if nothing had caught it. A shell loop over many files then stops too, where
// after an exit with a status it would go on to the next file. A second signal ends the
// process at once. Signals that are ignored from the start, as nohup does, stay ignored.
func untilSignal(parent context.Context) (ctx context.Context, end func()) {
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 1)
	for _, s := range stopSignals {
		if !signal.Ignored(s) {
			signal.Notify(signals, s)
		}
	}
	var caught os.Signal
	done := make(chan struct{})
	go func() {
		defer close(done)
		if s, ok := <-signals; ok {
			signal.Stop(signals)
			caught = s
			cancel()
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		close(signals)
		<-done
		cancel()
		if caught == nil {
			return
		}
		if p, err := os.FindProcess(os.Getpid()); err == nil && p.Signal(caught) == nil {
			time.Sleep(time.Second) // it can take a moment
		}
	}
}
