package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"kontroler-controller/internal/config"
	"kontroler-controller/internal/dag"
	"kontroler-controller/internal/db"
	"kontroler-controller/internal/object"
	"kontroler-controller/internal/queue"
	"kontroler-controller/internal/webhook"
	"kontroler-controller/internal/workers"

	"github.com/google/uuid"
	pgxpool "github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	cron "github.com/robfig/cron/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func main() {
	var configPath string
	var pollDurationStr string
	flag.StringVar(&configPath, "configpath", "", "Path to worker config file (optional)")
	flag.StringVar(&pollDurationStr, "poll", "100ms", "task claim poll duration")
	flag.Parse()

	logger := ctrlzap.New(ctrlzap.UseDevMode(true))
	logf.SetLogger(logger)

	// Prepare context and signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()

	// Determine kube config
	var cfg *rest.Config
	var err error
	if cfgPath := os.Getenv("KUBECONFIG"); cfgPath != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", cfgPath)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		logf.Log.Error(err, "failed to build kubeconfig")
		os.Exit(1)
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		logf.Log.Error(err, "failed to create clientset")
		os.Exit(1)
	}

	// Configure DB manager
	var dbManager db.DBDAGManager
	specParser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	switch os.Getenv("DB_TYPE") {
	case "postgresql":
		pgConfig, err := db.ConfigurePostgres()
		if err != nil {
			logf.Log.Error(err, "failed to configure postgres")
			os.Exit(1)
		}
		pool, err := pgxpool.NewWithConfig(context.Background(), pgConfig)
		if err != nil {
			logf.Log.Error(err, "failed to create postgres pool")
			os.Exit(1)
		}
		defer pool.Close()
		dbManager, err = db.NewPostgresDAGManagerWithMetrics(context.Background(), pool, &specParser)
		if err != nil {
			logf.Log.Error(err, "failed to create postgres dag manager")
			os.Exit(1)
		}
	default:
		// default to sqlite
		cfg, err := db.ConfigureSqlite()
		if err != nil {
			logf.Log.Error(err, "failed to configure sqlite")
			os.Exit(1)
		}
		dbm, dbConn, err := db.NewSqliteManagerWithMetrics(context.Background(), &specParser, cfg)
		if err != nil {
			logf.Log.Error(err, "failed to create sqlite manager")
			os.Exit(1)
		}
		defer dbConn.Close()
		dbManager = dbm
	}

	if err := dbManager.InitaliseDatabase(context.Background()); err != nil {
		logf.Log.Error(err, "failed to initialise database")
		os.Exit(1)
	}

	id := uuid.NewString()

	// Create a simple in-memory queue for the worker
	que := queue.NewMemoryQueue(context.Background())
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		logf.Log.Error(fmt.Errorf("POD_NAMESPACE is required"), "worker namespace is not set")
		os.Exit(1)
	}
	workerPoolName := os.Getenv("WORKERPOOL_NAME")
	if workerPoolName == "" {
		logf.Log.Error(fmt.Errorf("WORKERPOOL_NAME is required"), "worker pool name is not set")
		os.Exit(1)
	}
	taskAllocator := workers.NewTaskAllocator(clientset, id, workerPoolName)

	podName := os.Getenv("POD_NAME")
	if podName == "" {
		logf.Log.Error(fmt.Errorf("POD_NAME is required"), "worker pod name is not set")
		os.Exit(1)
	}
	go leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: workerPoolName, Namespace: namespace},
			Client:     clientset.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: podName},
		},
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leaderCtx context.Context) {
				podWatcher, err := dag.NewTaskWatcher("", namespace, clientset, workers.NewPodEventHandler([]queue.Queue{que}), workerPoolName)
				if err != nil {
					logf.Log.Error(err, "failed to create task watcher")
					return
				}
				eventWatcher, err := dag.NewEventWatcher(namespace, clientset, workers.NewEventHandler([]queue.Queue{que}, clientset, "", workerPoolName))
				if err != nil {
					logf.Log.Error(err, "failed to create event watcher")
					return
				}
				go podWatcher.StartWatching(leaderCtx.Done())
				go eventWatcher.StartWatching(leaderCtx.Done())
			},
			OnStoppedLeading: func() {
				logf.Log.Info("worker watcher leadership stopped")
				cancel()
			},
		},
	})

	var metricsServer *http.Server
	if enabled, _ := strconv.ParseBool(os.Getenv("WORKER_METRICS_ENABLED")); enabled {
		port := os.Getenv("WORKER_METRICS_PORT")
		if port == "" {
			port = "9100"
		}
		metricsServer = &http.Server{Addr: ":" + port, Handler: promhttp.HandlerFor(ctrlmetrics.Registry, promhttp.HandlerOpts{})}
		go func() {
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logf.Log.Error(err, "worker metrics server stopped")
			}
		}()
		defer metricsServer.Shutdown(context.Background())
	}

	logStore, err := object.NewConfiguredLogStore(config.LogStore{
		StoreType:  os.Getenv("LOG_STORE_TYPE"),
		FileSystem: config.FileSystemLogStoreConfig{BaseDir: os.Getenv("LOG_DIR")},
	})
	if err != nil {
		logf.Log.Error(err, "failed to create log store")
		os.Exit(1)
	}
	if logStore == nil {
		logf.Log.Error(fmt.Errorf("S3_BUCKETNAME is required"), "log store is not configured")
		os.Exit(1)
	}

	// webhook channel
	webhookChan := make(chan webhook.WebhookPayload, 10)
	webhookManager := webhook.NewWebhookManager(webhookChan)
	go func() {
		if err := webhookManager.Listen(ctx); err != nil && err != context.Canceled {
			logf.Log.Error(err, "webhook manager stopped")
		}
	}()

	// parse poll duration
	pollDuration, err := time.ParseDuration(pollDurationStr)
	if err != nil {
		pollDuration = 100 * time.Millisecond
	}

	w := workers.NewWorker(que, logStore, webhookChan, dbManager, clientset, taskAllocator, pollDuration, namespace)

	// Start worker
	if err := w.Run(ctx); err != nil {
		logf.Log.Error(err, "worker stopped with error")
		os.Exit(1)
	}

	<-ctx.Done()
	fmt.Println("worker exiting")
}
