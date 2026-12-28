package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/chaitin/agent-compose/pkg/agentcompose/adapters"
	agentcomposeapp "github.com/chaitin/agent-compose/pkg/agentcompose/app"
	"github.com/chaitin/agent-compose/pkg/agentcompose/proxy"
	"github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/health"
	storagedb "github.com/chaitin/agent-compose/pkg/storage/database"
	"github.com/chaitin/agent-compose/pkg/telemetry"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/joho/godotenv"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/lmittmann/tint"
	"github.com/samber/do/v2"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck // h2c is required for unencrypted HTTP/2 compatibility with Connect bidi streams.
	"google.golang.org/grpc/codes"
)

type daemonRunner func(context.Context) error

const (
	daemonStatusTimeout = 5 * time.Second
	daemonDialTimeout   = 30 * time.Second
)

type DaemonOptions struct {
	LoadDotEnv      bool
	SetRlimit       bool
	StartBackground func(do.Injector) error
	StopBackground  func(context.Context, do.Injector) error
}

type DaemonApp struct {
	DI        do.Injector
	Echo      *echo.Echo
	Logger    *slog.Logger
	Config    *config.Config
	Database  *storagedb.Database
	Telemetry *telemetry.Provider
	// EgressProxy decides a sandbox's outbound connections before the daemon
	// opens them. It is served on the TCP listener a sandbox can reach; the unix
	// socket stays daemon-only.
	EgressProxy     *proxy.EgressProxy
	runtimeEcho     *echo.Echo
	startBackground func(do.Injector) error
	stopBackground  func(context.Context, do.Injector) error
	startOnce       sync.Once
	startErr        error
	shutdownTimeout time.Duration
}

type daemonServer struct {
	name     string
	value    string
	listener net.Listener
	server   *http.Server
	cleanup  func() error
}

type localUnixSocketRequestKey struct{}

type daemonServers struct {
	items []*daemonServer
}

func NewEcho(di do.Injector) (*echo.Echo, error) {
	e := echo.New()
	e.HTTPErrorHandler = proxy.EchoHTTPErrorHandler
	conf := do.MustInvoke[*config.Config](di)

	e.GET("/api/version", func(c echo.Context) error {
		now := time.Now()
		timezone, timezoneOffset := now.Zone()
		build := buildInfoForVersion(conf.Version)
		return c.JSON(http.StatusOK, map[string]any{
			"err": nil,
			"msg": codes.OK.String(),
			"data": map[string]any{
				"version":          build.Version,
				"os":               build.OS,
				"arch":             build.Arch,
				"compiled_drivers": build.CompiledDrivers,
				"timestamp":        float64(now.UnixNano()) / 1e9,
				"timezone":         timezone,
				"timezone_offset":  timezoneOffset,
			},
		})
	})
	e.GET("/api/null", handleNullStatus)
	return e, nil
}

func handleNullStatus(c echo.Context) error {
	ex, err := os.Executable()
	if err != nil {
		slog.Error("Error getting executable path", "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "Internal server error")
	}
	version := ""
	if versionBytes, err := os.ReadFile(filepath.Join(filepath.Dir(ex), "git_version")); err == nil {
		version = strings.TrimSpace(string(versionBytes))
	} else {
		slog.Error("Error reading git_version file", "err", err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"err": nil,
		"msg": codes.OK.String(),
		"data": map[string]any{
			"timestamp":      float64(time.Now().UnixNano()) / 1e9,
			"server_version": version,
		},
	})
}

func setRlimitNoFile() error {
	var rLimit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rLimit); err != nil {
		return err
	}
	rLimit.Cur = rLimit.Max
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rLimit); err != nil {
		return err
	}
	log.Printf("RLIMIT_NOFILE set to %d", rLimit.Max)
	return nil
}

func NewLogger(di do.Injector) (*slog.Logger, error) {
	logger := slog.New(tint.NewHandler(os.Stderr, &tint.Options{NoColor: false, AddSource: true, TimeFormat: "2006-01-02_15:04:05.000"}))
	slog.SetDefault(logger)
	return logger, nil
}

