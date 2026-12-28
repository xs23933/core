package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/xs23933/core/v3/certificate"
	"github.com/xs23933/core/v3/etcd"
	"github.com/xs23933/core/v3/middleware/view"
	"github.com/xs23933/core/v3/reuseport"
	"github.com/xs23933/core/v3/utils"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/http2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
)

type CertMagicConfig struct {
	APIToken string
	Email    string
	Domains  []string
	CacheDir string
}

var prepareCoreTLSForServe = func(app *Core) error {
	return app.prepareTLSForServe()
}

var syncCoreAutomaticHTTPRoutesForServe = func(app *Core, ctx context.Context) error {
	return app.syncAutomaticHTTPRoutes(ctx)
}

type Core struct {
	resources     *applicationResources
	dependencyErr error
	*http.Server
	h3                *http3.Server
	mutex             sync.Mutex
	shutdownOnce      sync.Once
	shutdownStarted   bool
	shutdownDone      chan struct{}
	shutdownContext   context.Context
	shutdownErr       error
	grpcForceStopOnce sync.Once
	moduleWG          sync.WaitGroup
	startupWG         sync.WaitGroup
	startupOnce       sync.Once
	startupErr        error

	trees         []*RouteNode
	routeLocks    []sync.RWMutex
	caseSensitive bool

	Conf           Options
	trustedProxies []*net.IPNet
	assets         Options
	Debug          bool
	addr           string
	RequestMethods []string

	pool               *utils.Pool[*BaseCtx]
	ErrorHandler       ErrorHandler
	eg                 *errgroup.Group
	Ctx                context.Context
	stop               context.CancelFunc
	defaultRestful     RestfulDefine
	modName            string
	loadedModules      []Module
	MaxMultipartMemory int64
	enablePrefork      bool
	networkProto       string
	Views              view.IEngine
	TextEngine         view.ITextEngine
	// 动态证书管理独立于旧的静态 ACME 配置。
	dynamicCertificateManager *certificate.Manager
	dynamicCertificateHTTP    *http.Server
	// acme
	certManager *autocert.Manager

	// certmagic
	certMagicConfig  CertMagicConfig
	certMagicEnabled bool

	// 添加 gRPC 支持
	grpcServer  *grpc.Server
	grpcConfig  *GRPCServerConfig
	grpcAddr    string
	grpcEnabled bool
	// gRPC 客户端安全配置按逻辑服务名隔离，首次建立连接后不得替换。
	grpcClientConfigs     map[string]GRPCClientConfig
	grpcClientInitialized map[string]struct{}
	workload              *workloadRuntime

	// etcd 相关
	etcdRegistryMu            sync.Mutex
	etcdRegistry              *etcd.Registry
	EtcdDiscovery             *etcd.Discovery
	etcdRegistryServiceName   string
	etcdRegistryNamespace     string
	etcdRegistryCleanup       func()
	etcdDiscoveryCleanup      func()
	automaticHTTPRoutesMu     sync.RWMutex
	automaticHTTPRoutes       []automaticHTTPRoute
	automaticHTTPRouteIndexes map[string]int
	shutdownHooks             []func()
	servingReady              bool
	grpcReflectionRegistered  bool
}

// core implements Router.
func (app *Core) core() *Core {
	return app
}

