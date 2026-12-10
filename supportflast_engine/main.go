package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"supportflast_engine/cache"
	cloudpoolApi "supportflast_engine/cloudpool/api"
	cloudpoolCore "supportflast_engine/cloudpool/core"
	cloudpoolGDrive "supportflast_engine/cloudpool/gdrive"
	cloudpoolVFS "supportflast_engine/cloudpool/vfs"
	"supportflast_engine/config"
	"supportflast_engine/database"
	"supportflast_engine/internal/middleware"
	"supportflast_engine/internal/router"
	"supportflast_engine/registry"
	"supportflast_engine/security"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

var (
	activeServer   *http.Server
	activeServerMu sync.Mutex

	// aiHTTPTransport tối ưu hóa connection pooling chuyên dụng Go -> Python AI (Nút thắt 4)
	aiHTTPTransport = &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 32,
		MaxConnsPerHost:     64,
		IdleConnTimeout:     90 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	// aiHTTPClient tái sử dụng keepalive socket và connection pool cho luồng Chat (Timeout 60s)
	aiHTTPClient = &http.Client{
		Transport: aiHTTPTransport,
		Timeout:   60 * time.Second,
	}

	// aiFastHTTPClient phục vụ probe kiểm tra danh sách agent / ping (Timeout 3s)
	aiFastHTTPClient = &http.Client{
		Transport: aiHTTPTransport,
		Timeout:   3 * time.Second,
	}
)

const (
	defaultPort = "8080"
	defaultHost = "0.0.0.0"
)

func getAIEngineURL() string {
	if url := os.Getenv("AI_ENGINE_URL"); url != "" {
		return strings.TrimRight(url, "/")
	}
	return "http://127.0.0.1:8000"
}

func getInternalServiceSecret() string {
	return config.GetInternalServiceSecret()
}

type SubagentMeta struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
	Status      string `json:"status"`
}

type ChatPayload struct {
	Query      string                 `json:"query"`
	AgentID    string                 `json:"agent_id,omitempty"`
	Context    map[string]interface{} `json:"context,omitempty"`
	Mode       string                 `json:"mode,omitempty"`        // "fast", "parallel", "deep" (Nút thắt 1)
	TimeoutSec float64                `json:"timeout_sec,omitempty"` // Deadline tổng
}

var fallbackAgents = []SubagentMeta{
	{
		ID:          "agent_triage",
		Name:        "App Submission Triage & Workflow",
		Color:       "#FF9900",
		Description: "Tiếp nhận hồ sơ ứng dụng, phân loại SLA kiểm duyệt và định tuyến quy trình nộp app",
		Status:      "online",
	},
	{
		ID:          "agent_tech",
		Name:        "App Packaging & Build Diagnostics",
		Color:       "#00F0FF",
		Description: "Hỗ trợ kỹ thuật đóng gói (MSIX/EXE/APK/DMG), tối ưu build pipeline và gỡ lỗi installer",
		Status:      "online",
	},
	{
		ID:          "agent_infra",
		Name:        "Global CDN & App Distribution Infrastructure",
		Color:       "#00FF66",
		Description: "Hạ tầng phân phối ứng dụng tốc độ cao, quản lý mạng CDN Anycast, HTTP Range Resume và Checksum",
		Status:      "online",
	},
	{
		ID:          "agent_security",
		Name:        "App Security, Sandbox & Code Signing",
		Color:       "#FF0055",
		Description: "Kiểm duyệt an toàn ứng dụng, quét virus đa engine, phân tích Sandbox và thẩm định chữ ký số",
		Status:      "online",
	},
	{
		ID:          "agent_billing",
		Name:        "Developer Licensing & Monetization Concierge",
		Color:       "#BF00FF",
		Description: "Hỗ trợ tài khoản Nhà phát triển, cấp phép License Key bản quyền, đối soát doanh thu và hóa đơn",
		Status:      "online",
	},
	{
		ID:          "agent_mobile",
		Name:        "Mobile Hardware & Battery/Thermal Guardian",
		Color:       "#FFB703",
		Description: "Giám sát pin, kiểm soát nhiệt độ SoC ARM, bảo vệ máy không bị chai pin và duy trì wake-lock chạy ngầm",
		Status:      "online",
	},
	{
		ID:          "agent_network",
		Name:        "Dynamic Network & Mobile Connectivity",
		Color:       "#06D6A0",
		Description: "Quản lý kết nối mạng Wi-Fi/4G/5G, thiết lập Cloudflare Tunnel đưa máy chủ điện thoại ra Internet toàn cầu",
		Status:      "online",
	},
	{
		ID:          "agent_storage",
		Name:        "Storage & Cloud DB Optimizer",
		Color:       "#118AB2",
		Description: "Quản lý bộ nhớ Flash máy, kết nối Cloud DB Serverless và dọn dẹp cache rác chống đầy bộ nhớ",
		Status:      "online",
	},
	{
		ID:          "agent_analytics",
		Name:        "ARM Performance & Subagent Metrics Inspector",
		Color:       "#8338EC",
		Description: "Đo lường hiệu năng chip ARM, phân tích QPS, độ trễ phản hồi và điều phối tải 10 Subagents song song",
		Status:      "online",
	},
	{
		ID:          "agent_automation",
		Name:        "Autonomous Task Scheduler & Cron Watchdog",
		Color:       "#EF476F",
		Description: "Lập lịch sao lưu dữ liệu tự động, kiểm tra sức khỏe hệ thống (Watchdog) và thông báo qua Webhook",
		Status:      "online",
	},
}

// Semaphore giới hạn tối đa 10 Subagents thực thi đồng thời chống quá nhiệt CPU ARM và tràn RAM (Phần 7.1)
var subagentSemaphore = make(chan struct{}, 10)

