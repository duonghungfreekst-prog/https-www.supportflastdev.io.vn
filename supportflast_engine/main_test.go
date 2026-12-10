package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	cloudpoolApi "supportflast_engine/cloudpool/api"
	cloudpoolGDrive "supportflast_engine/cloudpool/gdrive"
	cloudpoolStorage "supportflast_engine/cloudpool/storage"
	cloudpoolVFS "supportflast_engine/cloudpool/vfs"
	"supportflast_engine/database"
	"supportflast_engine/internal/router"
	"supportflast_engine/registry"
	"supportflast_engine/security"
	"testing"
)

func TestEnvironmentConfiguration_Defaults(t *testing.T) {
	// Kiểm tra defaultPort và defaultHost
	if defaultPort != "8080" {
		t.Errorf("Expected defaultPort to be 8080, got: %s", defaultPort)
	}
	if defaultHost != "0.0.0.0" {
		t.Errorf("Expected defaultHost to be 0.0.0.0, got: %s", defaultHost)
	}
}

func TestDynamicPortAndHostResolution(t *testing.T) {
	// 1. Kiểm tra biến môi trường PORT từ các nền tảng PaaS
	t.Setenv("PORT", "5000")
	if p := registry.GetServicePort(); p != "5000" {
		t.Errorf("Kỳ vọng PORT=5000, nhận: %s", p)
	}

	// 2. Mặc định bind vào 0.0.0.0 để nhận traffic hosting
	t.Setenv("HOST", "")
	if h := registry.GetListenerHost(); h != "0.0.0.0" {
		t.Errorf("Kỳ vọng 0.0.0.0, nhận: %s", h)
	}
}

func TestEnvironmentConfiguration_AIEngineURL(t *testing.T) {
	// 1. Khi chưa set AI_ENGINE_URL
	t.Setenv("AI_ENGINE_URL", "")
	if url := getAIEngineURL(); url != "http://127.0.0.1:8000" {
		t.Errorf("Expected fallback AI engine URL, got: %s", url)
	}

	// 2. Khi set AI_ENGINE_URL
	t.Setenv("AI_ENGINE_URL", "http://supportflast_ai:8000/")
	if url := getAIEngineURL(); url != "http://supportflast_ai:8000" {
		t.Errorf("Expected trimmed AI engine URL, got: %s", url)
	}
}

func TestEnvironmentConfiguration_DataDirResolution(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("DATA_DIR", tempDir)

	if got := os.Getenv("DATA_DIR"); got != tempDir {
		t.Errorf("Expected DATA_DIR to be '%s', got '%s'", tempDir, got)
	}
}

func TestEnvironmentConfiguration_AllowedOrigins(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://supportflast-frontend.vercel.app, https://my-frontend.pages.dev")
	security.LoadAllowedOriginsFromEnv()

	if !security.IsOriginAllowed("https://supportflast-frontend.vercel.app") {
		t.Errorf("Expected https://supportflast-frontend.vercel.app to be allowed via ALLOWED_ORIGINS")
	}
	if !security.IsOriginAllowed("https://my-frontend.pages.dev") {
		t.Errorf("Expected https://my-frontend.pages.dev to be allowed via ALLOWED_ORIGINS")
	}
	if security.IsOriginAllowed("https://untrusted-site.com") {
		t.Errorf("Security check failed: untrusted-site.com should NOT be allowed")
	}
}

func TestCORS_PreflightIntegration(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://custom-deploy.railway.app")
	security.LoadAllowedOriginsFromEnv()

	dummy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	handler := security.SecurityHeadersMiddleware(dummy)

	req := httptest.NewRequest("OPTIONS", "/api/apps", nil)
	req.Header.Set("Origin", "https://custom-deploy.railway.app")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected 200 OK for OPTIONS preflight, got: %d", rec.Code)
	}
	if origin := rec.Header().Get("Access-Control-Allow-Origin"); origin != "https://custom-deploy.railway.app" {
		t.Errorf("Expected Access-Control-Allow-Origin to match request origin, got: %s", origin)
	}
	if creds := rec.Header().Get("Access-Control-Allow-Credentials"); creds != "true" {
		t.Errorf("Expected Access-Control-Allow-Credentials: true, got: %s", creds)
	}
}