func New(options ...Options) *Core {
	app := &Core{
		resources:      &applicationResources{},
		Server:         &http.Server{},
		addr:           ":8080",
		Debug:          true,
		defaultRestful: defaultRestful,
		modName:        "mod",
		enablePrefork:  false,
		networkProto:   "tcp4",
		Conf: Options{
			"debug": true,
		},
		MaxMultipartMemory:        defaultMultipartMemory,
		automaticHTTPRoutes:       make([]automaticHTTPRoute, 0),
		automaticHTTPRouteIndexes: make(map[string]int),
	}

	var out io.Writer = os.Stdout
	colorful := app.Debug
	if len(options) > 0 {
		app.Conf = options[0]
		app.Debug = app.Conf.GetBool("debug", false)
		app.addr = app.Conf.ToString("listen", ":8000")
		restful := app.Conf.GetMap("restful")
		status := restful.GetString("status")
		if status != "" {
			app.defaultRestful.Status = status
			app.defaultRestful.Data = restful.GetString("data")
			app.defaultRestful.Message = restful.GetString("message")
			app.defaultRestful.Code = restful.GetInt("code", 0)
		}
		if !strings.Contains(app.addr, ":") {
			app.addr = fmt.Sprintf(":%s", app.addr)
		}
		app.assets = app.Conf.GetMap("static")

		app.modName = app.Conf.GetString("mod_prefix", "mod")

		if log := app.Conf.GetString("log", ""); log != "" {
			rotateOpts := LogRotateOptionsFromConfig(app.Conf)
			rotatingOut, rotateErr := NewRotatingLogWriter(log, rotateOpts...)
			if rotateErr != nil {
				panic(rotateErr)
			}
			if rotateErr = rotatingOut.RedirectStdout(); rotateErr != nil {
				panic(rotateErr)
			}
			out = rotatingOut
			colorful = false
			if closer, ok := out.(io.Closer); ok {
				app.OnShutdown(func() { _ = closer.Close() })
			}
		} else if app.Debug {
			out = os.Stdout
		}
		if app.Conf.GetBool("colorful") {
			colorful = true
		}
		if app.Conf.GetBool("prefork", false) {
			app.enablePrefork = true
		}

		app.networkProto = app.Conf.GetString("network", "tcp4")

		acme := Options{}
		if err := app.Conf.GetAs("acme", &acme); err == nil {
			domains := acme.GetStrings("domains", []string{})
			email := acme.GetString("email", "")
			if len(domains) > 0 {
				app.certManager = &autocert.Manager{
					Prompt:     autocert.AcceptTOS,
					Email:      email,
					HostPolicy: autocert.HostWhitelist(domains...),
					Cache:      autocert.DirCache(acme.GetString("cache", "./certs")),
				}
				app.addr = ":https"
			}
		}

		// certMagic
		certMagic := Options{}
		if err := app.Conf.GetAs("certmagic", &certMagic); err == nil {
			token := certMagic.GetString("api_token", "")
			domains := certMagic.GetStrings("domains", []string{})
			email := certMagic.GetString("email", "")
			if token != "" && len(domains) > 0 {
				app.certMagicConfig = CertMagicConfig{
					APIToken: token,
					Email:    email,
					Domains:  domains,
					CacheDir: certMagic.GetString("cache", "./certs"),
				}
				app.certMagicEnabled = true
				// app.addr = ":https"
			} else if email != "" { // 使用 onDemand
				app.certMagicConfig = CertMagicConfig{
					Email:    email,
					Domains:  domains,
					CacheDir: certMagic.GetString("cache", "./certs"),
				}
				app.certMagicEnabled = false
				// app.addr = ":https"
			}
		}

		app.MaxMultipartMemory = app.Conf.GetInt64("max_multipart_memory", defaultMultipartMemory)
	}
	confMu.Lock()
	Conf = app.Conf
	confMu.Unlock()
	app.caseSensitive = app.Conf.GetBool("case-sensitive", true)

	var proxyErr error
	app.trustedProxies, proxyErr = parseCIDRs(app.Conf["trusted_proxies"])
	if proxyErr != nil {
		panic(proxyErr)
	}

	app.RequestMethods = app.Conf.GetStrings("methods", Methods[:len(Methods)-1])

	// 路由树下标使用 methodPos 的固定 HTTP 方法序号，不能按配置 methods 的长度裁剪。
	// methods 只控制自动路由扫描哪些方法；路由树本身必须保持固定下标，否则
	// methods: [POST] 会让 POST 的固定下标 1 越界，表现为注册日志存在但请求 404。
	app.trees = make([]*RouteNode, len(Methods)-1)
	app.routeLocks = make([]sync.RWMutex, len(app.trees))
	for i := range app.trees {
		app.trees[i] = &RouteNode{nType: root}
	}
	app.registerHealthRoute()

	app.ErrorHandler = DefaultErrorHandler

	ctx, cancel := context.WithCancel(context.Background())
	app.eg, app.Ctx = errgroup.WithContext(ctx)
	app.stop = cancel

	app.pool = utils.NewPool(func() *BaseCtx {
		return &BaseCtx{
			wm: resp{},
		}
	})

	c := make(chan os.Signal, 1)
	const SIGUSR2 = syscall.Signal(0x1f)
	// SIGINT  中断信号通常 Ctrl+c
	// SIGTERM 终止信号, 系统使用它来请求进程正常终止
	// SIGHUP  终端控制关闭时发生
	// SIGQUIT 终止信号, 无法被捕获
	// signal.Notify(c, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	signal.Notify(c, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM,
		syscall.SIGQUIT, SIGUSR2)
	go func() {
		defer signal.Stop(c)
		select {
		case s := <-c:
			Info("Received signal: %v, shutting down...", s)
			app.shutdown()
		case <-ctx.Done():
		}
	}()

	configureLogger(LoggerConfig{ForceColor: colorful, Debug: app.Debug, Output: out})
	app.Use(Recovery())

	app.dependencyErr = app.initializeResources(colorful)
	if app.dependencyErr != nil {
		// New's signature stays compatible. Serve/Run returns this sanitized error.
		if err := app.resources.close(); err != nil {
			Warn("dependency cleanup failed: %v", err)
		}
	}

	if !IsChild() {
		Log(CoreHeader, VERSION)
	}

	for k, v := range app.assets {
		prefix := fmt.Sprintf("/%s", k)
		path, ok := v.(string)
		if !ok {
			Erro("asset %s value is not a string, skipping", k)
			continue
		}
		app.Static(prefix, path)
	}

	// 初始化 gRPC 配置
	app.grpcEnabled = app.Conf.GetBool("grpc.enabled", false)
	app.grpcAddr = app.Conf.GetString("grpc.addr")

	return app
}

