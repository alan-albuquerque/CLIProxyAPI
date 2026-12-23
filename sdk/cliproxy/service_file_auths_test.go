package cliproxy

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestServiceRun_RegistersFileAuthsBeforeThePortOpens(t *testing.T) {
	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("listen: %v", errListen)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("close listener: %v", errClose)
	}

	const authID = "claude-before-the-port-opens.json"
	authDir := t.TempDir()
	authJSON := `{"type":"claude","email":"user@example.com","access_token":"token","priority":7}`
	if errWrite := os.WriteFile(filepath.Join(authDir, authID), []byte(authJSON), 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("{}"), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}

	reg := internalregistry.GetGlobalRegistry()
	reg.UnregisterClient(authID)
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	model := internalregistry.GetClaudeModels()[0].ID

	cfg := &config.Config{Host: "127.0.0.1", Port: port, AuthDir: authDir}
	cfg.Routing.ClaudeUsageRefreshInterval = "0s"
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var service *Service
	hasModel, priority := false, ""
	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(cfgPath).
		// The hook is the last thing that runs before the port opens.
		WithHooks(Hooks{OnBeforeStart: func(*config.Config) {
			hasModel = reg.ClientSupportsModel(authID, model)
			if auth, ok := service.coreManager.GetByID(authID); ok {
				priority = auth.Attributes["priority"]
			}
			cancel()
		}}).
		Build()
	if errBuild != nil {
		t.Fatalf("build service: %v", errBuild)
	}
	if errRun := service.Run(runCtx); !errors.Is(errRun, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", errRun)
	}

	if !hasModel {
		t.Errorf("%s was not registered for %s when the port opened", model, authID)
	}
	if priority != "7" {
		t.Errorf("priority when the port opened = %q, want the 7 from the auth file", priority)
	}
}
