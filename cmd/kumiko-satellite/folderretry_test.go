package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/config"
	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/setup"
)

// syncFolderBase is a temp dir the folder filter accepts: on Windows t.TempDir
// lies inside AppData, which the satellite refuses to watch.
func syncFolderBase(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp(os.Getenv("USERPROFILE"), "ksat-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newRetryFixture(t *testing.T) (*runner, *setup.Wizard, config.Config, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	r := &runner{parent: ctx, configPath: filepath.Join(dir, "config.json"), statePath: filepath.Join(dir, "state.json")}
	t.Cleanup(r.stop)
	cfg := config.Config{URL: "https://app.example.com", Token: "ksat_t", Folder: filepath.Join(syncFolderBase(t), "missing")}
	r.adopt(cfg)
	wiz := setup.New(ctx, r.paired, r.SetFolder)
	wiz.OpenFolder(cfg.URL, cfg.Folder)
	return r, wiz, cfg, ctx
}

// sendTick delivers one tick on an unbuffered channel: it returns only once the
// loop is back in its select, so the previous tick is fully processed.
func sendTick(t *testing.T, ticks chan<- time.Time) {
	t.Helper()
	select {
	case ticks <- time.Time{}:
	case <-time.After(5 * time.Second):
		t.Fatal("retry loop did not take the tick")
	}
}

func runRetry(ctx context.Context, r *runner, wiz *setup.Wizard, cfg config.Config) (chan time.Time, <-chan struct{}) {
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() { retrySavedFolder(ctx, r, wiz, cfg, ticks); close(done) }()
	return ticks, done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry loop did not end")
	}
}

func TestRetrySavedFolderStartsOnceFolderExists(t *testing.T) {
	r, wiz, cfg, ctx := newRetryFixture(t)
	ticks, done := runRetry(ctx, r, wiz, cfg)

	// The second send returns only after the first tick was processed.
	sendTick(t, ticks)
	sendTick(t, ticks)
	if r.source() != nil || wiz.State().Phase != setup.PhaseFolder {
		t.Fatal("must not start while the folder is missing")
	}
	if err := os.Mkdir(cfg.Folder, 0o700); err != nil {
		t.Fatal(err)
	}
	sendTick(t, ticks)
	waitDone(t, done)
	if r.source() == nil || wiz.State().Phase != setup.PhaseIdle {
		t.Fatal("sync must be running and the wizard must have left step 2")
	}
}

func TestRetrySavedFolderKeepsUserChoice(t *testing.T) {
	r, wiz, cfg, ctx := newRetryFixture(t)
	chosen := filepath.Join(syncFolderBase(t), "chosen")
	if err := os.Mkdir(chosen, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.SetFolder(chosen); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg.Folder, 0o700); err != nil {
		t.Fatal(err)
	}
	ticks, done := runRetry(ctx, r, wiz, cfg)
	sendTick(t, ticks)
	waitDone(t, done)
	if got := r.Folder(); got != chosen {
		t.Fatalf("retry overwrote the user's folder: %s", got)
	}
	if r.source() == nil {
		t.Fatal("the user's sync must keep running")
	}
}

func TestRetrySavedFolderKeepsFailedUserChoice(t *testing.T) {
	r, wiz, cfg, ctx := newRetryFixture(t)
	if err := r.SetFolder(filepath.Join(syncFolderBase(t), "not-there")); err == nil {
		t.Fatal("want the folder to be refused")
	}
	if err := os.Mkdir(cfg.Folder, 0o700); err != nil {
		t.Fatal(err)
	}
	ticks, done := runRetry(ctx, r, wiz, cfg)
	sendTick(t, ticks)
	waitDone(t, done)
	if r.source() != nil || wiz.State().Phase != setup.PhaseFolder || r.Folder() != cfg.Folder {
		t.Fatal("retry must not start the saved folder after the user tried another one")
	}
}

func TestRetrySavedFolderStopsWhenConfigChanged(t *testing.T) {
	r, wiz, cfg, ctx := newRetryFixture(t)
	if err := os.Mkdir(cfg.Folder, 0o700); err != nil {
		t.Fatal(err)
	}
	repaired := cfg
	repaired.Token = "ksat_new"
	r.adopt(repaired)
	ticks, done := runRetry(ctx, r, wiz, cfg)
	sendTick(t, ticks)
	waitDone(t, done)
	if r.source() != nil || wiz.State().Phase != setup.PhaseFolder {
		t.Fatal("retry must neither start with the old config nor leave the wizard")
	}
}
