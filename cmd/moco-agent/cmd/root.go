package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	mocoagent "github.com/cybozu-go/moco-agent"
	"github.com/cybozu-go/moco-agent/cert"
	"github.com/cybozu-go/moco-agent/metrics"
	"github.com/cybozu-go/moco-agent/proto"
	"github.com/cybozu-go/moco-agent/server"
	"github.com/cybozu-go/well"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/go-sql-driver/mysql"
	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	"github.com/jmoiron/sqlx"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/robfig/cron/v3"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
)

const (
	grpcDefaultAddr            = ":9080"
	probeDefaultAddr           = ":9081"
	metricsDefaultAddr         = ":8080"
	logRotationScheduleDefault = "*/5 * * * *"
	socketPathDefault          = "/run/mysqld.sock"
)

var config struct {
	address                 string
	probeAddress            string
	metricsAddress          string
	connIdleTime            time.Duration
	connectionTimeout       time.Duration
	logRotationSchedule     string
	logRotationSize         int64
	readTimeout             time.Duration
	maxDelayThreshold       time.Duration
	socketPath              string
	grpcCertDir             string
	transactionQueueingWait time.Duration
	mysqldLocalHost         bool
	migrateSemiSyncPlugins  bool
}

type mysqlLogger struct{}

func (l mysqlLogger) Print(v ...any) {}