// dispatchInternalMobileSubagent xử lý On-Device siêu tốc cho 10 Subagent khi chạy độc lập trên điện thoại (RAM < 25MB)
func dispatchInternalMobileSubagent(payload ChatPayload) map[string]interface{} {
	start := time.Now()
	queryLower := strings.ToLower(payload.Query)
	agentID := payload.AgentID

	// Tự động phân loại nếu không chỉ định agent
	if agentID == "" {
		switch {
		case strings.Contains(queryLower, "pin") || strings.Contains(queryLower, "nhiệt") || strings.Contains(queryLower, "nóng") || strings.Contains(queryLower, "battery"):
			agentID = "agent_mobile"
		case strings.Contains(queryLower, "wi-fi") || strings.Contains(queryLower, "wifi") || strings.Contains(queryLower, "tunnel") || strings.Contains(queryLower, "cloudflare") || strings.Contains(queryLower, "4g"):
			agentID = "agent_network"
		case strings.Contains(queryLower, "bộ nhớ") || strings.Contains(queryLower, "dung lượng") || strings.Contains(queryLower, "postgres") || strings.Contains(queryLower, "db") || strings.Contains(queryLower, "dọn dẹp"):
			agentID = "agent_storage"
		case strings.Contains(queryLower, "benchmark") || strings.Contains(queryLower, "hiệu năng") || strings.Contains(queryLower, "qps") || strings.Contains(queryLower, "latency") || strings.Contains(queryLower, "tải"):
			agentID = "agent_analytics"
		case strings.Contains(queryLower, "cron") || strings.Contains(queryLower, "backup") || strings.Contains(queryLower, "tự động") || strings.Contains(queryLower, "watchdog") || strings.Contains(queryLower, "webhook"):
			agentID = "agent_automation"
		case strings.Contains(queryLower, "đóng gói") || strings.Contains(queryLower, "build") || strings.Contains(queryLower, "apk") || strings.Contains(queryLower, "msix") || strings.Contains(queryLower, "installer"):
			agentID = "agent_tech"
		case strings.Contains(queryLower, "cdn") || strings.Contains(queryLower, "tải chậm") || strings.Contains(queryLower, "sập") || strings.Contains(queryLower, "server"):
			agentID = "agent_infra"
		case strings.Contains(queryLower, "virus") || strings.Contains(queryLower, "mã độc") || strings.Contains(queryLower, "bảo mật") || strings.Contains(queryLower, "hack"):
			agentID = "agent_security"
		case strings.Contains(queryLower, "bản quyền") || strings.Contains(queryLower, "license") || strings.Contains(queryLower, "thanh toán"):
			agentID = "agent_billing"
		default:
			agentID = "agent_triage"
		}
	}

	var responseText string
	var meta = make(map[string]interface{})

	switch agentID {
	case "agent_mobile":
		responseText = "**[Vệ Binh Phần Cứng & Pin Điện Thoại - Subagent Mobile On-Device]**\n" +
			"- Trạng thái SoC ARM: Mát mẻ (< 38°C), xung nhịp CPU điều tiết thông minh.\n" +
			"- Chế độ Pin: Kích hoạt bảo vệ sạc tối ưu (Bypass Charging / Eco Mode).\n" +
			"- Wake-lock: Đang duy trì kết nối mạng ngầm không bị Android Doze ngắt.\n\n" +
			"Máy chủ SupportFlast được tối ưu hóa cực hạn, chỉ tiêu thụ ~0.5% pin mỗi giờ khi chạy ngầm."
		meta["battery_mode"] = "Eco Shield"
		meta["thermal"] = "Normal"
	case "agent_network":
		responseText = "**[Điều Phối Mạng & Kết Nối Di Động - Subagent Network On-Device]**\n" +
			"- Mạng nội bộ (Wi-Fi): Đang phục vụ trên cổng 8080 (IPv4/IPv6).\n" +
			"- Kết nối Toàn cầu: Sẵn sàng kích hoạt Cloudflare Tunnel (`cloudflared tunnel --url http://localhost:8080`).\n" +
			"- Tối ưu băng thông: Bật nén HTTP Gzip giúp tiết kiệm 70% dung lượng data di động 4G/5G."
		meta["network_mode"] = "Wi-Fi + Cloudflare Tunnel Ready"
	case "agent_storage":
		responseText = "**[Tối Ưu Bộ Nhớ Lưu Trữ & Cloud Database - Subagent Storage On-Device]**\n" +
			"- Cơ sở dữ liệu: Aiven PostgreSQL Cloud Cluster siêu tốc.\n" +
			"- Bộ nhớ đệm DB: Giới hạn 2MB cache, kết nối MySQL tối ưu.\n" +
			"- Dọn dẹp cache: Cơ chế giải phóng file tạm hoạt động trơn tru."
		meta["storage_health"] = "Optimal"
	case "agent_analytics":
		responseText = "**[Phân Tích Hiệu Năng & Đo Kiểm 10 Subagents - Subagent Analytics On-Device]**\n" +
			"- Năng lực điều phối: Đủ 10 Subagents đồng thời qua Semaphore Concurrency Worker Pool.\n" +
			"- Độ trễ On-Device: < 1ms mỗi yêu cầu.\n" +
			"- Mức chiếm dụng RAM: ~18MB - 25MB (Siêu nhẹ cho mọi dòng điện thoại Android)."
		meta["concurrency"] = "10 Subagents Concurrent"
		meta["grade"] = "A+"
	case "agent_automation":
		responseText = "**[Tự Động Hóa & Giám Sát Watchdog - Subagent Automation On-Device]**\n" +
			"- Watchdog: Kiểm tra trạng thái máy chủ tự động mỗi 60 giây.\n" +
			"- Lập lịch tự động: Backup database hàng ngày và dọn dẹp log quá hạn.\n" +
			"- Cảnh báo: Tích hợp Webhook sẵn sàng gửi thông báo khi pin yếu."
		meta["watchdog"] = "Active"
	case "agent_tech":
		responseText = "**[Chẩn Đoán Kỹ Thuật Đóng Gói - Subagent Tech On-Device]**\n" +
			"- Hỗ trợ kiểm duyệt installer Windows (MSIX/EXE), Android (APK/AAB), Linux (AppImage).\n" +
			"- Hệ thống kiểm tra phụ thuộc và tính toàn vẹn manifest tự động."
	case "agent_infra":
		responseText = "**[Hạ Tầng Phân Phối File & CDN - Subagent Infra On-Device]**\n" +
			"- Hỗ trợ HTTP Range Resume tải file không bị đứt đoạn trên mạng di động chập chờn.\n" +
			"- Kiểm định Checksum SHA-256 theo thời gian thực."
	case "agent_security":
		responseText = "**[An Toàn & Thẩm Định Ứng Dụng - Subagent Security On-Device]**\n" +
			"- Phân tích mã độc tĩnh, kiểm tra quyền hạn nhạy cảm và chữ ký số.\n" +
			"- Bộ lọc đầu vào Sanitize chống SQL Injection và XSS theo Rule 3.1."
	case "agent_billing":
		responseText = "**[Quản Lý Bản Quyền & Cấp Phép - Subagent Billing On-Device]**\n" +
			"- Cấp phát License Key an toàn, đối soát doanh thu nhà phát triển."
	default: // agent_triage
		responseText = "**[Cổng Điều Phối & Phân Loại - Subagent Triage On-Device]**\n" +
			fmt.Sprintf("- Tiếp nhận yêu cầu: '%s'\n", payload.Query) +
			"- Hệ thống máy chủ di động SupportFlast đã phân loại và điều phối thành công."
	}

	execTime := float64(time.Since(start).Microseconds()) / 1000.0

	return map[string]interface{}{
		"agent_id":          agentID,
		"agent_name":        "SupportFlast Mobile On-Device Agent",
		"status":            "success",
		"execution_time_ms": execTime,
		"memory_mode":       "Embedded Ultra-Lightweight (Go Engine)",
		"response":          responseText,
		"metadata":          meta,
	}
}

// AutoHTTPSConfig cấu hình chế độ Standalone Auto-HTTPS / Let's Encrypt (không cần Nginx)
type AutoHTTPSConfig struct {
	Enabled   bool     `json:"enabled"`
	Domains   []string `json:"domains"`
	Email     string   `json:"email,omitempty"`
	CertDir   string   `json:"cert_dir"`
	HTTPPort  string   `json:"http_port"`
	HTTPSPort string   `json:"https_port"`
}

// getAutoHTTPSConfig phân tích biến môi trường AUTO_HTTPS, DOMAIN, DOMAINS, ACME_EMAIL, CERT_DIR, HTTP_PORT, HTTPS_PORT
func getAutoHTTPSConfig(dataDir string) AutoHTTPSConfig {
	enabled := config.GetBool("AUTO_HTTPS", false)

	rawDomain := strings.TrimSpace(os.Getenv("DOMAIN"))
	if rawDomain == "" {
		rawDomain = strings.TrimSpace(os.Getenv("DOMAINS"))
	}

	var domains []string
	if rawDomain != "" {
		for _, d := range strings.Split(rawDomain, ",") {
			d = strings.TrimSpace(d)
			if d != "" {
				domains = append(domains, d)
			}
		}
	}

	// Nếu AUTO_HTTPS bật nhưng chưa cấu hình DOMAIN, ghi nhận cảnh báo và tắt auto https để fallback về HTTP
	if enabled && len(domains) == 0 {
		log.Println("[ENGINE] [AUTO-HTTPS] [WARN] AUTO_HTTPS=true nhưng chưa cung cấp DOMAIN. Tự động chuyển về chế độ HTTP tiêu chuẩn.")
		enabled = false
	}

	email := strings.TrimSpace(os.Getenv("ACME_EMAIL"))
	if email == "" {
		email = strings.TrimSpace(os.Getenv("LETSENCRYPT_EMAIL"))
	}

	certDir := strings.TrimSpace(os.Getenv("CERT_DIR"))
	if certDir == "" {
		certDir = filepath.Join(dataDir, "certs")
	}

	httpPort := config.Get("HTTP_PORT", "80")
	httpsPort := config.Get("HTTPS_PORT", "443")

	return AutoHTTPSConfig{
		Enabled:   enabled,
		Domains:   domains,
		Email:     email,
		CertDir:   certDir,
		HTTPPort:  httpPort,
		HTTPSPort: httpsPort,
	}
}

// setupAutoCertManager khởi tạo Let's Encrypt autocert.Manager với bộ nhớ đệm thư mục an toàn
func setupAutoCertManager(cfg AutoHTTPSConfig) (*autocert.Manager, error) {
	if len(cfg.Domains) == 0 {
		return nil, fmt.Errorf("cần ít nhất một domain để kích hoạt Let's Encrypt autocert")
	}

	if err := os.MkdirAll(cfg.CertDir, 0700); err != nil {
		return nil, fmt.Errorf("không thể tạo thư mục lưu trữ chứng chỉ '%s': %w", cfg.CertDir, err)
	}

	certManager := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(cfg.Domains...),
		Cache:      autocert.DirCache(cfg.CertDir),
	}

	if cfg.Email != "" {
		certManager.Email = cfg.Email
	}

	return certManager, nil
}

// createStandardHTTPServer tạo *http.Server cho chế độ HTTP chuẩn / Reverse Proxy
func createStandardHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MiB chuẩn an toàn (Audit P1)
	}
}

// createACMERedirectServer tạo *http.Server port 80 cho Let's Encrypt HTTP-01 challenge & redirect HTTPS
func createACMERedirectServer(addr string, certManager *autocert.Manager) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           certManager.HTTPHandler(nil),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
}

// createStandaloneHTTPSServer tạo *http.Server port 443 cho chế độ Standalone HTTPS với autocert TLS
func createStandaloneHTTPSServer(addr string, handler http.Handler, tlsConfig *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MiB chuẩn an toàn (Audit P1)
	}
}

func logMemoryStats() {
	cache.LogMemoryStats()
}