func (app *Core) Listen(port ...any) error {
	if len(port) > 0 {
		switch v := port[0].(type) {
		case int, uint, int16, int32:
			app.addr = fmt.Sprintf(":%d", v)
		case string:
			app.addr = v
		}
	}
	app.Handler = app

	if app.enablePrefork {
		return app.prefork()
	}

	ln, err := reuseport.Listen(app.networkProto, app.addr)
	if err != nil {
		return err
	}

	if tcpLn, ok := ln.(*net.TCPListener); ok {
		ln = tcpKeepAliveListener{TCPListener: tcpLn}
	}
	return app.Serve(ln)
}

// Run 启动应用程序并监听指定端口
// 参数 port 是可选的端口号，可以是一个或多个值
// 返回可能发生的错误
func (app *Core) Run(port ...any) error {
	return app.Listen(port...)
}

func (app *Core) Serve(ln net.Listener) error {

	port := strings.TrimPrefix(ln.Addr().String(), "[::]")
	port = strings.TrimPrefix(port, "0.0.0.0:")
	if !strings.Contains(ln.Addr().String(), "127.0.0.1") {
		D("Listen: http://127.0.0.1:%s\n", port)

		localIP, err := LocalIP()
		if err == nil {
			D("Listen: http://%s:%s\n", localIP.String(), port)
		}
	} else {
		D("Listen: http://%s\n", port)
	}
	if err := app.prepareServe(ln); err != nil {
		return err
	}
	defer app.shutdown()

	magic := app.certMagicEnabled || app.certMagicConfig.Email != ""
	if app.TLSConfig != nil && (app.dynamicCertificateManager != nil || magic || app.certManager != nil || len(app.TLSConfig.Certificates) > 0 || app.TLSConfig.GetCertificate != nil || app.TLSConfig.GetConfigForClient != nil) {
		if app.Conf.GetBool("http3.enabled", magic) {
			if err := app.startHTTP3(ln); err != nil {
				_ = ln.Close()
				return err
			}
		}
		if app.certManager != nil && !magic {
			Info("ACME Enabled, serving HTTPS on :443")
			go func() {
				mux := http.NewServeMux()
				mux.Handle("/.well-known/acme-challenge/", app.certManager.HTTPHandler(nil))
				mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
					target := "https://" + r.Host + r.URL.String()
					http.Redirect(w, r, target, http.StatusMovedPermanently)
				})
				httpSrv := &http.Server{Handler: mux}
				if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					Erro("HTTP server error: %v", err)
				}
			}()
		}

		if err := app.Server.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			Erro("HTTPS server error: %v", err)
			return err
		}
		return nil
	}
	Info("Serving HTTP on %s", ln.Addr().String())
	if err := app.Server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