func NewDaemonApp(ctx context.Context, opts DaemonOptions) (*DaemonApp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.LoadDotEnv {
		if err := godotenv.Load(); err != nil {
			// The parser embeds the unparsed remainder of the file in its
			// message, which can include provider credentials.
			log.Printf("dotenv load skipped: %v", sanitizeDotenvError(err))
		}
	}
	if opts.SetRlimit {
		if err := setRlimitNoFile(); err != nil {
			log.Printf("Warning: Failed to set RLIMIT_NOFILE: %v", err)
		}
	}

	di := do.New()
	do.ProvideValue(di, ctx)
	do.Provide(di, NewLogger)
	config.Setup(di)
	// Resolve the configuration before any MustInvoke: a rejected setting (for
	// example an invalid EGRESS_GLOBAL_POLICY_FILE) must surface as a startup
	// error, not as the panic MustInvoke raises for a provider that failed.
	if _, err := do.Invoke[*config.Config](di); err != nil {
		return nil, fmt.Errorf("load daemon configuration: %w", err)
	}
	do.Provide(di, NewEcho)
	health.Setup(di)
	if err := agentcomposeapp.Register(di); err != nil {
		return nil, err
	}

	app := do.MustInvoke[*echo.Echo](di)
	logger := do.MustInvoke[*slog.Logger](di)
	conf := do.MustInvoke[*config.Config](di)
	telemetryProvider := do.MustInvoke[*telemetry.Provider](di)
	telemetryRecorder, err := telemetryProvider.Recorder()
	if err != nil {
		return nil, err
	}
	installDaemonMiddleware(app, conf, telemetryRecorder)

	var runtimeEcho *echo.Echo
	if conf.RuntimeListenAddr != "" {
		// Workloads authenticate at the facade and forward proxy. Never install
		// the management routes or trust ingress-supplied headers on this router.
		runtimeEcho = echo.New()
		runtimeEcho.HTTPErrorHandler = proxy.EchoHTTPErrorHandler
		runtimeEcho.Use(middleware.RequestLogger(), middleware.Recover(), newDaemonTraceContextMiddleware(telemetryRecorder))
		agentcomposeapp.RegisterRuntimeRoutes(runtimeEcho, di)
	}

	startBackground := opts.StartBackground
	stopBackground := opts.StopBackground
	if startBackground == nil {
		startBackground = agentcomposeapp.StartBackground
		if stopBackground == nil {
			stopBackground = agentcomposeapp.StopBackground
		}
	} else if stopBackground == nil {
		stopBackground = func(context.Context, do.Injector) error { return nil }
	}
	return &DaemonApp{
		DI:              di,
		Echo:            app,
		runtimeEcho:     runtimeEcho,
		Logger:          logger,
		Config:          conf,
		Database:        do.MustInvoke[*storagedb.Database](di),
		Telemetry:       telemetryProvider,
		EgressProxy:     do.MustInvoke[*proxy.EgressProxy](di),
		startBackground: startBackground,
		stopBackground:  stopBackground,
		shutdownTimeout: 10 * time.Second,
	}, nil
}

func installDaemonMiddleware(app *echo.Echo, conf *config.Config, recorder *telemetry.Recorder) {
	app.Use(middleware.RequestLogger())
	app.Use(middleware.Recover())
	app.Use(newDaemonAuthMiddleware(conf))
	app.Use(newDaemonTrustedHeadersMiddleware())
	app.Use(newDaemonTraceContextMiddleware(recorder))
}

func (a *DaemonApp) StartBackground() error {
	a.startOnce.Do(func() {
		a.startErr = a.startBackground(a.DI)
	})
	return a.startErr
}

func (a *DaemonApp) StopBackground(ctx context.Context) error {
	if a == nil || a.stopBackground == nil {
		return nil
	}
	return a.stopBackground(ctx, a.DI)
}

func (a *DaemonApp) Run(ctx context.Context) error {
	servers, err := a.listen()
	if err != nil {
		return err
	}

	if err := a.StartBackground(); err != nil {
		if shutdownErr := a.shutdown(servers); shutdownErr != nil {
			err = errors.Join(err, shutdownErr)
		}
		return err
	}

	serverErrCh := servers.serve(a.Logger)
	var lockLost <-chan error
	if a.Database != nil {
		lockLost = a.Database.LockLost()
	}
	select {
	case err := <-lockLost:
		a.Logger.Error("PostgreSQL instance lock lost; shutting down", "error", err)
		if shutdownErr := a.shutdown(servers); shutdownErr != nil {
			return errors.Join(err, shutdownErr)
		}
		return err
	case err := <-serverErrCh:
		if err != nil {
			a.Logger.Error("agent-compose server failed", "error", err)
			if shutdownErr := a.shutdown(servers); shutdownErr != nil {
				err = errors.Join(err, shutdownErr)
			}
			return err
		}
	case <-ctx.Done():
		a.Logger.Info("shutdown requested", "error", ctx.Err())
	}

	if err := a.shutdown(servers); err != nil {
		a.Logger.Error("failed to shutdown agent-compose server", "error", err)
		return err
	}
	return nil
}