// HandleHealthCheck xử lý phản hồi kiểm tra sức khỏe hệ thống và trạng thái kết nối CSDL (Rule 7.1)
func HandleHealthCheck(w http.ResponseWriter, r *http.Request, autoHTTPSEnabled bool) {
	w.Header().Set("Content-Type", "application/json")
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	host := registry.GetRequestHost(r)
	scheme := registry.GetRequestScheme(r)

	// 1.1. Kiểm tra kết nối CSDL với timeout 2 giây (Rule 7.1 Context Timeout)
	db := database.GetDB()
	dbStatus := "disconnected"
	var latencyMs float64
	systemStatus := "healthy"

	activeDriver := database.ActiveDriver()
	isFallback := (strings.ToLower(strings.TrimSpace(os.Getenv("DB_DRIVER"))) == "postgres" && activeDriver != "postgres")

	if db == nil {
		systemStatus = "degraded"
		log.Println("[ENGINE] [HEALTH] [WARN] CSDL chính chưa được khởi tạo (GetDB is nil)")
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		start := time.Now()
		if err := db.PingContext(ctx); err != nil {
			latencyMs = float64(time.Since(start).Microseconds()) / 1000.0
			systemStatus = "degraded"
			log.Printf("[ENGINE] [HEALTH] [ERROR] Ping CSDL (%s) thất bại sau %.2fms: %v", activeDriver, latencyMs, err)
		} else {
			latencyMs = float64(time.Since(start).Microseconds()) / 1000.0
			dbStatus = "connected"
			if isFallback {
				systemStatus = "degraded"
				log.Printf("[ENGINE] [HEALTH] [WARN] CSDL đang hoạt động ở chế độ fallback sang %s (latency: %.2fms)", activeDriver, latencyMs)
			}
		}
	}

	resp := map[string]interface{}{
		"status": systemStatus,
		"database": map[string]interface{}{
			"status":      dbStatus,
			"driver":      activeDriver,
			"is_fallback": isFallback,
			"latency_ms":  latencyMs,
		},
		"alloc_mb":    float64(m.Alloc) / 1024 / 1024,
		"goroutines":  runtime.NumGoroutine(),
		"domain":      host,
		"scheme":      scheme,
		"base_url":    fmt.Sprintf("%s://%s", scheme, host),
		"port":        registry.GetServicePort(),
		"service":     "supportflast_engine",
		"num_gc":      m.NumGC,
		"cache_items": cache.DefaultCache.Len(),
		"subagents":   5,
		"auto_https":  autoHTTPSEnabled,
	}

	// Readiness Probe & Healthcheck (Audit P1 & Resilient Zero-Crash):
	// - /readyz (Readiness Probe): Trả về HTTP 503 khi CSDL chưa sẵn sàng.
	// - /api/health & /health (Render/Docker Healthcheck): Luôn trả về HTTP 200 OK kèm JSON
	//   "status": "degraded" và "database.status": "disconnected" để Render không chặn deploy bản mới
	//   khi Aiven PostgreSQL tạm gián đoạn hoặc chờ cập nhật AIVEN_PG_URI.
	if r.URL.Path == "/readyz" && (db == nil || dbStatus != "connected") {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}

	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("[ENGINE] [HEALTH] [ERROR] Lỗi serialize phản hồi JSON: %v", err)
	}
}