// startHTTP3 仅在已配置 HTTPS 后调用，使用实际绑定地址，UDP 不可用时保留 TCP。
func (app *Core) startHTTP3(ln net.Listener) error {
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return nil
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: addr.IP, Port: addr.Port, Zone: addr.Zone})
	if err != nil {
		Warn("HTTP/3 unavailable on %s, continuing with HTTPS: %v", addr, err)
		return nil
	}
	handler := app.Handler
	if handler == nil {
		handler = app
	}
	server := &http3.Server{Addr: addr.String(), Handler: handler, TLSConfig: app.TLSConfig.Clone(), QUICConfig: &quic.Config{}}
	if err := app.goBackground(func() error {
		if err := app.serveHTTP3(udp, server); err != nil {
			Warn("HTTP/3 stopped on %s: %v", addr, err)
		}
		return nil
	}); err != nil {
		udp.Close()
		return err
	}
	app.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && w.Header().Get(HeaderAltSvc) == "" {
			_ = server.SetQUICHeaders(w.Header())
		}
		handler.ServeHTTP(w, r)
	})
	return nil
}

// 后台任务拥有 UDP 套接字，即使关闭先于发布也负责回收。
func (app *Core) serveHTTP3(conn net.PacketConn, server *http3.Server) error {
	defer conn.Close()
	app.mutex.Lock()
	if app.shutdownStarted || app.Ctx.Err() != nil {
		app.mutex.Unlock()
		return nil
	}
	app.h3 = server
	app.mutex.Unlock()
	Info("Starting HTTP/3 (%s) server", server.Addr)
	err := server.Serve(conn)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (app *Core) prefork() error {
	var (
		ln  net.Listener
		err error
	)
	if IsChild() {
		// use 1 cpu core per child process
		runtime.GOMAXPROCS(1)
		if ln, err = reuseport.Listen(app.networkProto, app.addr); err != nil {
			time.Sleep(sleepDuration)
			return fmt.Errorf("prefork: %w", err)
		}
		// kill current child proc when master exited
		go watchMaster()

		return app.Serve(ln)
	}

	type child struct {
		pid int
		err error
	}
	// create variables
	max := runtime.GOMAXPROCS(0)
	childs := make(map[int]*exec.Cmd)
	channel := make(chan child, max)

	// kill child procs when master exists
	defer func() {
		for _, proc := range childs {
			if err := proc.Process.Kill(); err != nil {
				if !errors.Is(err, os.ErrProcessDone) {
					log.Printf("prefork: failed to kill child: %v\n", err)
				}
			}
		}
	}()

	var pids []string
	for range max {
		cmd := exec.Command(os.Args[0], os.Args[1:]...) // nolint:gosec
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		cmd.Env = append(os.Environ(),
			fmt.Sprintf("%s=%s", envPreforkChildKey, envPreforkChildVal))
		if err = cmd.Start(); err != nil {
			return fmt.Errorf("failed to start a child prefork process, error: %w", err)
		}

		// store child process
		pid := cmd.Process.Pid
		childs[pid] = cmd
		pids = append(pids, strconv.Itoa(pid))

		go func() {
			channel <- child{pid, cmd.Wait()}
		}()
	}

	Info("start childs %s", strings.Join(pids, ","))

	return (<-channel).err
}

func (app *Core) prepareServe(ln net.Listener) error {
	app.startupOnce.Do(func() {
		app.startupErr = app.prepareServeOnce()
	})
	if app.startupErr != nil {
		return app.unwindStartup(ln, app.startupErr)
	}
	return nil
}

func (app *Core) prepareServeOnce() error {
	app.mutex.Lock()
	if app.shutdownStarted {
		app.mutex.Unlock()
		return context.Canceled
	}
	app.startupWG.Add(1)
	app.mutex.Unlock()
	defer app.startupWG.Done()
	if app.dependencyErr != nil {
		return app.dependencyErr
	}
	if err := app.Ctx.Err(); err != nil {
		return err
	}
	if app.Conf.GetBool("workload.enabled", false) {
		if _, err := app.workloadIdentity(); err != nil {
			return err
		}
	}
	if err := app.loadMods(); err != nil {
		return err
	}
	if err := app.startupContextErr(); err != nil {
		return err
	}
	if err := app.startGRPCServer(); err != nil {
		return err
	}
	if err := app.startupContextErr(); err != nil {
		return err
	}
	if err := prepareCoreTLSForServe(app); err != nil {
		return err
	}
	if err := app.startupContextErr(); err != nil {
		return err
	}
	if err := syncCoreAutomaticHTTPRoutesForServe(app, app.Ctx); err != nil {
		return err
	}
	if err := app.startupContextErr(); err != nil {
		return err
	}
	if err := markCoreEtcdRegistryReadyForServe(app, app.Ctx); err != nil {
		return err
	}
	app.mutex.Lock()
	if app.shutdownStarted || app.Ctx.Err() != nil {
		app.mutex.Unlock()
		return context.Canceled
	}
	app.servingReady = true
	app.mutex.Unlock()
	return nil
}

// Shutdown and readiness publication share the same admission lock.
func (app *Core) startupContextErr() error {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	if err := app.Ctx.Err(); err != nil {
		return err
	}
	if app.shutdownStarted {
		return context.Canceled
	}
	return nil
}

func (app *Core) prepareTLSForServe() error {
	if app.dynamicCertificateManager != nil {
		return app.prepareDynamicCertificateTLS()
	}
	if app.certMagicEnabled || app.certMagicConfig.Email != "" {
		if app.certMagicEnabled {
			if err := app.setupCertMagic(); err != nil {
				return fmt.Errorf("certmagic setup: %w", err)
			}
		} else if err := app.onDemand(app.certMagicConfig.Email, app.certMagicConfig.CacheDir); err != nil {
			return fmt.Errorf("on-demand certificate setup: %w", err)
		}
		app.Server.TLSConfig = app.TLSConfig.Clone()
		return http2.ConfigureServer(app.Server, &http2.Server{})
	}

	if app.certManager != nil {
		app.Server.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: app.certManager.GetCertificate,
			NextProtos:     []string{"h2", "http/1.1", acme.ALPNProto},
		}
		if err := http2.ConfigureServer(app.Server, &http2.Server{}); err != nil {
			return err
		}
		app.GET("/.well-known/acme-challenge/*", app.certManager.HTTPHandler(nil))
		app.GET("/.health", func(c Ctx) {
			c.SendStatus(200, "ok")
		})
	}
	return nil
}