func TestCloudPoolNativeRoutes(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cloudpool_metadata.db")
	storageDB, err := cloudpoolStorage.NewDB(dbPath)
	if err != nil {
		t.Fatalf("Failed to create test storage DB: %v", err)
	}
	defer storageDB.Close()

	gdManager := cloudpoolGDrive.NewManager(storageDB)
	vfsEngine := cloudpoolVFS.NewVFS(storageDB, gdManager)

	server := cloudpoolApi.InitHandlers(storageDB, gdManager, vfsEngine, tempDir, tempDir)
	if server == nil {
		t.Fatal("Expected server instance, got nil")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/files", cloudpoolApi.FilesHandler)
	mux.HandleFunc("/api/files/", cloudpoolApi.FilesHandler)
	mux.HandleFunc("/api/accounts", cloudpoolApi.AccountsHandler)
	mux.HandleFunc("/api/accounts/", cloudpoolApi.AccountsHandler)
	mux.HandleFunc("/api/stats", cloudpoolApi.StatsHandler)
	mux.HandleFunc("/api/stats/", cloudpoolApi.StatsHandler)
	mux.HandleFunc("/api/shares", cloudpoolApi.SharesHandler)
	mux.HandleFunc("/api/shares/", cloudpoolApi.SharesHandler)
	mux.HandleFunc("/api/sql", cloudpoolApi.SQLStudioHandler)
	mux.HandleFunc("/api/sql/", cloudpoolApi.SQLStudioHandler)
	mux.HandleFunc("/api/settings", cloudpoolApi.SettingsHandler)
	mux.HandleFunc("/api/settings/", cloudpoolApi.SettingsHandler)
	mux.HandleFunc("/api/remote", cloudpoolApi.RemoteHandler)
	mux.HandleFunc("/api/remote/", cloudpoolApi.RemoteHandler)
	mux.HandleFunc("/api/tunnel", cloudpoolApi.TunnelHandler)
	mux.HandleFunc("/api/tunnel/", cloudpoolApi.TunnelHandler)
	mux.HandleFunc("/api/admin/drive", cloudpoolApi.AdminDriveHandler)
	mux.HandleFunc("/api/admin/drive/", cloudpoolApi.AdminDriveHandler)
	mux.HandleFunc("/api/admin/otp", cloudpoolApi.AdminOTPHandler)
	mux.HandleFunc("/api/admin/otp/", cloudpoolApi.AdminOTPHandler)
	mux.HandleFunc("/api/admin/update", cloudpoolApi.UpdateHandler)
	mux.HandleFunc("/api/admin/update/", cloudpoolApi.UpdateHandler)
	mux.HandleFunc("/api/admin/storage", cloudpoolApi.AdminStorageHandler)
	mux.HandleFunc("/api/admin/storage/", cloudpoolApi.AdminStorageHandler)
	mux.HandleFunc("/api/public/share/", cloudpoolApi.PublicShareHandler)
	mux.Handle("/webdav", cloudpoolApi.WebDAVHandler)
	mux.Handle("/webdav/", cloudpoolApi.WebDAVHandler)

	endpoints := []string{
		"/api/files",
		"/api/accounts",
		"/api/stats",
		"/api/shares",
		"/api/sql/tables",
		"/api/settings",
		"/api/remote/info",
		"/api/tunnel/status",
		"/api/admin/drive/files",
		"/api/admin/otp/list",
		"/api/admin/update/info",
	}

	for _, ep := range endpoints {
		req := httptest.NewRequest("GET", ep, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		// Tuyệt đối không được trả về 404 (chưa đăng ký) hoặc 502 (Bad Gateway của Proxy cũ)
		if rec.Code == http.StatusNotFound {
			t.Errorf("Endpoint %s returned 404 Not Found", ep)
		}
		if rec.Code == http.StatusBadGateway {
			t.Errorf("Endpoint %s returned 502 Bad Gateway (Proxy still active!)", ep)
		}
	}
}

func TestAutoHTTPSConfig_DisabledByDefault(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AUTO_HTTPS", "")
	t.Setenv("DOMAIN", "")

	cfg := getAutoHTTPSConfig(tempDir)
	if cfg.Enabled {
		t.Errorf("Expected Auto-HTTPS to be disabled by default, got enabled")
	}
}

func TestAutoHTTPSConfig_EnabledWithoutDomainFallback(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AUTO_HTTPS", "true")
	t.Setenv("DOMAIN", "")
	t.Setenv("DOMAINS", "")

	cfg := getAutoHTTPSConfig(tempDir)
	if cfg.Enabled {
		t.Errorf("Expected Auto-HTTPS to fallback to disabled when no DOMAIN provided, got enabled")
	}
}

func TestAutoHTTPSConfig_EnabledWithDomainAndCustomPorts(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AUTO_HTTPS", "true")
	t.Setenv("DOMAIN", "supportflastdev.io.vn, api.supportflastdev.io.vn")
	t.Setenv("ACME_EMAIL", "admin@supportflastdev.io.vn")
	t.Setenv("HTTP_PORT", "80")
	t.Setenv("HTTPS_PORT", "443")
	t.Setenv("CERT_DIR", "")

	cfg := getAutoHTTPSConfig(tempDir)
	if !cfg.Enabled {
		t.Fatalf("Expected Auto-HTTPS to be enabled, got disabled")
	}
	if len(cfg.Domains) != 2 {
		t.Fatalf("Expected 2 domains, got: %d (%v)", len(cfg.Domains), cfg.Domains)
	}
	if cfg.Domains[0] != "supportflastdev.io.vn" || cfg.Domains[1] != "api.supportflastdev.io.vn" {
		t.Errorf("Domains mismatch: %v", cfg.Domains)
	}
	if cfg.Email != "admin@supportflastdev.io.vn" {
		t.Errorf("Expected email admin@supportflastdev.io.vn, got: %s", cfg.Email)
	}
	if cfg.HTTPPort != "80" || cfg.HTTPSPort != "443" {
		t.Errorf("Ports mismatch: HTTP=%s, HTTPS=%s", cfg.HTTPPort, cfg.HTTPSPort)
	}
	expectedCertDir := filepath.Join(tempDir, "certs")
	if cfg.CertDir != expectedCertDir {
		t.Errorf("Expected certDir '%s', got '%s'", expectedCertDir, cfg.CertDir)
	}
}

func TestSetupAutoCertManager_ValidationAndHostPolicy(t *testing.T) {
	tempDir := t.TempDir()
	certDir := filepath.Join(tempDir, "test_certs")

	cfg := AutoHTTPSConfig{
		Enabled:   true,
		Domains:   []string{"supportflastdev.io.vn", "api.supportflastdev.io.vn"},
		Email:     "secops@supportflastdev.io.vn",
		CertDir:   certDir,
		HTTPPort:  "80",
		HTTPSPort: "443",
	}

	mgr, err := setupAutoCertManager(cfg)
	if err != nil {
		t.Fatalf("setupAutoCertManager failed: %v", err)
	}
	if mgr == nil {
		t.Fatal("Expected autocert.Manager instance, got nil")
	}

	// 1. Kiểm tra HostPolicy: domain trong whitelist phải được chấp nhận
	ctx := context.Background()
	if err := mgr.HostPolicy(ctx, "supportflastdev.io.vn"); err != nil {
		t.Errorf("HostPolicy should allow supportflastdev.io.vn, got error: %v", err)
	}
	if err := mgr.HostPolicy(ctx, "api.supportflastdev.io.vn"); err != nil {
		t.Errorf("HostPolicy should allow api.supportflastdev.io.vn, got error: %v", err)
	}

	// 2. Domain lạ ngoài whitelist phải bị từ chối ngay lập tức để chống giả mạo chứng chỉ
	if err := mgr.HostPolicy(ctx, "attacker.com"); err == nil {
		t.Errorf("HostPolicy should REJECT attacker.com, but got nil error")
	}

	// 3. Kiểm tra TLSConfig được cấu hình GetCertificate tự động
	tlsCfg := mgr.TLSConfig()
	if tlsCfg == nil {
		t.Fatal("Expected TLSConfig to be non-nil")
	}
	if tlsCfg.GetCertificate == nil {
		t.Errorf("Expected TLSConfig.GetCertificate to be set by autocert")
	}
}

func TestSetupAutoCertManager_EmptyDomainsFails(t *testing.T) {
	tempDir := t.TempDir()
	cfg := AutoHTTPSConfig{
		Enabled: true,
		Domains: []string{},
		CertDir: tempDir,
	}

	_, err := setupAutoCertManager(cfg)
	if err == nil {
		t.Errorf("Expected error when domains list is empty, got nil")
	}
}

func TestAutoHTTPS_HTTPRedirectHandler(t *testing.T) {
	tempDir := t.TempDir()
	cfg := AutoHTTPSConfig{
		Enabled:   true,
		Domains:   []string{"supportflastdev.io.vn"},
		CertDir:   filepath.Join(tempDir, "certs"),
		HTTPPort:  "80",
		HTTPSPort: "443",
	}

	mgr, err := setupAutoCertManager(cfg)
	if err != nil {
		t.Fatalf("Failed to setup autocert manager: %v", err)
	}

	redirectServer := createACMERedirectServer("0.0.0.0:80", mgr)
	if redirectServer == nil {
		t.Fatal("Expected redirectServer to be non-nil")
	}

	// Giả lập yêu cầu HTTP thông thường tới domain để kiểm tra chuyển hướng tự động sang HTTPS
	req := httptest.NewRequest("GET", "http://supportflastdev.io.vn/api/health", nil)
	req.Host = "supportflastdev.io.vn"
	rec := httptest.NewRecorder()

	redirectServer.Handler.ServeHTTP(rec, req)

	// autocert.HTTPHandler(nil) chuyển hướng non-ACME sang HTTPS bằng mã 302 hoặc 301
	if rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusFound {
		t.Errorf("Expected redirect 301 or 302, got HTTP %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://supportflastdev.io.vn/api/health") {
		t.Errorf("Expected redirect Location to start with https://supportflastdev.io.vn/api/health, got: %s", loc)
	}
}

func TestCreateServerHelpers(t *testing.T) {
	dummy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

	// Standard Server
	stdServer := createStandardHTTPServer("0.0.0.0:8080", dummy)
	if stdServer.Addr != "0.0.0.0:8080" {
		t.Errorf("Expected stdServer.Addr 0.0.0.0:8080, got %s", stdServer.Addr)
	}

	// Standalone HTTPS Server
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	httpsServer := createStandaloneHTTPSServer("0.0.0.0:443", dummy, tlsCfg)
	if httpsServer.Addr != "0.0.0.0:443" {
		t.Errorf("Expected httpsServer.Addr 0.0.0.0:443, got %s", httpsServer.Addr)
	}
	if httpsServer.TLSConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS MinVersion TLS 1.2, got: %x", httpsServer.TLSConfig.MinVersion)
	}
}

func Test10Subagents_OnDeviceDispatcherAndConcurrencyPool(t *testing.T) {
	// 1. Kiểm tra danh sách fallbackAgents đủ 10 subagents
	if len(fallbackAgents) != 10 {
		t.Fatalf("Kỳ vọng 10 subagents trong Go Engine, nhận được: %d", len(fallbackAgents))
	}

	expectedIDs := []string{
		"agent_triage", "agent_tech", "agent_infra", "agent_security", "agent_billing",
		"agent_mobile", "agent_network", "agent_storage", "agent_analytics", "agent_automation",
	}

	foundMap := make(map[string]bool)
	for _, a := range fallbackAgents {
		foundMap[a.ID] = true
	}
	for _, eid := range expectedIDs {
		if !foundMap[eid] {
			t.Errorf("Thiếu Subagent ID: %s", eid)
		}
	}

	// 2. Kiểm thử trực tiếp hàm On-Device Local AI Dispatcher cho cả 10 Subagents
	for _, eid := range expectedIDs {
		res := dispatchInternalMobileSubagent(ChatPayload{
			Query:   "Kiểm tra hiệu năng máy chủ di động",
			AgentID: eid,
		})

		if res["status"] != "success" {
			t.Errorf("Subagent %s trả về trạng thái thất bại: %v", eid, res["status"])
		}
		if res["agent_id"] != eid {
			t.Errorf("Kỳ vọng agent_id=%s, nhận được=%v", eid, res["agent_id"])
		}
		if execMs, ok := res["execution_time_ms"].(float64); !ok || execMs > 50.0 {
			t.Errorf("Subagent %s thực thi quá chậm (> 50ms): %v", eid, res["execution_time_ms"])
		}
	}

	// 3. Kiểm thử Semaphore Concurrency Worker Pool với đúng 10 Goroutines đồng thời
	doneChan := make(chan bool, 10)
	for i := 0; i < 10; i++ {
		go func(idx int) {
			subagentSemaphore <- struct{}{}
			defer func() { <-subagentSemaphore }()
			res := dispatchInternalMobileSubagent(ChatPayload{
				Query:   "Test concurrent mobile server execution",
				AgentID: expectedIDs[idx],
			})
			if res["status"] == "success" {
				doneChan <- true
			} else {
				doneChan <- false
			}
		}(i)
	}

	for i := 0; i < 10; i++ {
		ok := <-doneChan
		if !ok {
			t.Errorf("Tác vụ subagent đồng thời thứ %d thất bại", i)
		}
	}
}

func TestHandleHealthCheck(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("DATA_DIR", tempDir)

	_ = database.CloseDB()
	defer database.CloseDB()

	db, err := database.InitDB(filepath.Join(tempDir, "health_test.db"))
	if err != nil {
		t.Fatalf("Không thể khởi tạo test DB: %v", err)
	}

	// Trường hợp 1: Database kết nối bình thường, không fallback
	t.Setenv("DB_DRIVER", "sqlite")
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rr := httptest.NewRecorder()
	HandleHealthCheck(rr, req, true)

	if rr.Code != http.StatusOK {
		t.Fatalf("Kỳ vọng HTTP 200, nhận: %d", rr.Code)
	}

	var res map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("Lỗi parse JSON phản hồi: %v", err)
	}

	if res["status"] != "healthy" {
		t.Errorf("Kỳ vọng status là 'healthy', nhận: %v", res["status"])
	}

	dbInfo, ok := res["database"].(map[string]interface{})
	if !ok {
		t.Fatalf("Thiếu cấu trúc database trong phản hồi health: %v", res)
	}

	if dbInfo["status"] != "connected" {
		t.Errorf("Kỳ vọng database.status là 'connected', nhận: %v", dbInfo["status"])
	}

	if dbInfo["driver"] != "sqlite" {
		t.Errorf("Kỳ vọng database.driver là 'sqlite', nhận: %v", dbInfo["driver"])
	}

	if dbInfo["is_fallback"] != false {
		t.Errorf("Kỳ vọng database.is_fallback là false, nhận: %v", dbInfo["is_fallback"])
	}

	if latency, ok := dbInfo["latency_ms"].(float64); !ok || latency < 0 {
		t.Errorf("Kỳ vọng database.latency_ms >= 0, nhận: %v", dbInfo["latency_ms"])
	}

	if allocMb, ok := res["alloc_mb"].(float64); !ok || allocMb <= 0 {
		t.Errorf("Kỳ vọng alloc_mb > 0, nhận: %v", res["alloc_mb"])
	}

	if goroutines, ok := res["goroutines"].(float64); !ok || goroutines <= 0 {
		t.Errorf("Kỳ vọng goroutines > 0, nhận: %v", res["goroutines"])
	}

	// Trường hợp 2: Chế độ Fallback (DB_DRIVER="postgres" nhưng driver thực tế là sqlite)
	t.Setenv("DB_DRIVER", "postgres")
	database.SetDBInstance(db, "sqlite")
	rrFallback := httptest.NewRecorder()
	HandleHealthCheck(rrFallback, req, false)

	var resFallback map[string]interface{}
	if err := json.Unmarshal(rrFallback.Body.Bytes(), &resFallback); err != nil {
		t.Fatalf("Lỗi parse JSON fallback: %v", err)
	}

	if resFallback["status"] != "degraded" {
		t.Errorf("Kỳ vọng status fallback là 'degraded', nhận: %v", resFallback["status"])
	}

	dbFallbackInfo := resFallback["database"].(map[string]interface{})
	if dbFallbackInfo["is_fallback"] != true {
		t.Errorf("Kỳ vọng database.is_fallback là true khi fallback, nhận: %v", dbFallbackInfo["is_fallback"])
	}
	if dbFallbackInfo["driver"] != "sqlite" {
		t.Errorf("Kỳ vọng database.driver là 'sqlite', nhận: %v", dbFallbackInfo["driver"])
	}
	if dbFallbackInfo["status"] != "connected" {
		t.Errorf("Kỳ vọng database.status là 'connected', nhận: %v", dbFallbackInfo["status"])
	}

	// Trường hợp 3: Database disconnected (connection đã bị đóng hoặc ping lỗi)
	_ = database.CloseDB()
	closedDB, openErr := database.OpenPostgresConnection()
	if openErr == nil {
		_ = closedDB.Close() // Đóng kết nối để mô phỏng mất kết nối CSDL
		database.SetDBInstance(closedDB, "postgres")
		rrDisconnected := httptest.NewRecorder()
		HandleHealthCheck(rrDisconnected, req, false)

		var resDisc map[string]interface{}
		if err := json.Unmarshal(rrDisconnected.Body.Bytes(), &resDisc); err != nil {
			t.Fatalf("Lỗi parse JSON disconnected DB: %v", err)
		}

		if resDisc["status"] != "degraded" {
			t.Errorf("Kỳ vọng status khi DB disconnected là 'degraded', nhận: %v", resDisc["status"])
		}

		dbDiscInfo := resDisc["database"].(map[string]interface{})
		if dbDiscInfo["status"] != "disconnected" {
			t.Errorf("Kỳ vọng database.status khi DB disconnected là 'disconnected', nhận: %v", dbDiscInfo["status"])
		}
	}
}

func TestHealthCheck_DegradedStatusCodes(t *testing.T) {
	t.Setenv("DB_DRIVER", "postgres")
	t.Setenv("AIVEN_PG_URI", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("POSTGRES_URI", "")
	t.Setenv("POSTGRESQL_URI", "")
	t.Setenv("PG_URI", "")
	_ = database.CloseDB()
	database.SetDBInstance(nil)

	// 1. /api/health trả về HTTP 200 kèm status=degraded để Render không chặn deploy
	reqHealth := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rrHealth := httptest.NewRecorder()
	HandleHealthCheck(rrHealth, reqHealth, false)
	if rrHealth.Code != http.StatusOK {
		t.Fatalf("/api/health khi DB nil kỳ vọng HTTP 200, nhận: %d", rrHealth.Code)
	}
	var bodyHealth map[string]interface{}
	if err := json.Unmarshal(rrHealth.Body.Bytes(), &bodyHealth); err != nil {
		t.Fatalf("Lỗi parse JSON /api/health: %v", err)
	}
	if bodyHealth["status"] != "degraded" {
		t.Errorf("/api/health kỳ vọng status='degraded', nhận: %v", bodyHealth["status"])
	}

	// 2. /readyz vẫn trả về HTTP 503 khi DB chưa sẵn sàng
	reqReady := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rrReady := httptest.NewRecorder()
	HandleHealthCheck(rrReady, reqReady, false)
	if rrReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz khi DB nil kỳ vọng HTTP 503, nhận: %d", rrReady.Code)
	}
}

func TestAllRoutesRegistrationNoPanic(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("DATA_DIR", tempDir)
	_ = database.CloseDB()
	if _, err := database.InitDB(filepath.Join(tempDir, "routes_test.db")); err != nil {
		t.Fatalf("Init test DB: %v", err)
	}
	defer database.CloseDB()

	// Khởi tạo storageDB
	sdbPath := filepath.Join(tempDir, "cloudpool_meta.db")
	storageDB, err := cloudpoolStorage.NewDB(sdbPath)
	if err != nil {
		t.Fatalf("Init storage DB: %v", err)
	}
	defer storageDB.Close()

	gdManager := cloudpoolGDrive.NewManager(storageDB)
	vfsEngine := cloudpoolVFS.NewVFS(storageDB, gdManager)
	cloudpoolApi.InitHandlers(storageDB, gdManager, vfsEngine, tempDir, tempDir)

	mux := http.NewServeMux()

	// Đảm bảo không bị panic khi đăng ký toàn bộ route
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("PANIC phát hiện khi đăng ký route trên ServeMux: %v", r)
		}
	}()

	// 1. Health check & System
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/api/system/shutdown", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/api/security/cloudflare-status", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/api/security/ssl-status", func(w http.ResponseWriter, r *http.Request) {})

	// 2. Apps & Registry
	mux.HandleFunc("/api/apps/publish", registry.PublishHandler)
	mux.HandleFunc("/api/apps/update", registry.AppUpdateHandler)
	mux.HandleFunc("/api/apps/delete", registry.AppDeleteHandler)
	mux.HandleFunc("/api/apps/audit", registry.AppAuditHandler)
	mux.HandleFunc("/api/apps", registry.ListHandler)
	mux.HandleFunc("/api/apps/download/", registry.DownloadHandler)

	// 2.3 Auth & Users
	mux.HandleFunc("/api/auth/register", registry.RegisterHandler)
	mux.Handle("/api/auth/login", security.LoginRateLimitMiddleware(http.HandlerFunc(registry.LoginHandler)))
	mux.HandleFunc("/api/auth/turnstile-config", registry.TurnstileConfigHandler)
	mux.HandleFunc("/api/auth/me", registry.MeHandler)
	mux.HandleFunc("/api/auth/logout", registry.LogoutHandler)
	mux.HandleFunc("/api/auth/change-password", registry.ChangePasswordHandler)
	mux.HandleFunc("/api/auth/security-pin", registry.SecurityPINHandler)
	mux.HandleFunc("/api/auth/verify-pin", registry.VerifyPINHandler)
	mux.HandleFunc("/api/auth/public-key", registry.PublicKeyHandler)
	mux.HandleFunc("/api/admin/users", registry.AdminUsersListHandler)
	mux.HandleFunc("/api/admin/users/reset-password", registry.AdminResetPasswordHandler)
	mux.HandleFunc("/api/admin/logs", registry.AdminLogsHandler)
	mux.HandleFunc("/api/admin/sessions", registry.AdminSessionsHandler)

	// 2.4 Reviews
	mux.HandleFunc("/api/reviews", registry.ReviewsHandler)
	mux.HandleFunc("/api/reviews/", registry.ReviewDetailHandler)

	// 2.5 Keys
	mux.HandleFunc("/api/keys/generate", registry.KeyGenerateHandler)
	mux.HandleFunc("/api/keys/revoke", registry.KeyRevokeHandler)
	mux.HandleFunc("/api/keys", registry.KeyListHandler)

	// 2.6 System
	mux.HandleFunc("/api/system/status", registry.SystemStatusHandler)
	mux.HandleFunc("/api/system/updates", registry.SystemUpdatesHandler)
	mux.HandleFunc("/api/system/diagnostics", registry.SystemDiagnosticsHandler)
	mux.HandleFunc("/api/admin/system/update", registry.AdminPublishUpdateHandler)
	mux.HandleFunc("/api/admin/system/deploy-ui", registry.AdminDeployUIHandler)
	mux.HandleFunc("/api/admin/system/broadcast", registry.AdminBroadcastHandler)
	mux.HandleFunc("/api/admin/system/maintenance", registry.AdminMaintenanceHandler)
	mux.HandleFunc("/api/admin/system/hot-reload", registry.AdminHotReloadHandler)
	mux.HandleFunc("/api/admin/git/sync", registry.GitSyncHandler)
	mux.HandleFunc("/api/admin/git/status", registry.GitStatusHandler)
	mux.HandleFunc("/api/device/sync", registry.DeviceSyncHandler)

	// Honeypot & SIEM
	security.RegisterHoneypotRoutes(mux)
	mux.HandleFunc("/api/security/honeypot-status", security.HoneypotStatusHandler)
	mux.HandleFunc("/api/admin/siem/alerts", security.SIEMAlertsHandler)
	mux.HandleFunc("/api/admin/siem/stats", security.SIEMStatsHandler)

	// Agents
	mux.HandleFunc("/api/agents", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/api/agents/chat", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/api/request", func(w http.ResponseWriter, r *http.Request) {})

	// Tools & Storage static
	mux.HandleFunc("/tools", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/tools/", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/share", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/share/", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/share.html", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/storage/share", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/storage/share/", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/storage/share.html", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/storage", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/storage/", func(w http.ResponseWriter, r *http.Request) {})

	// CloudPool API
	mux.HandleFunc("/api/files", cloudpoolApi.FilesHandler)
	mux.HandleFunc("/api/files/", cloudpoolApi.FilesHandler)
	mux.HandleFunc("/api/accounts", cloudpoolApi.AccountsHandler)
	mux.HandleFunc("/api/accounts/", cloudpoolApi.AccountsHandler)
	mux.HandleFunc("/api/stats", cloudpoolApi.StatsHandler)
	mux.HandleFunc("/api/stats/", cloudpoolApi.StatsHandler)
	mux.HandleFunc("/api/shares", cloudpoolApi.SharesHandler)
	mux.HandleFunc("/api/shares/", cloudpoolApi.SharesHandler)
	mux.HandleFunc("/api/settings", cloudpoolApi.SettingsHandler)
	mux.HandleFunc("/api/settings/", cloudpoolApi.SettingsHandler)
	mux.HandleFunc("/api/remote", cloudpoolApi.RemoteHandler)
	mux.HandleFunc("/api/remote/", cloudpoolApi.RemoteHandler)
	mux.HandleFunc("/api/tunnel", cloudpoolApi.TunnelHandler)
	mux.HandleFunc("/api/tunnel/", cloudpoolApi.TunnelHandler)
	mux.HandleFunc("/api/admin/drive", cloudpoolApi.AdminDriveHandler)
	mux.HandleFunc("/api/admin/drive/", cloudpoolApi.AdminDriveHandler)
	mux.HandleFunc("/api/admin/otp", cloudpoolApi.AdminOTPHandler)
	mux.HandleFunc("/api/admin/otp/", cloudpoolApi.AdminOTPHandler)
	mux.HandleFunc("/api/admin/update", cloudpoolApi.UpdateHandler)
	mux.HandleFunc("/api/admin/update/", cloudpoolApi.UpdateHandler)
	mux.HandleFunc("/api/admin/storage", cloudpoolApi.AdminStorageHandler)
	mux.HandleFunc("/api/admin/storage/", cloudpoolApi.AdminStorageHandler)
	mux.HandleFunc("/api/public/share/", cloudpoolApi.PublicShareHandler)
	mux.HandleFunc("/api/auth/verify-admin-pass", cloudpoolApi.VerifyAdminPassHandler)
	mux.HandleFunc("/api/admin/users/quota", cloudpoolApi.UpdateUserQuotaHandler)
	mux.HandleFunc("/api/admin/users/delete", cloudpoolApi.DeleteUserHandler)
	mux.Handle("/webdav", cloudpoolApi.WebDAVHandler)
	mux.Handle("/webdav/", cloudpoolApi.WebDAVHandler)

	// Root static
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {})

	// API v1
	router.RegisterAPIv1Routes(mux)
}