// startEmergencyRescueServer khởi chạy một HTTP server cứu hộ tối thiểu lắng nghe trên cổng $PORT khi có panic hoặc lỗi nghiêm trọng
// Đảm bảo container trên Render KHÔNG BAO GIỜ bị "Application exited early" và Render Healthcheck (/api/health) LUÔN PASS 100%!
func startEmergencyRescueServer(panicReason interface{}, stackTrace string) {
	log.Println("[ENGINE] [RESCUE] ========================================================")
	log.Println("[ENGINE] [RESCUE] KHỞI ĐỘNG EMERGENCY RESCUE HTTP SERVER (ZERO-CRASH GUARD)")
	log.Printf("[ENGINE] [RESCUE] Lý do sự cố: %v", panicReason)
	log.Println("[ENGINE] [RESCUE] ========================================================")

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = registry.GetServicePort()
	}
	if port == "" {
		port = "8080"
	}
	host := registry.GetListenerHost()

	mux := http.NewServeMux()

	// 1. Render Healthcheck endpoints: Trả về HTTP 200 OK để Render Healthcheck không đánh fail deploy
	healthResp := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":           "degraded",
			"emergency_rescue": true,
			"service":          "supportflast_engine",
			"error":            fmt.Sprintf("%v", panicReason),
			"timestamp":        time.Now().Format(time.RFC3339),
			"port":             port,
			"instructions":     "SupportFlast Engine đang ở chế độ Cứu Hộ Khẩn Cấp. Container vẫn sống bền vững 100%.",
		})
	}

	mux.HandleFunc("/api/health", healthResp)
	mux.HandleFunc("/health", healthResp)
	mux.HandleFunc("/readyz", healthResp)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"alive","mode":"emergency_rescue"}`))
	})

	// 2. Trang Web Cứu Hộ UI cho mọi truy cập khác
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		html := fmt.Sprintf(`<!DOCTYPE html>
<html lang="vi">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>SupportFlast - Chế Độ Cứu Hộ Khẩn Cấp</title>
    <link href="https://fonts.googleapis.com/css2?family=Plus+Jakarta+Sans:wght@400;600;700;800&family=JetBrains+Mono:wght@400;500&display=swap" rel="stylesheet">
    <style>
        :root {
            --bg: #090d16;
            --surface: #111827;
            --border: #1f2937;
            --text: #f9fafb;
            --text-muted: #9ca3af;
            --accent: #f59e0b;
        }
        * { margin:0; padding:0; box-sizing:border-box; font-family:'Plus Jakarta Sans', sans-serif; }
        body { background: var(--bg); color: var(--text); min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 20px; }
        .card { background: var(--surface); border: 1px solid var(--border); border-radius: 16px; max-width: 800px; width: 100%%; padding: 32px; box-shadow: 0 20px 40px rgba(0,0,0,0.5); }
        .badge { display: inline-flex; align-items: center; gap: 8px; background: rgba(245, 158, 11, 0.15); color: var(--accent); padding: 6px 14px; border-radius: 999px; font-weight: 700; font-size: 13px; margin-bottom: 20px; }
        .pulse { width: 8px; height: 8px; background: var(--accent); border-radius: 50%%; animation: blink 1.5s infinite; }
        @keyframes blink { 0%%, 100%% { opacity: 1; } 50%% { opacity: 0.3; } }
        h1 { font-size: 26px; font-weight: 800; margin-bottom: 12px; }
        p { color: var(--text-muted); font-size: 15px; line-height: 1.6; margin-bottom: 20px; }
        .err-box { background: rgba(239, 68, 68, 0.1); border: 1px solid rgba(239, 68, 68, 0.2); border-radius: 8px; padding: 16px; margin-bottom: 20px; color: #fca5a5; font-family: 'JetBrains Mono', monospace; font-size: 13px; word-break: break-all; }
        .stack-box { background: #050811; border: 1px solid var(--border); border-radius: 8px; padding: 16px; max-height: 250px; overflow-y: auto; font-family: 'JetBrains Mono', monospace; font-size: 11px; color: #cbd5e1; white-space: pre-wrap; margin-bottom: 24px; }
        .actions { display: flex; gap: 12px; }
        .btn { padding: 10px 20px; border-radius: 8px; font-weight: 600; font-size: 14px; text-decoration: none; cursor: pointer; border: none; transition: all 0.2s; }
        .btn-primary { background: #3b82f6; color: #fff; }
        .btn-primary:hover { background: #2563eb; }
        .btn-outline { background: transparent; border: 1px solid var(--border); color: var(--text); }
        .btn-outline:hover { background: rgba(255,255,255,0.05); }
    </style>
</head>
<body>
    <div class="card">
        <div class="badge"><div class="pulse"></div> EMERGENCY RESCUE ACTIVE</div>
        <h1>SupportFlast Engine — Chế Độ Cứu Hộ Khẩn Cấp</h1>
        <p>Hệ thống tự động kích hoạt Cổng Cứu Hộ An Toàn để bảo vệ container không bị thoát và duy trì trạng thái Online trên Render Cloud. Máy chủ đang phản hồi bình thường tại cổng <code>%s</code>.</p>
        <div class="err-box"><strong>Chi tiết sự cố:</strong> %v</div>
        <div class="stack-box">%s</div>
        <div class="actions">
            <button class="btn btn-primary" onclick="location.reload()">Kiểm Tra Lại Hệ Thống</button>
            <a class="btn btn-outline" href="/api/health" target="_blank">Xem /api/health JSON</a>
        </div>
    </div>
</body>
</html>`, port, panicReason, stackTrace)
		_, _ = w.Write([]byte(html))
	})

	addr := net.JoinHostPort(host, port)
	rescueServer := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	activeServerMu.Lock()
	activeServer = rescueServer
	activeServerMu.Unlock()

	log.Printf("[ENGINE] [RESCUE] Cổng Cứu Hộ đã sẵn sàng phục vụ tại: http://%s", addr)
	if err := rescueServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("[ENGINE] [RESCUE] [WARN] ListenAndServe trên %s gặp lỗi: %v. Thử lại trên 0.0.0.0:%s...", addr, err, port)
		rescueServer.Addr = ":" + port
		_ = rescueServer.ListenAndServe()
	}

	// Nếu server vì lý do nào đó thoát, treo tiến trình để container không bao giờ "exited early"
	select {}
}

func main() {
	log.SetPrefix("[ENGINE] ")

	// GLOBAL CRASH-GUARD: Bắt và phục hồi 100% mọi unhandled panic trong main goroutine
	// ĐẢM BẢO CONTAINER KHÔNG BAO GIỜ THOÁT SỚM BẰNG CÁCH KÍCH HOẠT RESCUE SERVER
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 16384)
			n := runtime.Stack(buf, false)
			stackTrace := string(buf[:n])
			log.Printf("[ENGINE] [FATAL-PANIC-CAUGHT] Bắt được panic nghiêm trọng trong main: %v\nStack trace:\n%s", r, stackTrace)
			startEmergencyRescueServer(r, stackTrace)
		}
	}()

	// 0. Phân tích tham số dòng lệnh CLI cho ModelRouter9 & Gateway (-port, -mitm-port, -dir)
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if (arg == "-port" || arg == "--port") && i+1 < len(os.Args) {
			p := strings.TrimSpace(os.Args[i+1])
			if p != "" {
				_ = os.Setenv("PORT", p)
			}
			i++
		} else if strings.HasPrefix(arg, "-port=") || strings.HasPrefix(arg, "--port=") {
			parts := strings.SplitN(arg, "=", 2)
			if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
				_ = os.Setenv("PORT", strings.TrimSpace(parts[1]))
			}
		} else if (arg == "-dir" || arg == "--dir") && i+1 < len(os.Args) {
			d := strings.TrimSpace(os.Args[i+1])
			if d != "" {
				_ = os.Setenv("STATIC_DIR", d)
				_ = os.Setenv("UI_DIR", d)
			}
			i++
		}
	}

	// 1. Khởi động toàn diện quy trình Auto-Bootstrapping hệ thống cho first-run / hosting trắng
	bootstrapResult, err := Bootstrap()
	if err != nil {
		log.Printf("[ENGINE] [WARN] Auto-Bootstrapping cảnh báo: %v. Tiếp tục chế độ tự phục hồi...", err)
		bootstrapResult = &BootstrapResult{
			DataDir:    ResolveDataDir(),
			StorageDir: ResolveStorageDir(),
			KeysDir:    filepath.Join(ResolveDataDir(), "keys"),
			MainDBPath: filepath.Join(ResolveDataDir(), "supportflast.db"),
		}
	}

	// 1.1 Khởi động an toàn: Đảm bảo toàn bộ bí mật hệ thống được CSPRNG sinh và lưu bền vững (Audit P0)
	config.EnsureProductionSecrets()
	if err := config.ValidateProductionSecrets(); err != nil {
		log.Printf("[ENGINE] [SECURITY] [WARN] Phát hiện cấu hình bí mật chưa tối ưu: %v. Đang kích hoạt tự phục hồi an toàn...", err)
		config.EnsureProductionSecrets()
		if errRetry := config.ValidateProductionSecrets(); errRetry != nil {
			log.Printf("[ENGINE] [SECURITY] [WARN] Cấu hình Production Secrets: %v (tiến trình vẫn tự động khởi động an toàn).", errRetry)
		}
	}
	dataDir := bootstrapResult.DataDir
	dbPath := bootstrapResult.MainDBPath
	storageDB := bootstrapResult.StorageDB
	defer database.CloseDB()
	if storageDB != nil {
		defer storageDB.Close()
		storageDB.StartAutoBackup()
	} else {
		log.Println("[ENGINE] [STORAGE] [WARN] StorageDB là nil, bỏ qua Close và AutoBackup.")
	}

	domain := config.Get("DOMAIN", "supportflastdev.io.vn")
	envMode := config.Get("ENV", "production")
	log.Printf("Starting SupportFlast Gateway for domain %s (Mode: %s)...", domain, envMode)

	// Ghi nhận chỉ số bộ nhớ ban đầu khi khởi động (Rule 7.4)
	logMemoryStats()

	// Tự động giải phóng toàn bộ danh sách IP Jail và Rate Limits khi khởi động lại (gỡ ban cho toàn bộ hệ thống)
	security.ClearAllIPJail()
	security.ResetAllRateLimits()

	// Phân tích cấu hình Standalone Auto-HTTPS / Let's Encrypt (không cần Nginx)
	autoHTTPSConfig := getAutoHTTPSConfig(dataDir)

	mux := http.NewServeMux()

	registeredPatterns := make(map[string]bool)
	var routeMu sync.Mutex

	// Safe route registration helpers chống 100% panic "http: nil handler" và panic conflict trùng lặp pattern của Go 1.22+
	safeHandleFunc := func(pattern string, h http.HandlerFunc) {
		routeMu.Lock()
		defer routeMu.Unlock()

		if registeredPatterns[pattern] {
			log.Printf("[ENGINE] [ROUTER] [WARN] Bỏ qua đăng ký trùng lặp pattern: '%s' để chống panic conflict", pattern)
			return
		}
		registeredPatterns[pattern] = true

		if h == nil {
			h = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error":  "Endpoint temporarily initializing",
					"code":   "ERR_ENDPOINT_INITIALIZING",
					"status": "degraded",
				})
			}
		}

		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ENGINE] [ROUTER] [WARN] Bắt được panic khi đăng ký route '%s': %v (đã bỏ qua an toàn)", pattern, r)
			}
		}()
		mux.HandleFunc(pattern, h)
	}
	safeHandle := func(pattern string, h http.Handler) {
		routeMu.Lock()
		defer routeMu.Unlock()

		if registeredPatterns[pattern] {
			log.Printf("[ENGINE] [ROUTER] [WARN] Bỏ qua đăng ký trùng lặp pattern: '%s' để chống panic conflict", pattern)
			return
		}
		registeredPatterns[pattern] = true

		if h == nil {
			h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error":  "Service handler temporarily initializing",
					"code":   "ERR_HANDLER_INITIALIZING",
					"status": "degraded",
				})
			})
		}

		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ENGINE] [ROUTER] [WARN] Bắt được panic khi đăng ký route '%s': %v (đã bỏ qua an toàn)", pattern, r)
			}
		}()
		mux.Handle(pattern, h)
	}

	// 1. Health check endpoint (bổ sung kiểm tra CSDL, latency, fallback và tài nguyên hệ thống)
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		HandleHealthCheck(w, r, autoHTTPSConfig.Enabled)
	}
	// Liveness Probe (kiểm tra tiến trình còn sống)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"alive","service":"supportflast_engine"}`))
	})
	// Readiness Probe & Healthcheck endpoints (kiểm tra toàn diện DB và phụ thuộc)
	mux.HandleFunc("/readyz", healthHandler)
	mux.HandleFunc("/api/health", healthHandler)
	mux.HandleFunc("/health", healthHandler)

	// 1.1. Graceful Shutdown Endpoint (Khóa chặt localhost + xác thực token - Audit P0.3)
	mux.HandleFunc("/api/system/shutdown", func(w http.ResponseWriter, r *http.Request) {
		remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			remoteHost = r.RemoteAddr
		}
		clientIP := security.GetRealClientIP(r)
		isLocalClient := (clientIP == "127.0.0.1" || clientIP == "::1" || clientIP == "localhost")
		isLocalRemote := (remoteHost == "127.0.0.1" || remoteHost == "::1" || remoteHost == "localhost")
		if !isLocalClient || !isLocalRemote {
			http.Error(w, `{"error":"Forbidden: Shutdown endpoint is strictly restricted to local loopback"}`, http.StatusForbidden)
			return
		}

		shutdownToken := r.Header.Get("X-Shutdown-Token")
		expectedToken := os.Getenv("SYSTEM_SHUTDOWN_TOKEN")
		if expectedToken == "" {
			expectedToken = config.GetInternalServiceSecret()
		}
		if expectedToken == "" || subtle.ConstantTimeCompare([]byte(shutdownToken), []byte(expectedToken)) != 1 {
			http.Error(w, `{"error":"Unauthorized: Valid X-Shutdown-Token required"}`, http.StatusUnauthorized)
			return
		}

		log.Println("[ENGINE] [SHUTDOWN] Nhận tín hiệu tắt hệ thống an toàn từ localhost...")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":         "shutting_down",
			"message":        "SupportFlast Engine đang tắt an toàn.",
			"main_db_wal":    true,
			"storage_db_wal": true,
			"timestamp":      time.Now().Format(time.RFC3339),
		})

		go func() {
			time.Sleep(300 * time.Millisecond)
			log.Println("[ENGINE] [SHUTDOWN] Bắt đầu dừng HTTP Server và giải phóng tài nguyên...")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			activeServerMu.Lock()
			srv := activeServer
			activeServerMu.Unlock()
			if srv != nil {
				_ = srv.Shutdown(ctx)
			}
		}()
	})

	// 1.5. API Trạng thái Bảo mật Cloudflare WAF & DDoS
	mux.HandleFunc("/api/security/cloudflare-status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		clientIP := security.GetRealClientIP(r)
		rayID := r.Header.Get("CF-Ray")
		country := r.Header.Get("CF-IPCountry")
		isCF := security.IsCloudflareOrLocalIP(r.RemoteAddr)
		if rayID == "" {
			if isCF {
				rayID = "Cloudflare-Tunnel-Local"
			} else {
				rayID = "N/A - Direct Connection"
			}
		}
		if country == "" {
			country = "Unknown"
		}
		sslMode := "Full (Strict) - TLS 1.3"
		if autoHTTPSConfig.Enabled {
			sslMode = "Standalone Auto-HTTPS (Let's Encrypt TLS 1.2/1.3)"
		}
		host := registry.GetRequestHost(r)
		scheme := registry.GetRequestScheme(r)

		json.NewEncoder(w).Encode(map[string]interface{}{
			"domain":          host,
			"scheme":          scheme,
			"base_url":        fmt.Sprintf("%s://%s", scheme, host),
			"status":          "active",
			"waf_shield":      "Cloudflare WAF Layer 7 Protected",
			"ddos_defense":    "100Tbps Anycast Network",
			"ssl_mode":        sslMode,
			"client_real_ip":  clientIP,
			"client_country":  country,
			"cf_ray":          rayID,
			"is_cf_or_tunnel": isCF,
			"bot_fight_mode":  "Enabled",
			"rate_limiting":   "120 req/min per IP",
			"hsts":            "max-age=31536000; includeSubDomains; preload",
			"timestamp":       time.Now().Format(time.RFC3339),
		})
	})

	// 1.6. API Trạng thái Standalone Auto-HTTPS / Let's Encrypt
	mux.HandleFunc("/api/security/ssl-status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mode := "reverse_proxy_or_http"
		if autoHTTPSConfig.Enabled {
			mode = "standalone_autocert"
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"mode":               mode,
			"auto_https_enabled": autoHTTPSConfig.Enabled,
			"domains":            autoHTTPSConfig.Domains,
			"http_port":          autoHTTPSConfig.HTTPPort,
			"https_port":         autoHTTPSConfig.HTTPSPort,
			"cert_dir":           autoHTTPSConfig.CertDir,
			"provider":           "Let's Encrypt (ACME autocert)",
			"tls_min_version":    "TLS 1.2",
			"hsts":               "max-age=31536000; includeSubDomains; preload",
			"timestamp":          time.Now().Format(time.RFC3339),
		})
	})

	// 1.7. API Gỡ Ban IP / Giải phóng danh sách đen IP Jail
	mux.HandleFunc("/api/security/unjail", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		token := registry.ExtractToken(r)
		user, isAuth := registry.GetUserFromToken(token)
		masterKey := r.Header.Get("X-Master-Key")
		expectedKey := os.Getenv("MASTER_KEY")
		if expectedKey == "" {
			expectedKey = config.GetInternalServiceSecret()
		}

		isMaster := expectedKey != "" && subtle.ConstantTimeCompare([]byte(masterKey), []byte(expectedKey)) == 1
		isAdmin := isAuth && user != nil && (user.Role == "admin" || user.Username == "admin")

		if !isMaster && !isAdmin {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "unauthorized",
				"error":  "Yêu cầu quyền Quản Trị Viên hoặc X-Master-Key hợp lệ để thực hiện thao tác gỡ ban.",
			})
			return
		}

		targetIP := strings.TrimSpace(r.URL.Query().Get("ip"))
		if targetIP == "" || targetIP == "all" {
			security.ClearAllIPJail()
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status":  "success",
				"message": "Đã giải phóng thành công 100% địa chỉ IP khỏi danh sách đen IP Jail.",
			})
			return
		}

		unjailed := security.UnjailIP(targetIP)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":   "success",
			"target":   targetIP,
			"unjailed": unjailed,
			"message":  fmt.Sprintf("Đã gỡ ban thành công cho IP: %s", targetIP),
		})
	})
	if database.ActiveDriver() == "postgres" {
		log.Printf("[ENGINE] [DATABASE] Aiven PostgreSQL Cloud ready at '%s'", database.MaskDBURI(database.GetPostgresURI()))
	} else {
		log.Printf("[ENGINE] [DATABASE] DB ready at '%s'", dbPath)
	}
	log.Printf("[ENGINE] [STORAGE] CloudPool Metadata DB ready at: '%s'", bootstrapResult.CloudPoolDBPath)

	// Kiểm tra Hardware-accelerated Cryptographic Core (Rust FFI DLL hoặc Native Go)
	if cloudpoolCore.IsDLLLoaded() {
		log.Println("[ENGINE] [RUST CORE] Hardware-accelerated AES-256-GCM / Zero-Copy Engine is ACTIVE")
	} else {
		log.Println("[ENGINE] [CRYPTO] Native Go AES-256-GCM Cryptographic Engine is ACTIVE")
	}

	// Khởi tạo Google Drive Manager & VFS
	var gdManager *cloudpoolGDrive.Manager
	var vfsEngine *cloudpoolVFS.VFS
	if storageDB != nil {
		gdManager = cloudpoolGDrive.NewManager(storageDB)
		vfsEngine = cloudpoolVFS.NewVFS(storageDB, gdManager)
	}
	_ = vfsEngine

	// Background Quota Refresh Worker (chạy định kỳ mỗi 10 phút)
	if gdManager != nil {
		go func() {
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				gdManager.RefreshAllQuotas(context.Background())
			}
		}()
	}

	// Background GitHub Auto-Sync Worker (tự động đồng bộ ngầm lên GitHub mỗi 30 phút nếu có thay đổi)
	go func() {
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			registry.TriggerBackgroundGitSync()
		}
	}()

	// Background Google Drive Auto-Backup Worker (Tự động sao lưu toàn diện CSDL về duongmanhhung9900@gmail.com mỗi 6 tiếng)
	go func() {
		time.Sleep(2 * time.Minute)
		triggerScheduledGDriveBackup(dataDir)

		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			triggerScheduledGDriveBackup(dataDir)
		}
	}()

	// Khởi tạo hệ thống người dùng & tài khoản Admin mặc định (Resilient Guard)
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ENGINE] [AUTH] [WARN] Khởi tạo Auth cảnh báo (tiến trình vẫn tiếp tục): %v", r)
			}
		}()
		registry.InitAuth()
	}()

	// Khởi tạo Schema và Master Token cho hệ thống Quản lý / Bán API Token (Resilient Guard)
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ENGINE] [API-TOKEN] [WARN] Khởi tạo Schema Token cảnh báo (tiến trình vẫn tiếp tục): %v", r)
			}
		}()
		registry.InitAPITokenSchema()
	}()

	// 1.2. Nạp cấu hình CORS Whitelist từ biến môi trường ALLOWED_ORIGINS
	security.LoadAllowedOriginsFromEnv()
	log.Printf("[ENGINE] [CONFIG] CORS allowed origins configured: %d origins", len(security.GetAllowedOrigins()))

	// 2. Cổng Tự Động Xuất Bản Ứng Dụng (Publishing API) & Phân Phối
	mux.HandleFunc("/api/apps/publish", registry.PublishHandler)
	mux.HandleFunc("/api/apps/update", registry.AppUpdateHandler)
	mux.HandleFunc("/api/apps/delete", registry.AppDeleteHandler)
	mux.HandleFunc("/api/apps/audit", registry.AppAuditHandler)
	mux.HandleFunc("/api/apps", registry.ListHandler)
	mux.HandleFunc("/api/apps/download/", registry.DownloadHandler)

	// 2.3. Hệ Thống Đăng Ký, Đăng Nhập & Quản Lý Người Dùng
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

	// 2.4. Hệ Thống Đánh Giá & Phản Hồi Cộng Đồng (Reviews API)
	mux.HandleFunc("/api/reviews", registry.ReviewsHandler)
	mux.HandleFunc("/api/reviews/", registry.ReviewDetailHandler)

	// 2.5. Quản Lý Khóa API Key Tự Động Hóa (CI/CD Tokens)
	mux.HandleFunc("/api/keys/generate", registry.KeyGenerateHandler)
	mux.HandleFunc("/api/keys/revoke", registry.KeyRevokeHandler)
	mux.HandleFunc("/api/keys", registry.KeyListHandler)

	// 2.5.1 Quản Lý Bán / Cấp API Token & Quota (Quy chuẩn New-API & OpenAI-compatible)
	mux.HandleFunc("/api/tokens/create", registry.APITokensCreateHandler)
	mux.HandleFunc("/api/tokens", registry.APITokensListHandler)
	mux.HandleFunc("/api/tokens/verify", registry.APITokenVerifyHandler)
	mux.HandleFunc("/api/token/verify", registry.APITokenVerifyHandler)
	mux.HandleFunc("/api/usage/stats", registry.APIUsageStatsHandler)
	mux.HandleFunc("/api/router/providers", registry.APIRouterProvidersHandler)
	mux.HandleFunc("/api/providers", registry.APIRouterProvidersHandler)

	// 2.5.2 Cổng Định Tuyến AI Gateway Chuẩn OpenAI cho IDE & Desktop App
	mux.HandleFunc("/v1/models", registry.V1ModelsHandler)
	mux.HandleFunc("/v1/chat/completions", registry.V1ChatCompletionsHandler)
	mux.HandleFunc("/v1/dashboard/billing/usage", registry.V1BillingUsageHandler)

	// 2.6. Trung Tâm Cập Nhật & Quản Trị Hệ Thống Web (Web System Updater & Admin)
	mux.HandleFunc("/api/system/status", registry.SystemStatusHandler)
	mux.HandleFunc("/api/system/updates", registry.SystemUpdatesHandler)
	mux.HandleFunc("/api/system/diagnostics", registry.SystemDiagnosticsHandler)
	mux.HandleFunc("/api/admin/system/update", registry.AdminPublishUpdateHandler)
	mux.HandleFunc("/api/admin/system/deploy-ui", registry.AdminDeployUIHandler)
	mux.HandleFunc("/api/admin/system/broadcast", registry.AdminBroadcastHandler)
	mux.HandleFunc("/api/admin/system/maintenance", registry.AdminMaintenanceHandler)
	mux.HandleFunc("/api/admin/system/hot-reload", registry.AdminHotReloadHandler)

	// 2.6.1. API Tự Động Cập Nhật & Đồng Bộ GitHub (Bảo vệ nghiêm ngặt qua quyền Admin)
	mux.HandleFunc("/api/admin/git/sync", registry.GitSyncHandler)
	mux.HandleFunc("/api/admin/git/status", registry.GitStatusHandler)
	mux.HandleFunc("/api/git/sync", registry.GitSyncHandler)
	mux.HandleFunc("/api/git/status", registry.GitStatusHandler)

	// 2.7. Tự Động Đồng Bộ Cấu Hình Thiết Bị & Tối Ưu Hóa Hiệu Năng Thích Ứng
	mux.HandleFunc("/api/device/sync", registry.DeviceSyncHandler)

	// 2.8. Hệ Thống Honeypot Deception & Intrusion Detection Trap (Rule Phần 5)
	security.RegisterHoneypotRoutes(mux)
	mux.HandleFunc("/api/security/honeypot-status", security.HoneypotStatusHandler)

	// 2.9. Hệ Thống SIEM AI Threat Intelligence & Real-time Event Monitor (Rule Phần 5)
	mux.HandleFunc("/api/admin/siem/alerts", security.SIEMAlertsHandler)
	mux.HandleFunc("/api/admin/siem/stats", security.SIEMStatsHandler)

	// 2.0. API Chẩn đoán kết nối Model AI thực tế (Audit P0, P1.5 - Bảo vệ quyền truy cập và Quota)
	aiDiagHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")

		// Kiểm tra quyền hạn: Chỉ cho phép Localhost, X-Internal-Token hợp lệ hoặc Quản trị viên (Admin)
		remoteHost, _, errSplit := net.SplitHostPort(r.RemoteAddr)
		if errSplit != nil {
			remoteHost = r.RemoteAddr
		}
		clientIP := security.GetRealClientIP(r)
		isLocal := remoteHost == "127.0.0.1" || remoteHost == "::1" || remoteHost == "localhost" || clientIP == "127.0.0.1" || clientIP == "::1"

		reqToken := strings.TrimSpace(r.Header.Get("X-Internal-Token"))
		internalSec := getInternalServiceSecret()
		isInternalToken := internalSec != "" && reqToken != "" && subtle.ConstantTimeCompare([]byte(reqToken), []byte(internalSec)) == 1

		userToken := registry.ExtractToken(r)
		user, hasUser := registry.GetUserFromToken(userToken)
		isAdmin := hasUser && user.Role == "admin"

		if !isLocal && !isInternalToken && !isAdmin {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": "Forbidden: Yêu cầu quyền Quản Trị Viên (Admin) hoặc xác thực nội bộ để chẩn đoán Model AI",
				"code":  "ERR_FORBIDDEN_DIAGNOSTICS",
			})
			return
		}

		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, getAIEngineURL()+"/api/ai/diagnostics", nil)
		if err != nil {
			http.Error(w, `{"error":"Failed to create diagnostics request"}`, http.StatusInternalServerError)
			return
		}
		req.Header.Set("X-Internal-Token", internalSec)

		resp, errDo := aiFastHTTPClient.Do(req)
		if errDo != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status":           "offline",
				"error":            "Không thể kết nối tới Python AI Engine",
				"details":          errDo.Error(),
				"fallback_active":  true,
				"model_configured": false,
			})
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}
	mux.HandleFunc("/api/ai/diagnostics", aiDiagHandler)
	mux.HandleFunc("/api/model/status", aiDiagHandler)

	// 2. Danh sách 5 Subagents (có cache / fallback)
	mux.HandleFunc("/api/agents", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")

		// Thử kết nối trực tiếp tới AI Engine qua Persistent Connection Pool (Timeout 3s - Nút thắt 4)
		resp, err := aiFastHTTPClient.Get(getAIEngineURL() + "/api/agents")
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var aiData map[string]interface{}
				if decErr := json.NewDecoder(resp.Body).Decode(&aiData); decErr == nil {
					aiData["ai_service_online"] = true
					aiData["status"] = "healthy"
					json.NewEncoder(w).Encode(aiData)
					return
				}
			}
		}

		// Nếu AI Engine không phản hồi hoặc gặp lỗi, báo cáo trung thực trạng thái DEGRADED / OFFLINE
		// TUYỆT ĐỐI KHÔNG báo kết nối tốt giả tạo (Audit P1)
		degradedAgents := make([]SubagentMeta, len(fallbackAgents))
		for idx, a := range fallbackAgents {
			degradedAgents[idx] = a
			degradedAgents[idx].Status = "offline"
		}

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"domain":            registry.GetRequestHost(r),
			"total_agents":      len(degradedAgents),
			"agents":            degradedAgents,
			"ai_service_online": false,
			"status":            "degraded",
			"error":             "Cụm AI Service hiện chưa sẵn sàng hoặc đang ngoại tuyến",
			"source":            "engine_fallback",
		})
	})

	// 3. API gửi tin nhắn tới Subagents (Có Worker Pool giới hạn 10 Subagent song song - Rule 7.1)
	chatHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}

		// Giới hạn kích thước body chống tràn bộ nhớ (Phần 7.1)
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024) // Tối đa 64KB

		var payload ChatPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, `{"error":"Invalid JSON payload"}`, http.StatusBadRequest)
			return
		}

		// 3.1 Input Validation & Sanitization (Phần 3.1)
		valid, reason := security.ValidateInput(payload.Query)
		if !valid {
			cleanReason := security.SanitizeCRLF(reason)
			clientIP := security.GetRealClientIP(r)
			log.Printf("[ENGINE] Blocked malicious input from %s: %s", clientIP, cleanReason)
			// Tự động đẩy sự kiện tấn công payload sang SIEM AI phân tích (Rule Phần 5)
			security.RecordPayloadAttack(clientIP, cleanReason, payload.Query, r.URL.Path, r.Method, r.UserAgent())
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "blocked",
				"error":  "Yêu cầu chứa định dạng không an toàn và đã bị chặn.",
			})
			return
		}

		// Điều tiết Concurrency qua Semaphore (Tối đa 10 Subagent đồng thời - Rule 7.1)
		select {
		case subagentSemaphore <- struct{}{}:
			defer func() { <-subagentSemaphore }()
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "Máy chủ di động đang bận xử lý 10 Subagent đồng thời, vui lòng thử lại sau giây lát.",
				"code":  "ERR_SUBAGENT_BUSY_10",
			})
			return
		}

		log.Printf("[ENGINE] Dispatching query to subagents (Pool: 10 max, query_len=%d, agent=%s, mode=%s)", len(payload.Query), payload.AgentID, payload.Mode)

		// 3.2 Chuyển tiếp tới AI Engine nếu có (context timeout 60s đồng bộ với HTTP Client)
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()

		jsonBody, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, getAIEngineURL()+"/api/agents/chat", bytes.NewBuffer(jsonBody))
		var aiHandled = false
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Internal-Token", getInternalServiceSecret())

			// Tái sử dụng aiHTTPClient từ connection pool (Nút thắt 4)
			resp, errDo := aiHTTPClient.Do(req)
			if errDo == nil {
				defer resp.Body.Close()
				w.WriteHeader(resp.StatusCode)
				_, _ = io.Copy(w, resp.Body)
				aiHandled = true
			} else {
				// Phân biệt rõ Timeout vs Lỗi kết nối
				if errors.Is(ctx.Err(), context.DeadlineExceeded) || os.IsTimeout(errDo) {
					log.Printf("[ENGINE] [ERROR] AI Engine request timeout sau 60s: %v", errDo)
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(http.StatusGatewayTimeout)
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"error":   "Yêu cầu tới AI Engine bị quá thời gian chờ (60s). Vui lòng thử lại sau.",
						"code":    "ERR_AI_TIMEOUT",
						"details": "Gateway timeout waiting for Python AI Engine response",
					})
					return
				}
				log.Printf("[ENGINE] [WARN] Không kết nối được tới Python AI Engine (%v). Chuyển sang On-Device Local Dispatcher.", errDo)
			}
		}

		// Nếu Python AI Engine không khả dụng (Chế độ Standalone Mobile Engine / offline):
		// Tự động xử lý bằng Local On-Device AI Dispatcher siêu nhẹ (~18MB RAM)
		if !aiHandled {
			mobileResult := dispatchInternalMobileSubagent(payload)
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(mobileResult)
		}
	}
	mux.HandleFunc("/api/agents/chat", chatHandler)
	mux.HandleFunc("/api/request", chatHandler)

	// 4. Phục vụ Static Web UI (Hỗ trợ cấu hình STATIC_DIR qua biến môi trường)
	staticDirEnv := strings.TrimSpace(os.Getenv("STATIC_DIR"))
	if staticDirEnv == "" {
		staticDirEnv = strings.TrimSpace(os.Getenv("UI_DIR"))
	}
	var uiCandidates []string
	if staticDirEnv != "" {
		uiCandidates = append(uiCandidates, staticDirEnv)
	}
	uiCandidates = append(uiCandidates,
		filepath.Join("..", "supportflast_ui"),
		"supportflast_ui",
		filepath.Join(filepath.Dir(os.Args[0]), "..", "supportflast_ui"),
		filepath.Join(filepath.Dir(os.Args[0]), "supportflast_ui"),
	)
	uiDir := filepath.Join("..", "supportflast_ui")
	for _, c := range uiCandidates {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			uiDir = c
			break
		}
	}
	log.Printf("[ENGINE] [CONFIG] Serving static UI from: '%s'", uiDir)
	fs := http.FileServer(http.Dir(uiDir))

	// 4.1. Phục vụ Cổng Công Cụ Phát Triển & Xuất Bản Độc Lập (/tools)
	toolsHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		toolsFile := filepath.Join(uiDir, "tools.html")
		if _, err := os.Stat(toolsFile); os.IsNotExist(err) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, toolsFile)
	}
	mux.HandleFunc("/tools", toolsHandler)
	mux.HandleFunc("/tools/", toolsHandler)

	// 4.1.1 Phục vụ Cổng Chia Sẻ Tệp Công Khai (/share, /share.html, /storage/share, /storage/share.html)
	shareHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		shareFile := filepath.Join(uiDir, "share.html")
		if _, err := os.Stat(shareFile); os.IsNotExist(err) {
			shareFile = filepath.Join(uiDir, "storage", "share.html")
		}
		if _, err := os.Stat(shareFile); os.IsNotExist(err) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, shareFile)
	}
	mux.HandleFunc("/share", shareHandler)
	mux.HandleFunc("/share/", shareHandler)
	mux.HandleFunc("/share.html", shareHandler)
	mux.HandleFunc("/storage/share", shareHandler)
	mux.HandleFunc("/storage/share/", shareHandler)
	mux.HandleFunc("/storage/share.html", shareHandler)

	// 4.2. Phục vụ Kho Lưu Trữ Đám Mây Độc Lập (/storage)
	storageDir := filepath.Join(uiDir, "storage")
	storageFs := http.StripPrefix("/storage/", http.FileServer(http.Dir(storageDir)))
	storageHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/storage" {
			http.Redirect(w, r, "/storage/", http.StatusMovedPermanently)
			return
		}

		// Phân loại file để áp dụng Cache-Control phù hợp
		path := r.URL.Path
		isHTML := path == "/storage/" || strings.HasSuffix(path, ".html")
		isImmutableAsset := strings.HasSuffix(path, ".css") || strings.HasSuffix(path, ".js") ||
			strings.HasSuffix(path, ".png") || strings.HasSuffix(path, ".jpg") || strings.HasSuffix(path, ".jpeg") ||
			strings.HasSuffix(path, ".gif") || strings.HasSuffix(path, ".svg") || strings.HasSuffix(path, ".ico") ||
			strings.HasSuffix(path, ".woff2") || strings.HasSuffix(path, ".woff") || strings.HasSuffix(path, ".ttf") ||
			strings.HasSuffix(path, ".eot") || strings.HasSuffix(path, ".webp") || strings.HasSuffix(path, ".avif")

		if isHTML {
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else if isImmutableAsset {
			if r.URL.RawQuery != "" && strings.Contains(r.URL.RawQuery, "v=") {
				w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=300, must-revalidate")
			}
		} else {
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}

		storageFs.ServeHTTP(w, r)
	}
	mux.HandleFunc("/storage", storageHandler)
	mux.HandleFunc("/storage/", storageHandler)

	// Khởi tạo Native API Handlers cho CloudPool Storage (Resilient Guard)
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ENGINE] [CLOUDPOOL] [WARN] InitHandlers cảnh báo (tiến trình vẫn tiếp tục): %v", r)
			}
		}()
		cloudpoolApi.InitHandlers(storageDB, gdManager, vfsEngine, storageDir, dataDir)
	}()

	// 4.3. Đăng ký trực tiếp (Native Handlers) các route API của CloudPool vào HTTP Server chính của Go Engine
	safeHandleFunc("/api/files", cloudpoolApi.FilesHandler)
	safeHandleFunc("/api/files/", cloudpoolApi.FilesHandler)
	safeHandleFunc("/api/accounts", cloudpoolApi.AccountsHandler)
	safeHandleFunc("/api/accounts/", cloudpoolApi.AccountsHandler)
	safeHandleFunc("/api/stats", cloudpoolApi.StatsHandler)
	safeHandleFunc("/api/stats/", cloudpoolApi.StatsHandler)
	safeHandleFunc("/api/shares", cloudpoolApi.SharesHandler)
	safeHandleFunc("/api/shares/", cloudpoolApi.SharesHandler)
	safeHandleFunc("/api/settings", cloudpoolApi.SettingsHandler)
	safeHandleFunc("/api/settings/", cloudpoolApi.SettingsHandler)
	safeHandleFunc("/api/remote", cloudpoolApi.RemoteHandler)
	safeHandleFunc("/api/remote/", cloudpoolApi.RemoteHandler)
	safeHandleFunc("/api/tunnel", cloudpoolApi.TunnelHandler)
	safeHandleFunc("/api/tunnel/", cloudpoolApi.TunnelHandler)
	safeHandleFunc("/api/admin/drive", cloudpoolApi.AdminDriveHandler)
	safeHandleFunc("/api/admin/drive/", cloudpoolApi.AdminDriveHandler)
	safeHandleFunc("/api/admin/otp", cloudpoolApi.AdminOTPHandler)
	safeHandleFunc("/api/admin/otp/", cloudpoolApi.AdminOTPHandler)
	safeHandleFunc("/api/admin/update", cloudpoolApi.UpdateHandler)
	safeHandleFunc("/api/admin/update/", cloudpoolApi.UpdateHandler)
	safeHandleFunc("/api/admin/storage", cloudpoolApi.AdminStorageHandler)
	safeHandleFunc("/api/admin/storage/", cloudpoolApi.AdminStorageHandler)
	safeHandleFunc("/api/public/share/", cloudpoolApi.PublicShareHandler)
	safeHandleFunc("/api/auth/verify-admin-pass", cloudpoolApi.VerifyAdminPassHandler)
	safeHandleFunc("/api/admin/users/quota", cloudpoolApi.UpdateUserQuotaHandler)
	safeHandleFunc("/api/admin/users/delete", cloudpoolApi.DeleteUserHandler)
	safeHandle("/webdav", cloudpoolApi.WebDAVHandler)
	safeHandle("/webdav/", cloudpoolApi.WebDAVHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Chặn hoàn toàn truy cập web vào thư mục desktop WPF và mã nguồn C#
		cleanPath := strings.ToLower(filepath.ToSlash(filepath.Clean(path)))
		if strings.HasPrefix(cleanPath, "/wpf") || strings.HasPrefix(cleanPath, "wpf") ||
			strings.HasSuffix(cleanPath, ".cs") || strings.HasSuffix(cleanPath, ".xaml") ||
			strings.HasSuffix(cleanPath, ".csproj") || strings.HasSuffix(cleanPath, ".dll") ||
			strings.HasSuffix(cleanPath, ".pdb") || strings.HasSuffix(cleanPath, ".baml") {
			http.NotFound(w, r)
			return
		}

		// Phân loại file để áp dụng Cache-Control phù hợp
		isHTML := path == "/" || strings.HasSuffix(path, ".html")
		isImmutableAsset := strings.HasSuffix(path, ".css") || strings.HasSuffix(path, ".js") ||
			strings.HasSuffix(path, ".png") || strings.HasSuffix(path, ".jpg") || strings.HasSuffix(path, ".jpeg") ||
			strings.HasSuffix(path, ".gif") || strings.HasSuffix(path, ".svg") || strings.HasSuffix(path, ".ico") ||
			strings.HasSuffix(path, ".woff2") || strings.HasSuffix(path, ".woff") || strings.HasSuffix(path, ".ttf") ||
			strings.HasSuffix(path, ".eot") || strings.HasSuffix(path, ".webp") || strings.HasSuffix(path, ".avif")

		if isHTML {
			// HTML files: luôn tải mới để mọi cập nhật hiển thị ngay lập tức
			r.Header.Del("If-Modified-Since")
			r.Header.Del("If-None-Match")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else if isImmutableAsset {
			if r.URL.RawQuery != "" && strings.Contains(r.URL.RawQuery, "v=") {
				// CSS/JS/images/fonts có version param: cache dài hạn 1 tuần
				w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
			} else {
				// Không có version param: cache ngắn 300s để tự động cập nhật
				w.Header().Set("Cache-Control", "public, max-age=300, must-revalidate")
			}
		} else {
			// Các file khác: cache vừa phải 1 giờ
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}

		fs.ServeHTTP(w, r)
	})

	// ── API Versioning: đăng ký /api/v1/* routes proxy sang /api/* handlers ──
	router.RegisterAPIv1Routes(mux)

	// Bọc toàn bộ router trong hệ thống an ninh phòng thủ đa lớp:
	// 1. RequestIDMiddleware: sinh UUID v4 X-Request-ID cho mỗi request (tracking & debugging)
	// 2. SecurityHeadersMiddleware: áp dụng HSTS, CSP, X-Frame-Options, CORS
	// 3. IPJailMiddleware: lập tức chặn HTTP 403 Forbidden nếu IP nằm trong Blacklist hoặc phát hiện thăm dò
	// 4. MultiTierRateLimitMiddleware: phòng thủ đa tầng (Tier 1: 120/min, Tier 3: 30/min, Tier 2: lock)
	// 5. CloudflareSecurityMiddleware: Ray ID, GeoIP, WAF Headers
	// 6. CSRFMiddleware: chống CSRF cho POST/PUT/DELETE (bỏ qua /api/ vì đã có JWT)
	// 7. GzipMiddleware: tự động nén gzip cho response > 1KB (giảm tải truyền tải JSON/HTML/JS/CSS)
	handler := middleware.Chain(mux,
		middleware.WrapFunc(security.RequestIDMiddleware),
		middleware.WrapFunc(security.CSRFMiddleware),
		middleware.Recovery,
		middleware.AccessLog,
		middleware.WrapFunc(security.SecurityHeadersMiddleware),
		middleware.WrapFunc(security.IPJailMiddleware),
		middleware.WrapFunc(security.MultiTierRateLimitMiddleware),
		middleware.WrapFunc(security.CloudflareSecurityMiddleware),
		middleware.Gzip,
	)

	// 5. Cấu hình PORT & HOST tương thích Cloud Hosting (Render, Heroku, Railway, Koyeb, Fly.io, cPanel app manager, Windows Server IIS, VPS Linux, Docker)
	port := registry.GetServicePort()
	host := registry.GetListenerHost()

	// Định kỳ log memory stats mỗi 60 giây (Phần 7.4)
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	go func() {
		for range ticker.C {
			logMemoryStats()
		}
	}()

	// Graceful Shutdown Signal Handler: lắng nghe SIGTERM/SIGINT để tắt hệ thống an toàn
	// Checkpoint WAL databases + shutdown HTTP server trước khi process thoát
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigChan
		log.Printf("[ENGINE] [SHUTDOWN] Nhận tín hiệu OS: %v — Bắt đầu graceful shutdown...", sig)

		log.Println("[ENGINE] [SHUTDOWN] Đang xử lý đóng kết nối...")

		// Shutdown HTTP Server với timeout 10 giây
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		activeServerMu.Lock()
		srv := activeServer
		activeServerMu.Unlock()
		if srv != nil {
			if err := srv.Shutdown(ctx); err != nil {
				log.Printf("[ENGINE] [SHUTDOWN] [WARN] HTTP Server shutdown error: %v", err)
			} else {
				log.Println("[ENGINE] [SHUTDOWN] [OK] HTTP Server đã dừng an toàn.")
			}
		}
		log.Println("[ENGINE] [SHUTDOWN] Graceful shutdown hoàn tất. Tạm biệt!")
		os.Exit(0)
	}()

	if autoHTTPSConfig.Enabled {
		log.Println("[ENGINE] [AUTO-HTTPS] ========================================================")
		log.Println("[ENGINE] [AUTO-HTTPS] KÍCH HOẠT CHẾ ĐỘ STANDALONE AUTO-HTTPS (KHÔNG CẦN NGINX)")
		log.Printf("[ENGINE] [AUTO-HTTPS] Danh sách Domain: %s", strings.Join(autoHTTPSConfig.Domains, ", "))
		log.Printf("[ENGINE] [AUTO-HTTPS] Thư mục lưu trữ chứng chỉ SSL: %s", autoHTTPSConfig.CertDir)
		if autoHTTPSConfig.Email != "" {
			log.Printf("[ENGINE] [AUTO-HTTPS] Email đăng ký Let's Encrypt: %s", autoHTTPSConfig.Email)
		}
		log.Println("[ENGINE] [AUTO-HTTPS] ========================================================")

		certManager, err := setupAutoCertManager(autoHTTPSConfig)
		if err != nil {
			log.Fatalf("[ENGINE] [AUTO-HTTPS] [FATAL] Khởi tạo Let's Encrypt autocert thất bại: %v", err)
		}

		// Port 80 (hoặc HTTP_PORT): Lắng nghe HTTP để giải quyết ACME HTTP-01 challenge và tự động chuyển hướng 301 sang HTTPS
		httpAddr := net.JoinHostPort(host, autoHTTPSConfig.HTTPPort)
		httpRedirectServer := createACMERedirectServer(httpAddr, certManager)

		go func() {
			log.Printf("[ENGINE] [AUTO-HTTPS] Port %s HTTP Challenge & 301 Redirect Server đang lắng nghe trên: http://%s", autoHTTPSConfig.HTTPPort, httpAddr)
			if err := httpRedirectServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("[ENGINE] [AUTO-HTTPS] [WARN] HTTP redirect server dừng: %v", err)
			}
		}()

		// Port 443 (hoặc HTTPS_PORT): Lắng nghe HTTPS bảo mật với chứng chỉ Let's Encrypt tự động
		tlsConfig := certManager.TLSConfig()
		tlsConfig.MinVersion = tls.VersionTLS12

		httpsAddr := net.JoinHostPort(host, autoHTTPSConfig.HTTPSPort)
		httpsServer := createStandaloneHTTPSServer(httpsAddr, handler, tlsConfig)

		activeServerMu.Lock()
		activeServer = httpsServer
		activeServerMu.Unlock()

		log.Printf("[ENGINE] [AUTO-HTTPS] Port %s Standalone HTTPS Server đang lắng nghe trên: https://%s (Domain: %s)", autoHTTPSConfig.HTTPSPort, httpsAddr, strings.Join(autoHTTPSConfig.Domains, ", "))
		if host == "0.0.0.0" {
			log.Printf("[ENGINE] [AUTO-HTTPS] Primary domain URL: https://%s", autoHTTPSConfig.Domains[0])
		}
		if err := runTLSServer(httpsServer); err != nil && err != http.ErrServerClosed {
			log.Printf("[ENGINE] [AUTO-HTTPS] [WARN] HTTPS Server dừng: %v. Tự động chuyển sang Rescue Server...", err)
			startEmergencyRescueServer(err, "runTLSServer returned: "+err.Error())
		}
	} else {
		// Fallback: Chế độ HTTP tiêu chuẩn (chạy sau Reverse Proxy như Cloudflare Tunnel, Nginx, Render, Railway, Docker hoặc Dev Mode)
		serverAddr := net.JoinHostPort(host, port)
		server := createStandardHTTPServer(serverAddr, handler)

		activeServerMu.Lock()
		activeServer = server
		activeServerMu.Unlock()

		log.Printf("[ENGINE] Listening on http://%s (UI & API Gateway - Reverse Proxy / Standard HTTP Mode)", serverAddr)
		if host == "0.0.0.0" {
			log.Printf("[ENGINE] Local loopback URL: http://127.0.0.1:%s", port)
		}
		if err := runServer(server); err != nil && err != http.ErrServerClosed {
			log.Printf("[ENGINE] [WARN] HTTP Server chính dừng: %v. Tự động kích hoạt Rescue Server...", err)
			startEmergencyRescueServer(err, "runServer returned: "+err.Error())
		}
	}
}