func (app *Core) unwindStartup(ln net.Listener, err error) error {
	if ln != nil {
		_ = ln.Close()
	}
	app.shutdown()
	return err
}

func (app *Core) registerHealthRoute() {
	app.GET("/health", func(c Ctx) error {
		if app.NSQDeliveryPaused() {
			c.Status(StatusServiceUnavailable)
			return c.JSON(Map{"nsq_delivery_paused": true})
		}
		c.Status(StatusNoContent)
		c.Response().DoWriteHeader()
		return nil
	})
}

// HealthProbe 健康探针函数，返回 nil 表示健康，否则返回错误信息。
type HealthProbe func() error

// healthProbes 全局健康探针列表
var healthProbes []HealthProbe

// AddHealthProbe 注册健康探针。用于检查 DB/Redis/等依赖健康状态。
// 在启动时调用 NewModel/NewRedis 后注册对应的 ping 探针。
func AddHealthProbe(probe HealthProbe) {
	healthProbes = append(healthProbes, probe)
}

// CheckHealth 执行所有注册的健康探针，返回失败列表。
func CheckHealth() map[string]string {
	result := make(map[string]string)
	for i, probe := range healthProbes {
		if err := probe(); err != nil {
			result[fmt.Sprintf("probe-%d", i)] = err.Error()
		}
	}
	return result
}

