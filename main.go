// mc-controller: a self-service portal for Minecraft servers on Kubernetes.
// See README.md.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/Gustavo-DMS/mc-controller/internal/config"
	"github.com/Gustavo-DMS/mc-controller/internal/modpacks"
	"github.com/Gustavo-DMS/mc-controller/internal/servers"
	"github.com/Gustavo-DMS/mc-controller/internal/web"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	rc, err := kubeConfig()
	if err != nil {
		return err
	}
	kc, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}
	mgr := servers.NewManager(kc, cfg.Namespace, servers.Options{
		Domain:       cfg.Domain,
		StorageClass: cfg.StorageClass,
		StorageSize:  cfg.StorageSize,
		CFSecret:     cfg.CFSecret,
		MapsClaim:    cfg.MapsClaim,
		MapImage:     cfg.MapImage,
		MapTimeZone:  cfg.MapTimeZone,
	})
	// Render CronJobs for servers made before maps, and BlueMap upgrades.
	syncCtx, cancelSync := context.WithTimeout(context.Background(), 30*time.Second)
	packs := modpacks.New(cfg.CFAPIKey)
	if err := mgr.SyncMaps(syncCtx, func(ctx context.Context, t servers.Type, modpack string) (string, error) {
		if t == servers.CurseForge {
			return packs.CurseForge(ctx, modpack)
		}
		return packs.Modrinth(ctx, modpack)
	}); err != nil {
		log.Warn("sync map cronjobs", "err", err)
	}
	cancelSync()
	app, err := web.New(cfg, mgr, packs, log)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: the log stream is long-lived.
		IdleTimeout: 2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	log.Info("listening", "addr", cfg.Addr, "namespace", cfg.Namespace, "domain", cfg.Domain)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// kubeConfig uses the pod's ServiceAccount in the cluster, or ~/.kube/config
// (or $KUBECONFIG) for local development.
func kubeConfig() (*rest.Config, error) {
	if c, err := rest.InClusterConfig(); err == nil {
		return c, nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
}
