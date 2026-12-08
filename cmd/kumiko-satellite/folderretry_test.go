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

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRetrySavedFolderStartsOnceFolderExists(t *testing.T) {
	r, wiz, cfg, ctx := newRetryFixture(t)
	go retrySavedFolder(ctx, r, wiz, cfg, 10*time.Millisecond)

	time.Sleep(50 * time.Millisecond)
	if r.source() != nil || wiz.State().Phase != setup.PhaseFolder {
		t.Fatal("must not start while the folder is missing")
	}
	if err := os.Mkdir(cfg.Folder, 0o700); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "sync start", func() bool { return r.source() != nil })
	waitFor(t, "wizard leaves step 2", func() bool { return wiz.State().Phase == setup.PhaseIdle })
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
	go retrySavedFolder(ctx, r, wiz, cfg, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	if got := r.Folder(); got != chosen {
		t.Fatalf("retry overwrote the user's folder: %s", got)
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
	done := make(chan struct{})
	go func() { retrySavedFolder(ctx, r, wiz, cfg, 10*time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not end after the config changed")
	}
	if r.source() != nil || wiz.State().Phase != setup.PhaseFolder {
		t.Fatal("retry must neither start with the old config nor leave the wizard")
	}
}