var rootCmd = &cobra.Command{
	Use:   "moco-agent",
	Short: "Agent for MySQL instances managed by MOCO",
	Long:  `Agent for MySQL instances managed by MOCO.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		zapLogger, err := zap.NewProduction(zap.AddStacktrace(zapcore.DPanicLevel))
		if err != nil {
			return err
		}
		defer func() { _ = zapLogger.Sync() }()
		rLogger := zapr.NewLogger(zapLogger)

		// Read required values for agent from ENV
		podName := os.Getenv(mocoagent.PodNameEnvKey)
		if podName == "" {
			return fmt.Errorf("%s is empty", mocoagent.PodNameEnvKey)
		}
		fields := strings.Split(podName, "-")
		index, _ := strconv.Atoi(fields[len(fields)-1])
		agentPassword := os.Getenv(mocoagent.AgentPasswordEnvKey)
		if agentPassword == "" {
			return fmt.Errorf("%s is empty", mocoagent.AgentPasswordEnvKey)
		}
		clusterName := os.Getenv(mocoagent.ClusterNameEnvKey)
		if clusterName == "" {
			return fmt.Errorf("%s is empty", mocoagent.ClusterNameEnvKey)
		}

		ctx := context.Background()
		err = initializeMySQLForMOCO(ctx, config.socketPath, rLogger.WithName("init"))
		if err != nil {
			return err
		}

		conf := server.MySQLAccessorConfig{
			Host:              podName,
			Port:              mocoagent.MySQLAdminPort,
			Password:          agentPassword,
			ConnMaxIdleTime:   config.connIdleTime,
			ConnectionTimeout: config.connectionTimeout,
			ReadTimeout:       config.readTimeout,
		}

		if config.mysqldLocalHost {
			conf.Host = "localhost"
		}

		agent, err := server.New(conf, clusterName, config.socketPath, mocoagent.VarLogPath,
			config.maxDelayThreshold, config.transactionQueueingWait, rLogger.WithName("agent"))
		if err != nil {
			return err
		}
		defer func() { _ = agent.CloseDB() }()

		if err := mysql.SetLogger(mysqlLogger{}); err != nil {
			return err
		}

		registry := prometheus.DefaultRegisterer
		metrics.Init(registry, clusterName, index)

		c := cron.New(cron.WithLogger(rLogger.WithName("cron")))
		if _, err := c.AddFunc(config.logRotationSchedule, agent.RotateLog); err != nil {
			rLogger.Error(err, "failed to parse the cron spec", "spec", config.logRotationSchedule)
			return err
		}
		c.Start()
		defer func() {
			ctx := c.Stop()

			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				rLogger.Info("log rotate job did not finish")
			}
		}()

		// Rotate if the file size exceeds logRotationSize
		if config.logRotationSize > 0 {
			ticker := time.NewTicker(time.Second)
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						agent.RotateLogIfSizeExceeded(config.logRotationSize)
					}
				}
			}()
			defer ticker.Stop()
		}

		reloader, err := cert.NewReloader(config.grpcCertDir, rLogger.WithName("cert-reloader"))
		if err != nil {
			return err
		}

		grpcMetrics := grpcprom.NewServerMetrics()
		prometheus.MustRegister(grpcMetrics)

		lis, err := net.Listen("tcp", config.address)
		if err != nil {
			return err
		}

		grpcLogger := rLogger.WithName("grpc")
		grpcLoggingOpts := []logging.Option{
			logging.WithLogOnEvents(logging.FinishCall),
		}

		grpcServer := grpc.NewServer(
			grpc.Creds(credentials.NewTLS(reloader.TLSServerConfig())),
			grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
				MinTime: 10 * time.Second,
			}),
			grpc.ChainUnaryInterceptor(
				grpcMetrics.UnaryServerInterceptor(),
				logging.UnaryServerInterceptor(InterceptorLogger(grpcLogger), grpcLoggingOpts...),
			),
		)
		proto.RegisterAgentServer(grpcServer, server.NewAgentService(agent))
		grpcMetrics.InitializeMetrics(grpcServer)

		// enable server reflection service
		// see https://github.com/grpc/grpc-go/blob/master/Documentation/server-reflection-tutorial.md
		reflection.Register(grpcServer)

		well.Go(func(ctx context.Context) error {
			reloader.Run(ctx, 1*time.Hour)
			return nil
		})
		well.Go(func(ctx context.Context) error {
			return grpcServer.Serve(lis)
		})
		well.Go(func(ctx context.Context) error {
			<-ctx.Done()
			grpcServer.GracefulStop()
			return nil
		})

		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", promhttp.Handler())
		metricsServ := &well.HTTPServer{
			Server: &http.Server{
				Addr:    config.metricsAddress,
				Handler: metricsMux,
			},
		}
		err = metricsServ.ListenAndServe()
		if err != nil {
			return err
		}

		probeMux := http.NewServeMux()
		probeMux.HandleFunc("/healthz", agent.MySQLDHealth)
		probeMux.HandleFunc("/readyz", agent.MySQLDReady)
		probeServ := &well.HTTPServer{
			Server: &http.Server{
				Addr:    config.probeAddress,
				Handler: probeMux,
			},
		}
		err = probeServ.ListenAndServe()
		if err != nil {
			return err
		}

		if err := well.Wait(); err != nil && !well.IsSignaled(err) {
			return err
		}

		return nil
	},
}

// Execute executes the root command.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}

func init() {
	fs := rootCmd.Flags()
	fs.StringVar(&config.address, "address", grpcDefaultAddr, "Listening address and port for gRPC API.")
	fs.StringVar(&config.probeAddress, "probe-address", probeDefaultAddr, "Listening address and port for mysqld health probes.")
	fs.StringVar(&config.metricsAddress, "metrics-address", metricsDefaultAddr, "Listening address and port for metrics.")
	fs.DurationVar(&config.connIdleTime, "max-idle-time", 30*time.Second, "The maximum amount of time a connection may be idle")
	fs.DurationVar(&config.connectionTimeout, "connection-timeout", 5*time.Second, "Dial timeout")
	fs.StringVar(&config.logRotationSchedule, "log-rotation-schedule", logRotationScheduleDefault, "Cron format schedule for MySQL log rotation")
	fs.Int64Var(&config.logRotationSize, "log-rotation-size", 0, "Rotate MySQL log file when it exceeds the specified size in bytes.")
	fs.DurationVar(&config.readTimeout, "read-timeout", 30*time.Second, "I/O read timeout")
	fs.DurationVar(&config.maxDelayThreshold, "max-delay", time.Minute, "Acceptable max commit delay considering as ready; the zero value accepts any delay")
	fs.StringVar(&config.socketPath, "socket-path", socketPathDefault, "Path of mysqld socket file.")
	fs.StringVar(&config.grpcCertDir, "grpc-cert-dir", "/grpc-cert", "gRPC certificate directory")
	fs.DurationVar(&config.transactionQueueingWait, "transaction-queueing-wait", time.Minute, "The maximum amount of time for waiting transaction queueing on replica")
	fs.BoolVar(&config.mysqldLocalHost, "mysqld-localhost", false, "If true, access mysqld on localhost instead of pod name")
	fs.BoolVar(&config.migrateSemiSyncPlugins, "migrate-semi-sync-plugins", false, "If true, replace the deprecated semi-sync plugins (rpl_semi_sync_master/slave) with rpl_semi_sync_source/replica at startup. Temporary flag for staging the migration; it will run unconditionally in a future release")
}

func initializeMySQLForMOCO(ctx context.Context, socketPath string, logger logr.Logger) error {
	ctx = logr.NewContext(ctx, logger)

	var db *sqlx.DB
	st := time.Now()
	for {
		if time.Since(st) > 1*time.Minute {
			return errors.New("giving up connecting mysqld")
		}
		var err error
		db, err = server.GetMySQLConnLocalSocket("root", "", socketPath)
		if err == nil {
			break
		}
		if server.UserNotExists(err) {
			// There is no passwordless 'root'@'localhost' account.
			// It means the initialization has been completed.
			// A migration failure is logged, not fatal: crash-looping the agent
			// would hurt a healthy mysqld more than running unmigrated does.
			// Half-migrated is the exception: the instance has no semi-sync
			// plugin and stays unready, and only a restart retries the
			// migration, so fail the startup.
			logger.Info("MySQL initialization already completed")
			if config.migrateSemiSyncPlugins {
				if err := migrateSemiSyncPlugins(ctx, socketPath); err != nil {
					if errors.Is(err, server.ErrSemiSyncMigrationIncomplete) {
						return err
					}
					logger.Error(err, "semi-sync plugin migration failed on already-initialized instance; continuing without migration")
				}
			}
			return nil
		}

		logger.Error(err, "connecting mysqld failed")

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}

	defer func() { _ = db.Close() }()

	return server.Init(ctx, db, socketPath)
}

// https://github.com/grpc-ecosystem/go-grpc-middleware/blob/ab2131d954af9580c1b49a3d9475f6adbe5de9d3/interceptors/logging/examples/logr/example_test.go#L16-L42
const (
	debugVerbosity = 4
	infoVerbosity  = 2
	warnVerbosity  = 1
	errorVerbosity = 0
)

func InterceptorLogger(l logr.Logger) logging.Logger {
	return logging.LoggerFunc(func(_ context.Context, lvl logging.Level, msg string, fields ...any) {
		l := l.WithValues(fields...)
		switch lvl {
		case logging.LevelDebug:
			l.V(debugVerbosity).Info(msg)
		case logging.LevelInfo:
			l.V(infoVerbosity).Info(msg)
		case logging.LevelWarn:
			l.V(warnVerbosity).Info(msg)
		case logging.LevelError:
			l.V(errorVerbosity).Info(msg)
		default:
			panic(fmt.Sprintf("unknown level %v", lvl))
		}
	})
}

func migrateSemiSyncPlugins(ctx context.Context, socketPath string) error {
	db, err := server.GetMySQLConnLocalSocket(
		mocoagent.AdminUser, os.Getenv(mocoagent.AdminPasswordEnvKey), socketPath)
	if err != nil {
		return fmt.Errorf("failed to connect as admin for plugin migration: %w", err)
	}
	defer func() { _ = db.Close() }()

	return server.MigrateSemiSyncPlugins(ctx, db)
}
