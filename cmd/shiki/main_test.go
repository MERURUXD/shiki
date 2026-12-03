package main

import (
	"context"
	"testing"
)

func TestWaitForShutdownRestoresSignalHandling(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stopped := false
	err := waitForShutdown(ctx, func() { stopped = true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("signal notification was still active when graceful shutdown started")
	}
}
