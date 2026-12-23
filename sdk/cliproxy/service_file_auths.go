package cliproxy

import (
	"context"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

// registerFileAuths registers the auth files and their models before the port opens. The file watcher
// registers them again when it starts, but by then the port is open, and a request that came in between
// got a 400 "unknown provider for model".
//
// It reads the files the way the watcher does. The token store has the same auths, but without their
// plan, priority and excluded models, so the first requests could go to the wrong one.
func (s *Service) registerFileAuths(ctx context.Context, cfg *config.Config) {
	// A plugin may ask the network for the models of an auth, and the start must not wait for that.
	if cfg == nil || cfg.Plugins.Enabled {
		return
	}
	auths, errSynthesize := synthesizer.NewFileSynthesizer().Synthesize(&synthesizer.SynthesisContext{
		Config:      cfg,
		AuthDir:     cfg.AuthDir,
		Now:         time.Now(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if errSynthesize != nil {
		log.Warnf("failed to synthesize file auths: %v", errSynthesize)
		return
	}
	updates := make([]watcher.AuthUpdate, 0, len(auths))
	for _, auth := range auths {
		updates = append(updates, watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, ID: auth.ID, Auth: auth})
	}
	s.handleAuthUpdates(ctx, updates)
}