// ShutdownWithTimeout bounds service withdrawal, transport drain, and cleanup.
// Legacy OnShutdown hooks cannot be forcibly canceled; a deadline still closes
// HTTP/gRPC transports and returns while an uncooperative hook finishes later.
func (app *Core) ShutdownWithTimeout(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return app.shutdownWithContext(ctx)
}

var markCoreEtcdRegistryReadyForServe = func(app *Core, ctx context.Context) error {
	app.mutex.Lock()
	registry := app.etcdRegistry
	app.mutex.Unlock()
	if registry == nil {
		return nil
	}
	return registry.SetReady(ctx, true)
}

func (app *Core) Use(fn ...any) Router {
	prefixes, handlers := anyToHandlers(app, fn...)
	if len(handlers) > 0 {
		for _, prefix := range prefixes {
			app.AddHandle([]string{MethodUse}, prefix, nil, nil, handlers...)
		}
	}
	return app
}

// Get registers a route for GET methods that requests a representation
// of the specified resource. Requests using GET should only retrieve data.
//

func (app *Core) GET(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodGet}, path, handler, middleware...)
}
func (app *Core) HEAD(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodHead}, path, handler, middleware...)
}
func (app *Core) POST(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodPost}, path, handler, middleware...)
}
func (app *Core) PUT(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodPut}, path, handler, middleware...)
}
func (app *Core) DELETE(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodDelete}, path, handler, middleware...)
}
func (app *Core) CONNECT(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodConnect}, path, handler, middleware...)
}
func (app *Core) OPTIONS(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodOptions}, path, handler, middleware...)
}
func (app *Core) TRACE(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodTrace}, path, handler, middleware...)
}
func (app *Core) PATCH(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodPatch}, path, handler, middleware...)
}

func (app *Core) ALL(path string, handler any, middleware ...any) Router {
	return app.Add([]string{MethodAll}, path, handler, middleware...)
}

func (app *Core) Static(relativePath, root string, config ...StaticConfig) Router {
	return app.StaticFS(relativePath, Dir(root, false), config...)
}

func (app *Core) StaticFS(relativePath string, fs http.FileSystem, config ...StaticConfig) Router {
	if strings.Contains(relativePath, ":") || strings.Contains(relativePath, "*") {
		panic("URL parameters can not be used when serving a static folder")
	}
	serve := app.staticHandler(relativePath, fs)
	if len(config) > 0 && config[0].Precompressed {
		serve = staticVariants(serve, fs, joinPaths("", relativePath), "", config[0])
	}
	handle := withStaticCache(serve, "", config)
	uri := path.Join(relativePath, "*")
	app.GET(uri, handle)
	app.HEAD(uri, handle)
	return app
}

