package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	// 参数先处理：`zcode-gateway --version` 曾经被当成正常启动，在默认端口上
	// 留下一个跑了几天的幽灵实例。未知参数一律拒绝启动，别让打错的 flag
	// 悄悄变成一个服务。
	switch action, arg := parseCLIArgs(os.Args[1:]); action {
	case cliVersion:
		fmt.Printf("zcode-gateway %s (client %s, claim %s)\n", buildVersion, appVersion, claimAppVersion())
		return
	case cliHelp:
		printUsage(os.Stdout)
		return
	case cliInvalid:
		fmt.Fprintf(os.Stderr, "未知参数 %q\n\n", arg)
		printUsage(os.Stderr)
		os.Exit(2)
	}
	addr := envOr("ZCODE_GATEWAY_ADDR", "127.0.0.1:8787")
	dataDir := envOr("ZCODE_GATEWAY_DATA", "data")
	baseURL := envOr("ZCODE_GATEWAY_BASE_URL", "http://"+addr)
	if strings.HasPrefix(addr, ":") {
		baseURL = "http://127.0.0.1" + addr
	}

	store, err := NewStore(dataDir)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer store.Close()
	defer store.Save()
	upstream, err := NewUpstream()
	if err != nil {
		log.Fatalf("upstream: %v", err)
	}
	server := NewServer(store, upstream, baseURL)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go server.quotaLoop(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/login", server.handleLogin)
	mux.HandleFunc("/api/auth/logout", server.handleLogout)
	mux.HandleFunc("/api/auth/session", server.handleSession)
	mux.HandleFunc("/api/overview", server.requireAdmin(server.handleOverview))
	mux.HandleFunc("/api/accounts", server.requireAdmin(server.handleAccounts))
	mux.HandleFunc("/api/accounts/import", server.requireAdmin(server.handleImport))
	mux.HandleFunc("/api/accounts/import-bulk", server.requireAdmin(server.handleBulkImport))
	mux.HandleFunc("/api/accounts/export", server.requireAdmin(server.handleExportAccounts))
	mux.HandleFunc("/api/accounts/restore", server.requireAdmin(server.handleRestoreAccounts))
	mux.HandleFunc("/api/accounts/oauth/start", server.requireAdmin(server.handleAccounts))
	mux.HandleFunc("/api/accounts/oauth/status", server.requireAdmin(server.handleOAuthStatus))
	mux.HandleFunc("/api/accounts/oauth/callback", server.requireAdmin(server.handleOAuthCallback))
	mux.HandleFunc("/api/accounts/", server.requireAdmin(server.handleAccountByID))
	mux.HandleFunc("/api/logs", server.requireAdmin(server.handleLogs))
	mux.HandleFunc("/api/logs/", server.requireAdmin(server.handleLogs))
	mux.HandleFunc("/api/settings", server.requireAdmin(server.handleSettings))
	mux.HandleFunc("/api/admin/password", server.requireAdmin(server.handleChangePassword))
	mux.HandleFunc("/api/settings/token", server.requireAdmin(server.handleRevealToken))
	mux.HandleFunc("/api/update", server.requireAdmin(server.handleUpdate))
	mux.HandleFunc("/api/claim", server.requireAdmin(server.handleClaim))
	mux.HandleFunc("/api/proxies/settings", server.requireAdmin(server.handleProxySettings))
	mux.HandleFunc("/api/proxies", server.requireAdmin(server.handleProxies))
	mux.HandleFunc("/v1/chat/completions", server.handleChatCompletions)
	mux.HandleFunc("/v1/messages", server.handleMessages)
	mux.HandleFunc("/v1/messages/count_tokens", server.handleCountTokens)
	mux.HandleFunc("/v1/responses", server.handleResponses)
	mux.HandleFunc("/v1/models", server.handleModels)
	mux.HandleFunc("/health", server.handleHealth)
	mux.HandleFunc("/metrics", server.handleMetrics)
	mux.Handle("/", server.webHandler())

	handler := cors(logRequests(mux))
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	if proxy := upstream.ProxyURL(); proxy != "" {
		log.Printf("upstream proxy: %s", proxyDisplay(proxy))
	}
	if claimProxy := upstream.ClaimProxyURL(); claimProxy != "" {
		log.Printf("claim/activity proxy: %s", proxyDisplay(claimProxy))
	}
	if provisionProxy := upstream.ProvisionProxyURL(); provisionProxy != "" {
		log.Printf("start-plan provision proxy: %s", proxyDisplay(provisionProxy))
	}
	// 启动就先把活动客户端版本刷出来，别等第一次领取才发现版本过旧。
	// 异步执行，拉不到也不影响启动（回落 claimVersionFloor）。
	ensureClaimVersion()
	log.Printf("zcode-gateway %s listening on %s (data=%s)", appVersion, baseURL, dataDir)
	if server.adminGenerated {
		log.Printf("admin panel password (set ZCODE_ADMIN_PASSWORD to override): %s", server.adminPass)
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PATCH,DELETE,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(data []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(data)
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/api/") {
			start := time.Now()
			recorder := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(recorder, r)
			status := recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			if os.Getenv("ZCODE_GATEWAY_LOG") != "0" {
				log.Printf("%s %s %d %s", r.Method, r.URL.Path, status, time.Since(start).Round(time.Millisecond))
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

// printUsage 只描述启动方式和版本，配置项一律走环境变量（见 README.md）。
func printUsage(w io.Writer) {
	fmt.Fprintf(w, `zcode-gateway %s（模拟 ZCode 客户端 %s）

用法：
  zcode-gateway             启动网关（默认 127.0.0.1:8787，数据目录 ./data）
  zcode-gateway --version   打印版本后退出
  zcode-gateway --help      打印本帮助后退出

配置全部通过环境变量，见 README.md 与 OPERATIONS.md。
`, buildVersion, appVersion)
}

// cliAction 是命令行参数的处理结果。
type cliAction int

const (
	cliRun cliAction = iota
	cliVersion
	cliHelp
	cliInvalid
)

// parseCLIArgs 只看第一个参数：要版本、要帮助，或者拒绝启动。
func parseCLIArgs(args []string) (cliAction, string) {
	if len(args) == 0 {
		return cliRun, ""
	}
	switch args[0] {
	case "-v", "-version", "--version", "version":
		return cliVersion, ""
	case "-h", "-help", "--help", "help":
		return cliHelp, ""
	default:
		return cliInvalid, args[0]
	}
}
