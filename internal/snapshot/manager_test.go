package snapshot_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
)

// TestDeleteWhileDownloading: a backup being downloaded can still be
// deleted, by hand or by the schedule's pruning. It leaves the list at
// once, the download finishes intact, and its file goes once the download
// closes it. Windows refuses to remove a file another handle has open
// unless that handle shares delete access.
func TestDeleteWhileDownloading(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const (
		manual  = "shiki-20260101-000000.000.zip"
		autoOld = "shiki-auto-20260102-000000.000.zip"
		autoNew = "shiki-auto-20260103-000000.000.zip"
	)
	content := map[string][]byte{}
	for _, name := range []string{manual, autoOld, autoNew} {
		content[name] = []byte("archive " + name)
		if err := os.WriteFile(filepath.Join(dir, name), content[name], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := snapshot.New(snapshot.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	open := map[string]*os.File{}
	for _, name := range []string{manual, autoOld} {
		f, _, err := m.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		open[name] = f
	}

	if err := m.Delete(manual); err != nil {
		t.Errorf("deleting a backup being downloaded: %v", err)
	}
	m.SetSchedule(0, 1) // prunes autoOld, which is being downloaded
	all, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(all))
	for i, b := range all {
		names[i] = b.Name
	}
	if !slices.Equal(names, []string{autoNew}) {
		t.Errorf("listed while downloads are open: %v", names)
	}
	if err := m.Delete(manual); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("deleting it again: %v", err)
	}

	for name, f := range open {
		got, err := io.ReadAll(f)
		if err != nil || !bytes.Equal(got, content[name]) {
			t.Errorf("download of %s = %q, %v", name, got, err)
		}
		f.Close()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{autoNew}) {
		t.Errorf("files left once downloads closed: %v", left)
	}
}

func TestManagerCreateCancelWhileWaiting(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	dir := filepath.Join(t.TempDir(), "backups")

	var pinCalls atomic.Int32
	var blockMu sync.Mutex
	var blockNext bool
	inPin := make(chan struct{}, 1)
	releasePin := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releasePin) }) }
	t.Cleanup(unblock)

	src := s.src
	src.PinPluginFiles = func() func() {
		pinCalls.Add(1)
		blockMu.Lock()
		block := blockNext
		blockMu.Unlock()
		if block {
			select {
			case inPin <- struct{}{}:
			default:
			}
			<-releasePin
		}
		return func() {}
	}

	m, err := snapshot.New(snapshot.Config{Source: src, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Create a baseline backup to verify it stays intact after cancellations.
	baseline, err := m.Create(context.Background())
	if err != nil {
		t.Fatalf("baseline Create: %v", err)
	}
	baselineBytes, err := os.ReadFile(filepath.Join(dir, baseline.Name))
	if err != nil {
		t.Fatal(err)
	}
	pinCalls.Store(0)

	// A pre-canceled context must never win the select race even when the semaphore is free.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	for i := range 20 {
		if _, err := m.Create(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("iter %d: pre-canceled Create err = %v, want context.Canceled", i, err)
		}
	}
	if got := pinCalls.Load(); got != 0 {
		t.Fatalf("pre-canceled Create called PinPluginFiles %d times, want 0", got)
	}

	// Hold the semaphore with an in-flight backup.
	blockMu.Lock()
	blockNext = true
	blockMu.Unlock()

	firstDone := make(chan error, 1)
	go func() {
		_, err := m.Create(context.Background())
		firstDone <- err
	}()
	select {
	case <-inPin:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first backup to enter PinPluginFiles")
	}

	// Start a second backup and cancel it while waiting for the semaphore.
	waitCtx, cancelWait := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() {
		_, err := m.Create(waitCtx)
		secondDone <- err
	}()
	// Give the waiter a moment to block on the semaphore, then cancel.
	select {
	case err := <-secondDone:
		t.Fatalf("waiter returned before cancel: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancelWait()

	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled waiter to return")
	}
	if got := pinCalls.Load(); got != 1 {
		t.Fatalf("PinPluginFiles calls = %d, want 1", got)
	}

	// Release the first backup and ensure it completes cleanly.
	unblock()
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Create err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first backup to finish")
	}
	if f := m.LastFailure(); f != nil {
		t.Fatalf("LastFailure = %+v, want nil", f)
	}
	gotBaseline, err := os.ReadFile(filepath.Join(dir, baseline.Name))
	if err != nil || !bytes.Equal(gotBaseline, baselineBytes) {
		t.Fatalf("baseline backup corrupted or missing: err=%v", err)
	}
}

func TestManagerCloseCancelsAndWaitsForInFlightCreate(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	dir := filepath.Join(t.TempDir(), "backups")

	var blockMu sync.Mutex
	var blockNext bool
	inPin := make(chan struct{}, 1)
	releasePin := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releasePin) }) }
	t.Cleanup(unblock)

	src := s.src
	src.PinPluginFiles = func() func() {
		blockMu.Lock()
		block := blockNext
		blockMu.Unlock()
		if block {
			select {
			case inPin <- struct{}{}:
			default:
			}
			<-releasePin
		}
		return func() {}
	}

	m, err := snapshot.New(snapshot.Config{Source: src, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	// Make a completed backup first to verify shutdown keeps it intact.
	baseline, err := m.Create(context.Background())
	if err != nil {
		t.Fatalf("baseline Create: %v", err)
	}
	baselineBytes, err := os.ReadFile(filepath.Join(dir, baseline.Name))
	if err != nil {
		t.Fatal(err)
	}

	blockMu.Lock()
	blockNext = true
	blockMu.Unlock()

	createDone := make(chan error, 1)
	go func() {
		_, err := m.Create(context.Background())
		createDone <- err
	}()
	select {
	case <-inPin:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Create to enter PinPluginFiles")
	}

	closeDone := make(chan struct{})
	go func() {
		m.Close()
		close(closeDone)
	}()

	// Close must wait until the in-flight manual Create exits.
	select {
	case <-closeDone:
		t.Fatal("Close returned while manual Create was still in flight")
	case <-time.After(30 * time.Millisecond):
	}

	unblock()

	select {
	case err := <-createDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight Create err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight Create to exit")
	}
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Close to return")
	}

	if f := m.LastFailure(); f != nil {
		t.Fatalf("LastFailure = %+v, want nil", f)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{baseline.Name}) {
		t.Fatalf("dir entries after Close = %v, want [%s]", names, baseline.Name)
	}
	gotBaseline, err := os.ReadFile(filepath.Join(dir, baseline.Name))
	if err != nil || !bytes.Equal(gotBaseline, baselineBytes) {
		t.Fatalf("baseline backup corrupted or missing: err=%v", err)
	}
}

func TestManagerCreateAfterCloseAndIdempotentClose(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	dir := filepath.Join(t.TempDir(), "backups")

	var pinCalls atomic.Int32
	src := s.src
	src.PinPluginFiles = func() func() {
		pinCalls.Add(1)
		return func() {}
	}

	m, err := snapshot.New(snapshot.Config{Source: src, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	m.Close()
	m.Close()

	if _, err := m.Create(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create after Close err = %v, want context.Canceled", err)
	}
	if got := pinCalls.Load(); got != 0 {
		t.Fatalf("PinPluginFiles calls after Close = %d, want 0", got)
	}
	if f := m.LastFailure(); f != nil {
		t.Fatalf("LastFailure = %+v, want nil", f)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("dir entries after closed Create = %d, want 0", len(entries))
	}
}