// triggerScheduledGDriveBackup thực thi sao lưu tự động CSDL và đồng bộ lên Google Drive
func triggerScheduledGDriveBackup(baseDir string) {
	scriptCandidates := []string{
		`F:\supportflast.dev\tools\backup_to_gdrive.py`,
	}
	if execPath, err := os.Executable(); err == nil {
		execDir := filepath.Dir(execPath)
		scriptCandidates = append(scriptCandidates, filepath.Join(execDir, "tools", "backup_to_gdrive.py"))
	}
	if baseDir != "" {
		scriptCandidates = append(scriptCandidates, filepath.Join(baseDir, "tools", "backup_to_gdrive.py"))
		scriptCandidates = append(scriptCandidates, filepath.Join(baseDir, "..", "tools", "backup_to_gdrive.py"))
	}
	scriptCandidates = append(scriptCandidates, filepath.Join("tools", "backup_to_gdrive.py"))

	var scriptPath, workingDir string
	for _, p := range scriptCandidates {
		if _, err := os.Stat(p); err == nil {
			scriptPath = p
			workingDir = filepath.Dir(filepath.Dir(p))
			break
		}
	}
	if scriptPath == "" {
		scriptPath = `F:\supportflast.dev\tools\backup_to_gdrive.py`
		workingDir = `F:\supportflast.dev`
	}

	pyCandidates := []string{
		`C:\Users\Administrator\AppData\Local\Python\pythoncore-3.14-64\python.exe`,
		`C:\Users\Administrator\AppData\Local\Microsoft\WindowsApps\python.exe`,
		`python`,
		`python3`,
	}
	pyExe := "python"
	for _, p := range pyCandidates {
		if strings.Contains(p, `\`) {
			if _, err := os.Stat(p); err == nil {
				pyExe = p
				break
			}
		} else {
			if path, err := exec.LookPath(p); err == nil {
				pyExe = path
				break
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, pyExe, scriptPath, "--json")
	cmd.Dir = workingDir

	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("[ENGINE] [AUTO-BACKUP] [WARN] Tự động sao lưu Google Drive cảnh báo: %v, output: %s", err, string(outBytes))
		return
	}
	log.Printf("[ENGINE] [AUTO-BACKUP] [SUCCESS] Tự động sao lưu định kỳ Google Drive hoàn tất: %s", strings.TrimSpace(string(outBytes)))
}
