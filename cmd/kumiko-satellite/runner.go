package main

import (
	"context"
	"log"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/api"
	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/config"
	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/desktop"
	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/filter"
	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/status"
	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/syncer"
)

// runner owns the running sync engine so pairing and settings can replace it
// inside the same process.
type runner struct {
	parent     context.Context
	configPath string
	statePath  string

	mu     sync.Mutex
	cfg    config.Config
	engine *syncer.Engine
	cancel context.CancelFunc
	done   chan struct{}
	// userTookOver is set before a user-driven start is attempted, even one that
	// fails: a failed choice leaves cfg and engine untouched, so the idle check
	// alone could not tell the background retry to back off. Re-confirming the
	// saved folder does not count: the retry keeps waiting for a late drive.
	userTookOver bool
}

// start (re)starts the sync with cfg after saving it.
func (r *runner) start(cfg config.Config) error {
	_, err := r.startWith(cfg, false)
	return err
}

func (r *runner) markUserTookOver() {
	r.mu.Lock()
	r.userTookOver = true
	r.mu.Unlock()
}

// startIfIdle is start for the background retry: it leaves a sync alone that
// the user started, and a config the user changed (re-pairing, other folder),
// in the meantime. started is false in those cases.
func (r *runner) startIfIdle(cfg config.Config) (started bool, err error) {
	return r.startWith(cfg, true)
}

func (r *runner) startWith(cfg config.Config, onlyIfIdle bool) (bool, error) {
	if err := filter.CheckFolder(cfg.Folder); err != nil {
		return false, err
	}
	client, err := api.New(cfg.URL, cfg.Token)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if onlyIfIdle && (r.userTookOver || r.engine != nil || r.cfg != cfg) {
		return false, nil
	}
	r.stopLocked()
	if err := config.Save(r.configPath, cfg); err != nil {
		return false, err
	}
	engine := syncer.New(cfg.Folder, r.statePath, client)
	// Asynchronous: the heartbeat goroutine calls this while a restart may hold
	// r.mu and wait for that very goroutine.
	client.SetOnMoved(func(newURL string) { go r.moved(engine, newURL) })
	ctx, cancel := context.WithCancel(r.parent)
	done := make(chan struct{})
	r.cfg, r.engine, r.cancel, r.done = cfg, engine, cancel, done
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); engine.RunHeartbeat(ctx, client, version, heartbeatEvery) }()
	go func() { defer wg.Done(); engine.Run(ctx, scanEvery) }()
	go func() { wg.Wait(); close(done) }()
	return true, nil
}

// moved stores the address the app announced. The client already switched, so
// the engine keeps running; a stale engine (replaced meanwhile) is ignored.
func (r *runner) moved(engine *syncer.Engine, newURL string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.engine != engine {
		return
	}
	if cfg, err := recordMove(r.configPath, r.cfg, newURL, engine); err == nil {
		r.cfg = cfg
	}
}

// recordMove saves the new app address and reports it in the event log and log.
func recordMove(configPath string, cfg config.Config, newURL string, engine *syncer.Engine) (config.Config, error) {
	cfg.URL = newURL
	if err := config.Save(configPath, cfg); err != nil {
		engine.NoteInfo("App moved, address could not be saved: " + err.Error())
		log.Printf("app moved, address could not be saved: %v", err)
		return cfg, err
	}
	host := newURL
	if u, err := url.Parse(newURL); err == nil && u.Host != "" {
		host = u.Host
	}
	engine.NoteInfo("App moved to " + host)
	log.Printf("App moved to %s", host)
	return cfg, nil
}

func (r *runner) stopLocked() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	<-r.done
	r.cancel, r.engine = nil, nil
}

func (r *runner) source() status.Source {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.engine == nil {
		return nil
	}
	return r.engine
}

func (r *runner) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
}

// paired takes the new token. Without a folder the config is only saved (step
// 2 of the setup still has to choose one); with a folder the sync restarts.
func (r *runner) paired(cfg config.Config) error {
	r.markUserTookOver()
	if cfg.Folder != "" {
		return r.start(cfg)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	if err := config.Save(r.configPath, cfg); err != nil {
		return err
	}
	r.cfg = cfg
	return nil
}

// adopt remembers a saved config without starting the sync.
func (r *runner) adopt(cfg config.Config) {
	r.mu.Lock()
	r.cfg = cfg
	r.mu.Unlock()
}

// AppURL, Folder, DeviceName, SetFolder, Autostart and SetAutostart implement status.Settings.
func (r *runner) AppURL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.URL
}

func (r *runner) Folder() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.Folder
}

func (r *runner) DeviceName() string {
	r.mu.Lock()
	engine := r.engine
	r.mu.Unlock()
	if engine == nil {
		return ""
	}
	return engine.DeviceName()
}

// sameFolderPath compares by name: Windows paths are case-insensitive, and
// os.SameFile is no option because the saved folder may be missing right now.
func sameFolderPath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (r *runner) SetFolder(folder string) error {
	r.mu.Lock()
	cfg := r.cfg
	r.mu.Unlock()
	if !sameFolderPath(folder, cfg.Folder) {
		r.markUserTookOver()
	}
	cfg.Folder = folder
	return r.start(cfg)
}

func (r *runner) Autostart() bool            { return desktop.AutostartEnabled() }
func (r *runner) SetAutostart(on bool) error { return desktop.SetAutostart(on) }