func (a *DaemonApp) shutdown(servers *daemonServers) error {
	var joined error
	serverCtx, cancelServers := context.WithTimeout(context.Background(), a.effectiveShutdownTimeout())
	if err := servers.shutdown(serverCtx); err != nil {
		joined = errors.Join(joined, err)
	}
	cancelServers()

	backgroundCtx, cancelBackground := context.WithTimeout(context.Background(), a.effectiveShutdownTimeout())
	if err := a.StopBackground(backgroundCtx); err != nil {
		joined = errors.Join(joined, fmt.Errorf("stop background managers: %w", err))
	}
	cancelBackground()

	// Close the sandbox-host transport so the gRPC connection has a shutdown
	// owner instead of leaking until process exit. Use Invoke (not MustInvoke)
	// and skip when the provider is not registered: lifecycle tests construct a
	// DaemonApp without the full runtime wiring, and shutdown is best-effort.
	if provider, err := do.Invoke[adapters.RuntimeProvider](a.DI); err == nil {
		if closer, ok := any(provider).(interface{ Close() error }); ok {
			if err := closer.Close(); err != nil {
				joined = errors.Join(joined, fmt.Errorf("close runtime provider: %w", err))
			}
		}
	}

	// Flush buffered spans last so spans produced while stopping background
	// managers are still exported.
	telemetryCtx, cancelTelemetry := context.WithTimeout(context.Background(), a.effectiveShutdownTimeout())
	if a.Telemetry != nil {
		if err := a.Telemetry.Shutdown(telemetryCtx); err != nil {
			joined = errors.Join(joined, fmt.Errorf("shutdown telemetry: %w", err))
		}
	}
	cancelTelemetry()
	return joined
}

func (a *DaemonApp) effectiveShutdownTimeout() time.Duration {
	if a != nil && a.shutdownTimeout > 0 {
		return a.shutdownTimeout
	}
	return 10 * time.Second
}

func (a *DaemonApp) listen() (*daemonServers, error) {
	servers := &daemonServers{}

	unixListener, err := listenUnixSocket(a.Config.AgentComposeSocket)
	if err != nil {
		return nil, err
	}
	servers.add("AGENT_COMPOSE_SOCKET", a.Config.AgentComposeSocket, unixListener, a.Echo, func() error {
		return os.Remove(a.Config.AgentComposeSocket)
	})

	forward := a.EgressProxy
	for _, tcp := range []struct {
		name, address string
		handler       http.Handler
		workloads     bool
		enableH2C     bool
	}{
		{"HTTP_LISTEN", a.Config.HttpListen, a.Echo, a.Config.RuntimeListenAddr == "", true},
		{config.RuntimeListenAddrEnvName, a.Config.RuntimeListenAddr, a.runtimeEcho, true, false},
	} {
		if tcp.address == "" {
			continue
		}
		if tcp.handler == nil {
			shutdownErr := servers.shutdown(context.Background())
			return nil, errors.Join(fmt.Errorf("listen %s %q: handler is nil", tcp.name, tcp.address), shutdownErr)
		}
		listener, err := net.Listen("tcp", tcp.address)
		if err != nil {
			shutdownErr := servers.shutdown(context.Background())
			return nil, errors.Join(fmt.Errorf("listen %s %q: %w", tcp.name, tcp.address, err), shutdownErr)
		}
		if !isLoopbackListenAddress(tcp.address) {
			if tcp.enableH2C {
				a.Logger.Warn("HTTP_LISTEN exposes unencrypted h2c traffic; use a TLS-terminating reverse proxy before exposing this listener", "address", tcp.address)
			} else {
				a.Logger.Warn(tcp.name+" serves unencrypted workload HTTP and forward-proxy traffic; restrict access to the sandbox network", "address", tcp.address)
			}
		}
		// Only the workload listener accepts forward-proxy traffic. The proxy
		// authenticates its own clients before making an egress decision.
		if forward != nil {
			if tcp.workloads {
				tcp.handler = proxy.EgressDispatchHandler(tcp.handler, forward)
			} else {
				// Management binds first. Use the assigned port even for HTTP_LISTEN=:0.
				forward = forward.WithManagementPort(listener.Addr().(*net.TCPAddr).Port)
			}
		}
		if tcp.enableH2C {
			servers.add(tcp.name, tcp.address, listener, tcp.handler, nil)
		} else {
			servers.addHTTP(tcp.name, tcp.address, listener, tcp.handler, nil)
		}
	}

	return servers, nil
}

func isLoopbackListenAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *daemonServers) add(name, value string, listener net.Listener, handler http.Handler, cleanup func() error) {
	s.addHTTP(name, value, listener, h2c.NewHandler(handler, &http2.Server{}), cleanup) //nolint:staticcheck // h2c is required for unencrypted HTTP/2 compatibility with Connect bidi streams.
}

func (s *daemonServers) addHTTP(name, value string, listener net.Listener, handler http.Handler, cleanup func() error) {
	server := &http.Server{Handler: handler}
	if listener.Addr().Network() == "unix" {
		server.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
			if isTrustedUnixSocketConn(conn) {
				return context.WithValue(ctx, localUnixSocketRequestKey{}, true)
			}
			return ctx
		}
	}
	s.items = append(s.items, &daemonServer{
		name:     name,
		value:    value,
		listener: listener,
		server:   server,
		cleanup:  cleanup,
	})
}

// isTrustedUnixSocketConn anchors the auth bypass on the peer's identity
// (SO_PEERCRED / LOCAL_PEERCRED) rather than on socket file permissions alone:
// only the daemon's own user and root get CLI access without credentials.
// Unknown peers (lookup failure, unsupported platform) fall back to normal
// authentication.
func isTrustedUnixSocketConn(conn net.Conn) bool {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	uid, err := unixSocketPeerUID(unixConn)
	if err != nil {
		return false
	}
	return uid == os.Getuid() || uid == 0
}

func (s *daemonServers) serve(logger *slog.Logger) <-chan error {
	errCh := make(chan error, len(s.items))
	for _, item := range s.items {
		go func(item *daemonServer) {
			logger.Info("agent-compose listener started", "config", item.name, "addr", item.listener.Addr().String())
			err := item.server.Serve(item.listener)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("serve %s %q: %w", item.name, item.value, err)
				return
			}
			errCh <- nil
		}(item)
	}
	return errCh
}

func (s *daemonServers) shutdown(ctx context.Context) error {
	var joined error
	for _, item := range s.items {
		if err := item.server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			joined = errors.Join(joined, fmt.Errorf("shutdown %s %q: %w", item.name, item.value, err))
		}
		if err := item.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			joined = errors.Join(joined, fmt.Errorf("close %s %q: %w", item.name, item.value, err))
		}
		if item.cleanup != nil {
			if err := item.cleanup(); err != nil && !errors.Is(err, os.ErrNotExist) {
				joined = errors.Join(joined, fmt.Errorf("cleanup %s %q: %w", item.name, item.value, err))
			}
		}
	}
	return joined
}

func listenUnixSocket(path string) (net.Listener, error) {
	if path == "" {
		return nil, fmt.Errorf("AGENT_COMPOSE_SOCKET is empty")
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: create parent %q: %w", path, parent, err)
	}

	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: path exists and is not a Unix socket", path)
		}
		if err := removeStaleUnixSocket(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: stat socket path: %w", path, err)
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen AGENT_COMPOSE_SOCKET %q: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		closeErr := listener.Close()
		removeErr := os.Remove(path)
		return nil, errors.Join(fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: chmod socket: %w", path, err), closeErr, removeErr)
	}
	return listener, nil
}

func removeStaleUnixSocket(path string) error {
	conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
	if err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			return fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: close active socket probe: %w", path, closeErr)
		}
		return fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: socket already in use", path)
	}
	if os.IsPermission(err) {
		return fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: probe socket: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("prepare AGENT_COMPOSE_SOCKET %q: remove stale socket: %w", path, err)
	}
	return nil
}

func runDaemon(ctx context.Context) error {
	app, err := NewDaemonApp(ctx, DaemonOptions{LoadDotEnv: true, SetRlimit: true})
	if err != nil {
		return err
	}
	return app.Run(ctx)
}

func fetchDaemonVersion(ctx context.Context, clientConfig cliClientConfig) ([]byte, error) {
	return fetchDaemonVersionWithTimeout(ctx, clientConfig, daemonStatusTimeout)
}

