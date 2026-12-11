package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/directchat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsauth"
	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
	"github.com/GuaiZai233/FrostAgent/internal/frontend"
	"github.com/GuaiZai233/FrostAgent/internal/instance"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/managementipc"
	"github.com/GuaiZai233/FrostAgent/internal/modelcatalog"
	"github.com/GuaiZai233/FrostAgent/internal/updatecheck"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
)

func run(args []string) error {
	opts, err := parseAppArgs(args, os.Getenv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if opts.migration != "" {
		fd := os.Stdin.Fd()
		return runMigrationCommand(ctx, opts, os.Stdin, isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd), os.Stdout)
	}
	return runWithContext(ctx, opts.dataDir, managementipc.Listen)
}

func runWithContext(ctx context.Context, dataDir string, listenLocal func(string) (net.Listener, error)) error {
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return fmt.Errorf("resolve data directory: %w", err)
	}
	if err := logs.General.EnablePersistence(filepath.Join(dataDir, "control-plane-logs"), logs.DefaultPersistentBytes); err != nil {
		logs.General.Warn(logs.SYSTEM, "control-plane log persistence is degraded")
	}
	defer logs.General.StopPersistence()
	catalogCtx, stopCatalog := context.WithCancel(ctx)
	defer stopCatalog()
	modelcatalog.Start(catalogCtx, modelcatalog.New(
		modelcatalog.DefaultURL,
		filepath.Join(dataDir, "models_dev_cache.json"),
		modelcatalog.RefreshInterval,
	))
	gateway, err := newStorageGateway(ctx, dataDir)
	if err != nil {
		return err
	}
	defer gateway.Close()
	manager, _, generation := gateway.snapshot()
	global := manager.GlobalConfig()
	gateway.prepare = func(next *instance.Manager) error {
		return initializeDockerControlToken(next.GlobalConfig(), os.Getenv)
	}
	if err := gateway.prepare(manager); err != nil {
		return err
	}
	if instanceconfig.ContainerManagement == "true" || instanceconfig.ManagementLoopbackOnly == "true" {
		listen, wsListen := global.Get("LISTEN_ADDR"), global.Get("WS_LISTEN_ADDR")
		if listen == "" {
			listen = instanceconfig.DefaultListenAddr
		}
		if wsListen == "" {
			wsListen = instanceconfig.DefaultWSListenAddr
		}
		if err := instanceconfig.ValidateContainerListeners(listen, wsListen); err != nil {
			return err
		}
	}
	mux := managementMux(gateway)
	local, localErr := listenLocal(managementipc.Endpoint())
	var localServer *http.Server
	var localErrors chan error
	if localErr != nil {
		logs.General.Warn(logs.SYSTEM, fmt.Sprintf("local management unavailable: %v; backend continues with token-authenticated HTTP management", localErr))
	} else {
		localServer = managementipc.Server(mux)
		defer localServer.Close()
		localErrors = make(chan error, 1)
		go func() { localErrors <- localServer.Serve(local) }()
	}
	if strings.TrimSpace(global.Get("CONTROL_TOKEN")) == "" {
		logs.General.Warn(logs.SYSTEM, "HTTP management is locked until a management token is configured; run frostctl bootstrap init when local IPC is available, or restart with FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN to initialize the selected database")
	}
	wsMux := http.NewServeMux()
	wsMux.Handle("/instances/", instanceWebSocketHandler(gateway))
	listeners := newListenerSet()
	applyListeners := func(global *instanceconfig.Store) error {
		listen := global.Get("LISTEN_ADDR")
		if listen == "" {
			listen = instanceconfig.DefaultListenAddr
		}
		wsListen := global.Get("WS_LISTEN_ADDR")
		if wsListen == "" {
			wsListen = instanceconfig.DefaultWSListenAddr
		}
		if err := instanceconfig.ValidateListeners(listen, wsListen); err != nil {
			return err
		}
		handlers := map[string]http.Handler{listen: corsMiddleware(mux, global.Get)}
		if wsListen != listen {
			handlers[wsListen] = wsMux
		}
		return listeners.Apply(handlers)
	}
	gateway.apply = func(next *instance.Manager, applyRuntime func() error) error {
		if err := applyListeners(next.GlobalConfig()); err != nil {
			return err
		}
		return applyRuntime()
	}
	manager.SetGlobalApplyHook(func(applyRuntime func() error) error { return gateway.apply(manager, applyRuntime) })
	if err := applyListeners(global); err != nil {
		return err
	}
	lastApplied := global.Snapshot()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	select {
	case <-ctx.Done():
	case err = <-localErrors:
	case err = <-listeners.errors:
	case <-ticker.C:
	}
	for ctx.Err() == nil && err == nil {
		gateway.switchMu.Lock()
		manager, _, currentGeneration := gateway.snapshot()
		if manager != nil {
			global = manager.GlobalConfig()
			if currentGeneration != generation {
				generation = currentGeneration
				lastApplied = global.Snapshot()
			}
			current := global.Snapshot()
			if !maps.Equal(lastApplied, current) {
				applyErr := applyListeners(global)
				if applyErr == nil {
					applyErr = manager.ApplyGlobalSettings()
					if applyErr == nil {
						lastApplied = current
					}
				}
				if applyErr != nil {
					logs.General.Warn(logs.SYSTEM, fmt.Sprintf("应用全局设置失败，恢复旧值: %v", applyErr))
					if rollbackErr := restoreGlobalSettings(global, lastApplied); rollbackErr != nil {
						err = rollbackErr
					}
					if err == nil {
						err = applyListeners(global)
					}
					if err == nil {
						err = manager.ApplyRestoredGlobalSettings()
					}
				}
			}
		}
		gateway.switchMu.Unlock()
		if err != nil {
			break
		}
		select {
		case <-ctx.Done():
		case err = <-localErrors:
		case err = <-listeners.errors:
		case <-ticker.C:
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if localServer != nil {
		_ = localServer.Shutdown(shutdown)
	}
	listeners.Close(shutdown)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func restoreGlobalSettings(global *instanceconfig.Store, previous map[string]string) error {
	current := global.Snapshot()
	for key := range current {
		if _, exists := previous[key]; !exists {
			if err := global.Update(key, "", true); err != nil {
				return err
			}
		}
	}
	for key, value := range previous {
		if current[key] != value {
			if err := global.Update(key, value, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func managementMux(manager http.Handler) http.Handler {
	return managementMuxWithUpdateSource(manager, updatecheck.Source{
		Current: updatecheck.Build{Display: buildinfo.DisplayVersion(), Version: buildinfo.Version, Commit: buildinfo.SourceCommit()},
	})
}

func managementMuxWithUpdateSource(manager http.Handler, source updatecheck.Source) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/storage", manager)
	mux.Handle("/api/storage/status", manager)
	mux.Handle("/api/diagnostics", manager)
	mux.Handle("/frostagent.v1.SettingsService/", manager)
	mux.Handle("/api/instances", manager)
	mux.Handle("/api/update-check", managementReadHandler(manager, updatecheck.Handler(source)))
	mux.Handle("/api/version", managementReadHandler(manager, updatecheck.VersionHandler(source)))
	if gateway, ok := manager.(interface{ SecurityHandler() http.Handler }); ok {
		mux.Handle("/api/security/", gateway.SecurityHandler())
	} else if registry, ok := manager.(*instance.Manager); ok {
		mux.Handle("/api/security/", securityHandlerFor(registry))
	}
	mux.Handle("/api/instances/", manager)
	mux.Handle("/instances/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAdapterWebSocketPath(r.URL.Path) && !directchat.IsRequest(r) && instanceconfig.ContainerManagement == "true" && instanceconfig.ManagementLoopbackOnly != "true" {
			// Bridge images expose management independently of WS_LISTEN_ADDR.
			// Apply this policy at the listener boundary, not inside the shared
			// gateway, which also dispatches the dedicated adapter listener.
			r = wsauth.RequireToken(r)
		}
		manager.ServeHTTP(w, r)
	}))
	mux.Handle("/api/actionscat/", manager)
	mux.Handle("/api/v1/actionscat/", manager)
	mux.Handle("/api/v1/messages/send", manager)
	mux.Handle("/frostagent.v1.LogService/", manager)
	mux.Handle("/frostagent.v1.ModelRouterService/", manager)
	mux.Handle("/frostagent.v1.MCPService/", http.NotFoundHandler())
	mux.Handle("/api/log-images/", manager)
	mux.Handle("/", frontend.Handler())
	if provider, ok := manager.(interface{ ControlPlaneGetenv() func(string) string }); ok {
		return managementAuthMiddleware(mux, provider.ControlPlaneGetenv())
	}
	return mux
}

func managementAuthMiddleware(next http.Handler, getenv func(string) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		mock := isAdapterWebSocketPath(path) && directchat.IsRequest(r)
		management := strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/instances/") ||
			strings.HasPrefix(path, "/frostagent.v1.")
		if !management || path == "/api/v1/messages/send" ||
			(isAdapterOrMessagePath(path) && !mock) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		header := r.Header
		if mock {
			var err error
			header, err = directChatAuthHeaders(r)
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		ctx, err := managementauth.Authenticate(r.Context(), header, getenv)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func hasProxyHeaders(r *http.Request) bool {
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP"} {
		if strings.TrimSpace(r.Header.Get(name)) != "" {
			return true
		}
	}
	return false
}

func isAdapterOrMessagePath(path string) bool {
	parts := strings.SplitN(strings.TrimPrefix(path, "/instances/"), "/", 2)
	if len(parts) != 2 || !strings.HasPrefix(path, "/instances/") {
		return false
	}
	return parts[1] == "ws/onebot" || parts[1] == "api/v1/messages/send"
}

func isAdapterWebSocketPath(path string) bool {
	parts := strings.Split(strings.TrimPrefix(path, "/instances/"), "/")
	return strings.HasPrefix(path, "/instances/") && len(parts) == 3 && parts[1] == "ws" &&
		parts[2] == "onebot"
}

// Keep the adapter listener separate from the HTTP management surface.
func instanceWebSocketHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAdapterWebSocketPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		// Mock connections belong to Direct Chat on the management listener, not
		// the adapter ingress, even when they omit Origin.
		if directchat.IsRequest(r) {
			http.Error(w, "mock connections require the management listener", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
