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

	direwolfv1 "games-on-whales.github.io/direwolf/pkg/generated/clientset/versioned/typed/api/v1alpha1"
	"games-on-whales.github.io/direwolf/pkg/packages"
	"games-on-whales.github.io/direwolf/pkg/util"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	kube, direwolf, _, _, err := util.GetKubernetesClients()
	if err != nil {
		slog.Error("Kubernetes client", "error", err)
		os.Exit(1)
	}
	namespace := os.Getenv("POD_NAMESPACE")
	sessions := func(ctx context.Context) (int, error) {
		return activeEmuDeckSessions(ctx, direwolf.DirewolfV1alpha1().Sessions(namespace), kube.CoreV1().Pods(namespace))
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	installer := packages.Installer{Root: packages.DefaultRoot, Client: client, Probe: packages.Probe}
	for component, source := range map[packages.Component]string{packages.EmuDeck: "/opt/es-de", packages.ShadPS4: "/opt/shadps4", packages.RPCS3: "/opt/rpcs3"} {
		if err := installer.SeedBundled(ctx, component, source); err != nil {
			slog.Error("preserve bundled package", "component", component, "error", err)
			os.Exit(1)
		}
	}
	manager, err := packages.New(packages.DefaultRoot, packages.Sources{Client: client, GitHub: "https://api.github.com", GitLab: "https://gitlab.com/api/v4", ESDE: "https://git.es-de.org/api/v1", Eden: "https://git.eden-emu.dev/api/v1"}, installer, sessions)
	if err != nil {
		slog.Error("initialize packages", "error", err)
		os.Exit(1)
	}
	server := &http.Server{Addr: ":8080", Handler: manager.Handler(), ReadHeaderTimeout: 10 * time.Second}
	finished := make(chan struct{})
	go func() { defer close(finished); manager.Run(ctx) }()
	go func() {
		<-ctx.Done()
		shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := server.Shutdown(shutdown); err != nil {
			slog.Error("shutdown package API", "error", err)
		}
	}()
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("package API", "error", err)
		cancel()
	}
	cancel()
	<-finished
}

// EmuDeck is the only streaming app that mounts the managed packages.
func activeEmuDeckSessions(ctx context.Context, sessions direwolfv1.SessionInterface, pods corev1.PodInterface) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	streams, err := sessions.List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	workers, err := pods.List(ctx, metav1.ListOptions{LabelSelector: "direwolf/app=emudeck"})
	if err != nil {
		return 0, err
	}
	count := len(workers.Items)
	for _, stream := range streams.Items {
		if stream.Spec.GameReference.Name == "emudeck" {
			count++
		}
	}
	return count, nil
}