func fetchDaemonVersionWithTimeout(ctx context.Context, clientConfig cliClientConfig, timeout time.Duration) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := newDaemonHTTPClient(clientConfig)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, clientConfig.BaseURL+"/api/version", nil)
	if err != nil {
		return nil, fmt.Errorf("create daemon request for %s %q: %w", clientConfig.Source, clientConfig.SourceValue, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil && errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			return nil, commandExitError{
				Code: exitCodeUnavailable,
				Err:  fmt.Errorf("daemon status request via %s %q timed out after %s: %w", clientConfig.Source, clientConfig.SourceValue, timeout, err),
			}
		}
		return nil, commandExitError{Code: exitCodeUnavailable, Err: fmt.Errorf("connect daemon via %s %q: %w", clientConfig.Source, clientConfig.SourceValue, err)}
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read daemon response from %s %q: %w", clientConfig.Source, clientConfig.SourceValue, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, daemonHTTPStatusError{
			Source:      clientConfig.Source,
			SourceValue: clientConfig.SourceValue,
			StatusCode:  resp.StatusCode,
			Body:        strings.TrimSpace(string(body)),
		}
	}
	return body, nil
}

type daemonStatusResponse struct {
	Err  json.RawMessage `json:"err"`
	Msg  string          `json:"msg"`
	Data struct {
		Timestamp       float64  `json:"timestamp"`
		Timezone        string   `json:"timezone"`
		TimezoneOffset  *int     `json:"timezone_offset"`
		Version         string   `json:"version"`
		OS              string   `json:"os"`
		Arch            string   `json:"arch"`
		CompiledDrivers []string `json:"compiled_drivers"`
	} `json:"data"`
}

func writeDaemonStatusText(out io.Writer, body []byte) error {
	var response daemonStatusResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decode daemon status response: %w", err)
	}

	status := strings.TrimSpace(response.Msg)
	if status == "" {
		status = "unknown"
	}
	if len(response.Err) > 0 && string(response.Err) != "null" {
		status = "error"
	}
	uptime := "-"
	if response.Data.Timestamp > 0 {
		uptime = formatDaemonStatusTime(response.Data.Timestamp, response.Data.Timezone, response.Data.TimezoneOffset)
	}
	version := strings.TrimSpace(response.Data.Version)
	if version == "" {
		version = "-"
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "STATUS\tUPTIME\tVERSION"); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\n", status, uptime, version); err != nil {
		return err
	}
	return tw.Flush()
}

func formatDaemonStatusTime(timestamp float64, timezone string, timezoneOffset *int) string {
	location := time.UTC
	if timezoneOffset != nil {
		name := strings.TrimSpace(timezone)
		if name == "" {
			name = "UTC"
		}
		location = time.FixedZone(name, *timezoneOffset)
	}
	return time.Unix(0, int64(timestamp*float64(time.Second))).In(location).Format("2006-01-02 15:04:05 MST -0700")
}

func newDaemonHTTPClient(clientConfig cliClientConfig) *http.Client {
	roundTripper := http.RoundTripper(newDaemonBaseRoundTripper(clientConfig))
	if !clientConfig.UseUnixSocket && clientConfig.AuthToken != "" {
		roundTripper = bearerAuthRoundTripper{token: clientConfig.AuthToken, next: roundTripper}
	}
	return &http.Client{
		Transport: roundTripper,
		Timeout:   clientConfig.Timeout,
	}
}

func newDaemonBaseRoundTripper(clientConfig cliClientConfig) http.RoundTripper {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if clientConfig.UseUnixSocket {
		socketPath := clientConfig.SocketPath
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialer := net.Dialer{Timeout: daemonDialTimeout, KeepAlive: 30 * time.Second}
			return dialer.DialContext(ctx, "unix", socketPath)
		}
	}
	if !clientConfig.UseUnixSocket && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(clientConfig.BaseURL)), "http://") {
		return transport
	}
	h2cTransport := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			if clientConfig.UseUnixSocket {
				network = "unix"
				addr = clientConfig.SocketPath
			}
			dialer := net.Dialer{Timeout: daemonDialTimeout, KeepAlive: 30 * time.Second}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	return daemonAttachRoundTripper{
		defaultTransport: transport,
		attachTransport:  h2cTransport,
	}
}

type daemonAttachRoundTripper struct {
	defaultTransport http.RoundTripper
	attachTransport  http.RoundTripper
}

func (t daemonAttachRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if isAttachRPCPath(req.URL.Path) {
		return t.attachTransport.RoundTrip(req)
	}
	return t.defaultTransport.RoundTrip(req)
}
