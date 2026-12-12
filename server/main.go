package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed templates/*
var webFiles embed.FS

type config struct {
	origin           string
	host             string
	listen           string
	dir              string
	secure           bool
	password         [32]byte
	deviceToken      [32]byte
	trustedProxy     netip.Addr
	loginIPLimit     int
	loginGlobalLimit int
}

// Device tokens are ASCII URL-safe, so they can be used verbatim in a Bearer header
// and stored in the existing 65-byte ESP32 settings field.
func validDeviceToken(token string) bool {
	if len(token) < 16 || len(token) > 64 {
		return false
	}
	for _, ch := range token {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' ||
			ch >= '0' && ch <= '9' || strings.ContainsRune("-_.~", ch)) {
			return false
		}
	}
	return true
}

func loginLimit(name string, fallback int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, errors.New("set " + name + " to a non-negative integer (0 disables the limit)")
	}
	return limit, nil
}

func loadConfig() (config, error) {
	origin := os.Getenv("WOL_PUBLIC_ORIGIN")
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.String() != origin || origin != u.Scheme+"://"+u.Host ||
		u.Host != strings.ToLower(u.Host) {
		return config{}, errors.New("set WOL_PUBLIC_ORIGIN to the browser origin without a trailing slash")
	}
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		return config{}, errors.New("omit the default port in WOL_PUBLIC_ORIGIN")
	}
	listen := os.Getenv("WOL_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	if u.Scheme != "https" {
		if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || listen != u.Host {
			return config{}, errors.New("WOL_PUBLIC_ORIGIN requires HTTPS, except direct loopback development")
		}
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return config{}, errors.New("invalid WOL_LISTEN address")
	}
	password, token := os.Getenv("WOL_PASSWORD"), os.Getenv("WOL_DEVICE_TOKEN")
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) < 8 || len(password) > 256 || strings.TrimSpace(password) != password {
		return config{}, errors.New("set WOL_PASSWORD to 8 or more characters and at most 256 bytes, without surrounding whitespace")
	}
	if !validDeviceToken(token) || token == password {
		return config{}, errors.New("set WOL_DEVICE_TOKEN to a separate 16-64 character token using A-Z, a-z, 0-9, -, _, . or ~")
	}
	ipLimit, err := loginLimit("WOL_LOGIN_IP_LIMIT", defaultLoginIPLimit)
	if err != nil {
		return config{}, err
	}
	globalLimit, err := loginLimit("WOL_LOGIN_GLOBAL_LIMIT", defaultLoginGlobalLimit)
	if err != nil {
		return config{}, err
	}
	var proxy netip.Addr
	if value := os.Getenv("WOL_TRUSTED_PROXY"); value != "" {
		proxy, err = netip.ParseAddr(value)
		if err != nil || proxy.Zone() != "" || u.Scheme != "https" {
			return config{}, errors.New("WOL_TRUSTED_PROXY requires one reverse proxy IP and an HTTPS origin")
		}
		proxy = proxy.Unmap()
	}
	dir := os.Getenv("WOL_DATA_DIR")
	if dir == "" {
		dir = "./data"
	}
	return config{
		origin: origin, host: u.Host, listen: listen, dir: dir, secure: u.Scheme == "https",
		password: sha256.Sum256([]byte(password)), deviceToken: sha256.Sum256([]byte(token)),
		trustedProxy: proxy, loginIPLimit: ipLimit, loginGlobalLimit: globalLimit,
	}, nil
}

type server struct {
	config    config
	store     *store
	auth      *auth
	gateway   gateway
	runtimeMu sync.Mutex
	wakes     map[string]wakeActivity
	probes    map[string]probeStatus
}

func newServer(c config, data *store) *server {
	return &server{
		config: c, store: data, auth: newAuth(c.loginIPLimit, c.loginGlobalLimit),
		wakes: make(map[string]wakeActivity), probes: make(map[string]probeStatus),
	}
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	data, err := openStore(cfg.dir)
	if err != nil {
		log.Fatal(err)
	}
	app := newServer(cfg, data)
	go app.pollDevices(context.Background())
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for now := range ticker.C {
			if err := data.pruneHistory(now); err != nil {
				log.Printf("prune wake history: %v", err)
			}
		}
	}()
	web := &http.Server{
		Addr: cfg.listen, Handler: app.routes(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 12 * time.Second, IdleTimeout: 45 * time.Second,
		MaxHeaderBytes: 8192,
	}
	log.Printf("WOL relay listening on %s", cfg.listen)
	log.Fatal(web.ListenAndServe())
}

func (s *server) routes() http.Handler {
	files, err := fs.Sub(webFiles, "templates")
	if err != nil {
		panic(err)
	}
	static := http.FileServer(http.FS(files))
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", static)
	mux.Handle("GET /app.js", static)
	mux.Handle("GET /flash.js", static)
	mux.HandleFunc("GET /flash", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, files, "flash.html")
	})
	mux.HandleFunc("GET /esptool.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		http.ServeFileFS(w, r, files, "esptool.js.gz")
	})
	mux.Handle("GET /provision.js", static)
	mux.HandleFunc("GET /provision", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, files, "provision.html")
	})
	mux.Handle("GET /style.css", static)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /ws", s.connectGateway)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /api/state", s.state)
	mux.HandleFunc("POST /api/devices", s.saveDevice)
	mux.HandleFunc("PUT /api/devices/{id}", s.saveDevice)
	mux.HandleFunc("DELETE /api/devices/{id}", s.deleteDevice)
	mux.HandleFunc("POST /api/devices/{id}/wake", s.wake)
	mux.HandleFunc("POST /api/scan", s.startScan)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		policy := "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; object-src 'none'"
		switch r.URL.Path {
		case "/provision":
			policy += "; form-action 'none'; connect-src 'none'"
		case "/flash":
			policy += "; form-action 'none'; connect-src https://api.github.com/repos/qaq112233/esp32-wol/releases"
		default:
			policy += "; form-action 'self'"
		}
		w.Header().Set("Content-Security-Policy", policy)
		hostMatches := strings.EqualFold(r.Host, s.config.host)
		// The ESP-IDF client includes the default port in its Host header.
		if r.URL.Path == "/ws" && s.config.secure && strings.EqualFold(r.Host, s.config.host+":443") {
			hostMatches = true
		}
		if r.URL.Path != "/healthz" && !hostMatches {
			fail(w, http.StatusMisdirectedRequest, "访问域名与服务配置不符")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Method != http.MethodGet && r.Method != http.MethodHead &&
				(len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != s.config.origin) {
				fail(w, http.StatusForbidden, "请求来源无效")
				return
			}
			if r.URL.Path != "/api/login" && !s.authenticated(r) {
				fail(w, http.StatusUnauthorized, "请登录")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "需要 JSON 请求")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil || decoder.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "JSON 请求无效")
		return false
	}
	return true
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

func revisionOf(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	tag := r.Header.Get("If-Match")
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		fail(w, http.StatusPreconditionRequired, "缺少电脑配置版本，请刷新后重试")
		return 0, false
	}
	revision, err := strconv.ParseUint(tag[1:len(tag)-1], 10, 64)
	if err != nil || revision == 0 {
		fail(w, http.StatusBadRequest, "电脑配置版本无效")
		return 0, false
	}
	return revision, true
}

func storageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errMissing):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errConflict):
		fail(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, errDuplicate), errors.Is(err, errDeviceCap):
		fail(w, http.StatusConflict, err.Error())
	default:
		log.Printf("update device list: %v", err)
		fail(w, http.StatusInternalServerError, "保存失败，请检查服务器存储")
	}
}

func (s *server) saveDevice(w http.ResponseWriter, r *http.Request) {
	var input deviceInput
	if !readJSON(w, r, &input) {
		return
	}
	input, err := normalizeDevice(input)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	var revision uint64
	status := http.StatusCreated
	if id != "" {
		var ok bool
		revision, ok = revisionOf(w, r)
		if !ok {
			return
		}
		status = http.StatusOK
	}
	s.runtimeMu.Lock()
	d, err := s.store.put(id, revision, input)
	if err == nil {
		delete(s.probes, d.ID)
	}
	s.runtimeMu.Unlock()
	if err != nil {
		storageError(w, err)
		return
	}
	respond(w, status, d)
}

func (s *server) deleteDevice(w http.ResponseWriter, r *http.Request) {
	revision, ok := revisionOf(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	s.runtimeMu.Lock()
	err := s.store.delete(id, revision)
	if err == nil {
		delete(s.probes, id)
	}
	s.runtimeMu.Unlock()
	if err != nil {
		storageError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) startScan(w http.ResponseWriter, r *http.Request) {
	switch err := s.gateway.startScan(); {
	case errors.Is(err, errGatewayOffline):
		fail(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, errScanActive):
		fail(w, http.StatusConflict, err.Error())
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}
