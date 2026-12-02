package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"rea-anything/server/internal/cost"
	"rea-anything/server/internal/dshrun"
	"rea-anything/server/internal/estimate"
	"rea-anything/server/internal/filekind"
	"rea-anything/server/internal/httpapi"
	"rea-anything/server/internal/profile"
	"rea-anything/server/internal/queue"
	"rea-anything/server/internal/sandbox"
	"rea-anything/server/internal/store"
	"rea-anything/server/internal/upload"
	"rea-anything/server/internal/worker"
)

const (
	shutdownGrace     = 10 * time.Second
	readHeaderTimeout = 10 * time.Second
	staleJobReason    = "worker restarted while the job was running"
	sweepInterval     = time.Minute
	leftoverInterval  = 10 * time.Minute
	defaultMaxUpload  = 100 << 20
	defaultMinFree    = 2 << 30
	defaultUploadTTL  = 6 * time.Hour
	keyVariable       = "DEEPSEEK_API_KEY"
	maxTimeScale      = 4
)

type command func(ctx context.Context, args []string, stderr io.Writer) error

func commands() map[string]command {
	return map[string]command{"api": runAPI, "worker": runWorker}
}

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`+"\n")
	})
	return mux
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

func runAPI(ctx context.Context, args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("api", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", "127.0.0.1:8080", "listen address")
	dbPath := flags.String("db", "data/app.db", "SQLite database path")
	uploadDir := flags.String("uploads", "data/uploads", "private directory for uploaded files")
	maxUpload := flags.Int64("max-upload-bytes", defaultMaxUpload, "largest accepted upload")
	uploadTTL := flags.Duration("upload-ttl", defaultUploadTTL, "how long an uploaded file is kept")
	metricsAddr := flags.String("metrics-addr", "", "separate listen address for GET /metrics; empty turns metrics off. Never the public address: metrics are not served there")
	workerLanes := flags.Int("worker-lanes", 1, "how many platform-key analyses the worker runs at once; only used to estimate queue waits")
	minFree := flags.Int64("min-free-bytes", defaultMinFree, "free space that must remain on the upload disk after the largest possible upload; 0 turns the check off")
	limits := queue.DefaultLimits()
	flags.IntVar(&limits.MaxQueued, "max-queued", limits.MaxQueued, "most jobs waiting at once")
	flags.IntVar(&limits.OwnerActive, "owner-active", limits.OwnerActive, "platform-key jobs one owner may have queued or running")
	flags.IntVar(&limits.OwnerDaily, "owner-daily", limits.OwnerDaily, "platform-key jobs one owner may start per day")
	flags.IntVar(&limits.IPHourly, "ip-hourly", limits.IPHourly, "uploads one address may make per hour")
	flags.IntVar(&limits.IPPlatformDaily, "ip-platform-daily", limits.IPPlatformDaily, "platform-key jobs one address may start per day, whatever owner token it sends")
	accept := flags.String("accept", string(filekind.APK), "comma-separated file kinds accepted for analysis")
	trustedProxies := flags.String("trusted-proxies", "", "comma-separated addresses or CIDRs of proxies whose forwarding header is believed")
	trustedIPHeader := flags.String("trusted-ip-header", httpapi.DefaultForwardedHeader, "forwarding header read from trusted proxies")
	secureCookies := flags.Bool("secure-cookies", false, "mark the owner cookie Secure even when TLS ends at a proxy in front; turn on whenever the public address is HTTPS")
	if err := flags.Parse(args); err != nil {
		return err
	}
	proxies, err := httpapi.ParseTrustedProxies(*trustedProxies)
	if err != nil {
		return err
	}
	accepted, err := filekind.ParseSet(*accept)
	if err != nil {
		return err
	}
	if missing := profile.Covers(accepted); len(missing) > 0 {
		return fmt.Errorf("no analysis profile for accepted kinds %s; available: %s", strings.Join(missing, ", "), strings.Join(profile.Kinds(), ", "))
	}
	if *maxUpload <= 0 || *uploadTTL <= 0 {
		return errors.New("max-upload-bytes and upload-ttl must be positive")
	}
	if *minFree < 0 {
		return errors.New("min-free-bytes must not be negative")
	}
	db, err := store.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen: %w", err), db.Close())
	}
	logger := log.New(stderr, "", log.LstdFlags)
	api := &httpapi.API{
		Store: db,
		Uploads: &upload.Service{
			Store: db, Dir: *uploadDir, MaxBytes: *maxUpload, Accept: accepted, TTL: *uploadTTL, Now: time.Now,
			MinFreeBytes: *minFree, FreeBytes: upload.FreeBytesOnDisk,
		},
		Log:         logger,
		Now:         time.Now,
		Events:      httpapi.DefaultEventSettings(),
		Limiter:     &queue.Limiter{Store: db, Limits: limits, Now: time.Now},
		WorkerLanes: estimate.Lanes{Platform: *workerLanes},

		TrustedIPHeader: *trustedIPHeader,
		TrustedProxies:  proxies,
		SecureCookies:   *secureCookies,
	}
	mux := newMux()
	api.Routes(mux)
	logger.Printf("api listening on %s", listener.Addr())
	if *metricsAddr == "" {
		return errors.Join(serve(ctx, listener, mux), db.Close())
	}
	if *metricsAddr == *addr {
		return errors.Join(errors.New("metrics-addr must differ from addr"), listener.Close(), db.Close())
	}
	metricsListener, err := net.Listen("tcp", *metricsAddr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen for metrics: %w", err), listener.Close(), db.Close())
	}
	logger.Printf("metrics listening on %s", metricsListener.Addr())
	both, stop := context.WithCancel(ctx)
	defer stop()
	metricsDone := make(chan error, 1)
	go func() {
		metricsDone <- serve(both, metricsListener, api.Metrics())
		stop()
	}()
	publicErr := serve(both, listener, http.NewCrossOriginProtection().Handler(mux))
	stop()
	return errors.Join(publicErr, <-metricsDone, db.Close())
}

type workerOptions struct {
	dbPath, uploadDir, socket, image, network, runtime string
	dockerHost, runnerProxy, hostUploads               string
	ledger, model                                      string
	runLimit, dailyLimit, totalLimit, cpus, timeScale  float64
	maxSteps, concurrency                              int
	maxTokens, memoryBytes, pids                       int64
	timeout, poll                                      time.Duration
}

func parseWorkerFlags(args []string, stderr io.Writer) (workerOptions, error) {
	var o workerOptions
	flags := flag.NewFlagSet("worker", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.dbPath, "db", "data/app.db", "SQLite database path")
	flags.StringVar(&o.uploadDir, "uploads", "data/uploads", "private directory for uploaded files")
	flags.StringVar(&o.socket, "docker-socket", "/var/run/docker.sock", "Docker Engine unix socket")
	flags.StringVar(&o.dockerHost, "docker-host", "", "Docker Engine address (unix:// or tcp://); overrides -docker-socket")
	flags.StringVar(&o.runnerProxy, "runner-proxy", "", "HTTP proxy the runner must use to reach the model API")
	flags.StringVar(&o.hostUploads, "host-uploads", "", "upload directory as the Docker host sees it, when the worker runs in a container")
	flags.StringVar(&o.image, "image", "rea-runner", "runner image")
	flags.StringVar(&o.network, "network", "none", "container network for the runner")
	flags.StringVar(&o.runtime, "runtime", "", "container runtime, for example runsc")
	flags.StringVar(&o.ledger, "ledger", "data/spend.jsonl", "spend ledger path")
	flags.StringVar(&o.model, "model", "deepseek-flash", "model id used by the runner")
	flags.Float64Var(&o.runLimit, "run-limit", 0.50, "USD limit for one analysis")
	flags.Float64Var(&o.dailyLimit, "daily-limit", 5.00, "USD limit per UTC day across platform-key analyses; 0 disables it")
	flags.Float64Var(&o.totalLimit, "total-limit", 0, "USD limit across the whole ledger; 0 disables it")
	flags.IntVar(&o.maxSteps, "max-steps", 40, "model step limit for one analysis")
	flags.Int64Var(&o.maxTokens, "max-tokens", 3_000_000, "token limit for one analysis")
	flags.DurationVar(&o.timeout, "timeout", 10*time.Minute, "wall clock limit for one analysis")
	flags.DurationVar(&o.poll, "poll", 2*time.Second, "how often to look for queued jobs")
	flags.Int64Var(&o.memoryBytes, "memory-bytes", 4<<30, "runner memory limit")
	flags.Float64Var(&o.cpus, "cpus", 2, "runner CPU limit")
	flags.Float64Var(&o.timeScale, "time-scale", 1, "multiply every wall clock limit by this, for slower runtimes such as runsc (1 to 4)")
	flags.Int64Var(&o.pids, "pids", 512, "runner process limit")
	flags.IntVar(&o.concurrency, "concurrency", 1, "platform-key analyses run at the same time, each in its own one-shot container with its own memory and CPU limits")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if o.timeScale < 1 || o.timeScale > maxTimeScale {
		return o, fmt.Errorf("time-scale must be between 1 and %d", maxTimeScale)
	}
	return o, nil
}

func runWorker(ctx context.Context, args []string, stderr io.Writer) error {
	o, err := parseWorkerFlags(args, stderr)
	if err != nil {
		return err
	}
	rates, err := configuredRates(o.model)
	if err != nil {
		return err
	}
	engine := sandbox.NewDocker(o.socket)
	if o.dockerHost != "" {
		if engine, err = sandbox.NewDockerHost(o.dockerHost); err != nil {
			return err
		}
	}
	startup := context.WithoutCancel(ctx)
	db, err := store.Open(startup, o.dbPath)
	if err != nil {
		return err
	}
	recovered, err := db.FailRunningJobs(startup, staleJobReason, time.Now())
	if err != nil {
		return errors.Join(err, db.Close())
	}
	logger := log.New(stderr, "", log.LstdFlags)
	logger.Printf("worker started, %d stale jobs marked failed", recovered)
	sweeper := &upload.Service{Store: db, Dir: o.uploadDir, Now: time.Now}
	swept := make(chan struct{})
	go func() {
		sweepExpired(ctx, sweeper, logger, sweepInterval)
		close(swept)
	}()
	reaped := make(chan struct{})
	go func() {
		removeLeftovers(ctx, engine, db, logger, leftoverInterval)
		close(reaped)
	}()
	apiKey := os.Getenv(keyVariable)
	runner := &worker.Worker{
		Store: db, Sandbox: engine, Rates: func(context.Context) (cost.Rates, error) { return rates, nil },
		Ledger:     cost.OpenLedger(o.ledger),
		CostLimits: cost.Limits{RunUSD: o.runLimit, DailyUSD: o.dailyLimit, TotalUSD: o.totalLimit},
		RunLimits:  dshrun.Limits{MaxSteps: o.maxSteps, MaxTokens: o.maxTokens, Timeout: o.timeout},
		Image:      o.image, Network: o.network, Runtime: o.runtime,
		MemoryBytes: o.memoryBytes, CPUs: o.cpus, PIDs: o.pids, TimeScale: o.timeScale,
		APIKey:      apiKey,
		RunnerProxy: o.runnerProxy, HostUploads: o.hostUploads,
		Poll: o.poll, Log: logger, Now: time.Now, Concurrency: o.concurrency,
	}
	runErr := runner.Run(ctx)
	if runErr != nil {
		return errors.Join(runErr, db.Close())
	}
	<-swept
	<-reaped
	return db.Close()
}

func removeLeftovers(ctx context.Context, engine worker.Leftovers, db *store.Store, logger *log.Logger, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if removed, err := worker.RemoveLeftovers(context.WithoutCancel(ctx), engine, db); err != nil {
			logger.Printf("remove leftover sandboxes: %v", err)
		} else if removed > 0 {
			logger.Printf("removed %d leftover sandboxes", removed)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func sweepExpired(ctx context.Context, uploads *upload.Service, logger *log.Logger, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		removed, err := uploads.Sweep(context.WithoutCancel(ctx))
		if err != nil {
			logger.Printf("sweep expired uploads: %v", err)
		} else if removed > 0 {
			logger.Printf("removed %d expired uploads", removed)
		}
		if abandoned, err := uploads.SweepSessions(context.WithoutCancel(ctx)); err != nil {
			logger.Printf("sweep unfinished uploads: %v", err)
		} else if abandoned > 0 {
			logger.Printf("removed %d unfinished uploads", abandoned)
		}
		if strays, err := uploads.SweepStrays(context.WithoutCancel(ctx)); err != nil {
			logger.Printf("sweep stray upload files: %v", err)
		} else if strays > 0 {
			logger.Printf("removed %d stray upload files", strays)
		}
		if _, err := uploads.Store.DeleteOrphanKeys(context.WithoutCancel(ctx)); err != nil {
			logger.Printf("delete orphan keys: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func dispatch(ctx context.Context, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: server <api|worker> [flags]")
	}
	run, ok := commands()[args[0]]
	if !ok {
		return fmt.Errorf("unknown command %q, want api or worker", args[0])
	}
	return run(ctx, args[1:], stderr)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := dispatch(ctx, os.Args[1:], os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		os.Exit(1)
	}
}