// StaticFile static file
//
// app.StaticFile("/favicon.ico", "./favicon.ico")
func (app *Core) StaticFile(relativePath, dirname string, config ...StaticConfig) Router {
	serve := HandlerFunc(func(c Ctx) error {
		c.File(dirname)
		return nil
	})
	if len(config) > 0 && config[0].Precompressed {
		serve = staticVariants(serve, http.Dir(filepath.Dir(dirname)), "", filepath.Base(dirname), config[0])
	}
	return app.staticFileHandler(relativePath, withStaticCache(serve, dirname, config))
}

// StaticFileFS works just like `StaticFile` but a custom `http.FileSystem` can be used instead..
//
// app.StaticFileFS("favicon.ico", "./resources/favicon.ico", Dir{".", false})
func (app *Core) StaticFileFS(relativePath, dirname string, fs http.FileSystem, config ...StaticConfig) Router {
	serve := HandlerFunc(func(c Ctx) error {
		c.FileFromFS(dirname, fs)
		return nil
	})
	if len(config) > 0 && config[0].Precompressed {
		serve = staticVariants(serve, fs, "", path.Clean("/"+dirname), config[0])
	}
	return app.staticFileHandler(relativePath, withStaticCache(serve, dirname, config))
}

func (app *Core) staticFileHandler(relativePath string, handler HandlerFunc) Router {
	if strings.Contains(relativePath, ":") || strings.Contains(relativePath, "*") {
		panic("URL parameters can not be used when serving a static file")
	}
	serve := func(c Ctx) error {
		if err := handler(c); err != nil {
			return err
		}
		// 静态单文件的 HEAD 和条件请求可能没有正文，仍须提交状态码。
		c.Response().DoWriteHeader()
		return nil
	}
	app.GET(relativePath, serve)
	app.HEAD(relativePath, serve)
	return app
}

func (app *Core) staticHandler(relativePath string, fs http.FileSystem) HandlerFunc {
	absolutePath := joinPaths("", relativePath)
	fileServer := http.StripPrefix(absolutePath, http.FileServer(fs))

	return HandlerFunc(func(c Ctx) error {
		fileServer.ServeHTTP(c.Response(), c.Request())
		// 文件响应结束后提交无正文状态，不依赖可选缓存或压缩中间件。
		c.Response().DoWriteHeader()
		return nil
	})
}
func (app *Core) Add(methods []string, path string, handler any, middleware ...any) Router {
	D("route: %s %s", strings.Join(methods, ","), path)

	return app.AddHandle(methods, path, nil, handler, app.ProcessedHandler(middleware)...)
}

func (app *Core) Group(prefix string, handlers ...HandlerFuncs) Router {
	g := &Group{
		Prefix: prefix,
		Core:   app,
	}
	if len(handlers) > 0 {
		app.AddHandle([]string{MethodUse}, prefix, g, nil, app.ProcessedHandler(handlers)...)
	}
	return g
}

func anyToHandlers(app *Core, fn ...any) (prefixes []string, handlers HandlerFuncs) {
	var (
		prefix string
	)
	handlers = make(HandlerFuncs, 0)

	for _, v := range fn {
		switch arg := v.(type) {
		case string:
			prefix = arg
		case []string:
			prefixes = arg
		case view.ITextEngine:
			app.TextEngine = arg
		case view.IEngine:
			app.Views = arg
		case HandlerFun, HandlerFunc, http.HandlerFunc, http.Handler:
			handlers = append(handlers, app.ProcessedHandler(arg)...)
		case HandlerFuncs:
			handlers = append(handlers, arg...)
		default:
			panic(fmt.Sprintf("use: invalid middleware %v\n", reflect.TypeOf(arg)))
		}
	}

	if len(prefixes) == 0 {
		prefixes = append(prefixes, prefix)
	}
	return prefixes, handlers
}
