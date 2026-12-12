package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	fixtureOrigin   = "https://wol.example.test"
	fixturePassword = "test-password-for-wol"
)

type testService struct {
	*server
	handler http.Handler
	token   string
}

func newTestService(t *testing.T) *testService {
	t.Helper()
	dir := t.TempDir()
	data, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	token := randomID() + randomID()
	s := newServer(config{
		origin: fixtureOrigin, host: "wol.example.test", dir: dir, secure: true,
		password: sha256.Sum256([]byte(fixturePassword)), deviceToken: sha256.Sum256([]byte(token)),
		loginIPLimit: defaultLoginIPLimit, loginGlobalLimit: defaultLoginGlobalLimit,
	}, data)
	return &testService{s, s.routes(), token}
}

func (s *testService) request(method, path string, cookie *http.Cookie, revision uint64, value any, origin string) *httptest.ResponseRecorder {
	var body []byte
	if value != nil {
		body, _ = json.Marshal(value)
	}
	r := httptest.NewRequest(method, fixtureOrigin+path, bytes.NewReader(body))
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if revision != 0 {
		r.Header.Set("If-Match", fmt.Sprintf("%q", fmt.Sprint(revision)))
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	return w
}

func testStatus(t *testing.T, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("HTTP %d, want %d: %s", response.Code, status, response.Body.String())
	}
}

func testJSON[T any](t *testing.T, response *httptest.ResponseRecorder, status int) T {
	t.Helper()
	testStatus(t, response, status)
	var parsed T
	if err := json.Unmarshal(response.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed
}

func (s *testService) login(t *testing.T) *http.Cookie {
	t.Helper()
	response := s.request("POST", "/api/login", nil, 0, map[string]string{"password": fixturePassword}, fixtureOrigin)
	testStatus(t, response, 204)
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "__Host-wol_session" ||
		!cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie attributes")
	}
	return cookies[0]
}

func TestBrowserAccessAndRateLimit(t *testing.T) {
	s := newTestService(t)
	testStatus(t, s.request("GET", "/api/state", nil, 0, nil, ""), 401)
	testStatus(t, s.request("POST", "/api/devices", nil, 0, nil, fixtureOrigin), 401)
	testStatus(t, s.request("POST", "/api/devices/id/wake", nil, 1, nil, fixtureOrigin), 401)
	cookie := s.login(t)
	testStatus(t, s.request("POST", "/api/scan", cookie, 0, nil, "https://other.example.test"), 403)
	testStatus(t, s.request("POST", "/api/scan", cookie, 0, nil, ""), 403)
	testStatus(t, s.request("GET", "/api/state", cookie, 0, nil, ""), 200)
	testStatus(t, s.request("POST", "/api/logout", cookie, 0, nil, fixtureOrigin), 204)
	testStatus(t, s.request("GET", "/api/state", cookie, 0, nil, ""), 401)
	for i := 0; i < defaultLoginIPLimit-1; i++ {
		testStatus(t, s.request("POST", "/api/login", nil, 0, map[string]string{"password": "wrong"}, fixtureOrigin), 401)
	}
	limited := s.request("POST", "/api/login", nil, 0, map[string]string{"password": "wrong"}, fixtureOrigin)
	testStatus(t, limited, 429)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

type testView struct {
	GatewayOnline bool `json:"gateway_online"`
	Devices       []deviceView
	Scan          scanState
	History       []wakeEvent
}

func (s *testService) view(t *testing.T, cookie *http.Cookie) testView {
	t.Helper()
	return testJSON[testView](t, s.request("GET", "/api/state", cookie, 0, nil, ""), 200)
}

func (s *testService) add(t *testing.T, cookie *http.Cookie, name, mac, ip string) device {
	t.Helper()
	input := deviceInput{name, mac, ip}
	return testJSON[device](t, s.request("POST", "/api/devices", cookie, 0, input, fixtureOrigin), 201)
}

func TestSharedDeviceUpdatesAndDiskPersistence(t *testing.T) {
	s := newTestService(t)
	first, second := s.login(t), s.login(t)
	d := s.add(t, first, "办公室主机", "02-00-00-00-00-01", "192.168.2.31")
	path := "/api/devices/" + d.ID
	if state := s.view(t, second); state.GatewayOnline || len(state.Devices) != 1 ||
		state.Devices[0].MAC != "02:00:00:00:00:01" {
		t.Fatalf("unexpected shared state: %+v", state)
	}
	testStatus(t, s.request("POST", "/api/devices", second, 0, d.deviceInput, fixtureOrigin), 409)
	testStatus(t, s.request("POST", "/api/devices", second, 0, deviceInput{"非法 MAC", "ff:ff:ff:ff:ff:ff", ""}, fixtureOrigin), 400)

	statuses := make(chan int, 2)
	for i, cookie := range []*http.Cookie{first, second} {
		go func() {
			next := deviceInput{fmt.Sprintf("工作站 %d", i+1), d.MAC, d.IP}
			statuses <- s.request("PUT", path, cookie, d.Revision, next, fixtureOrigin).Code
		}()
	}
	if sum := <-statuses + <-statuses; sum != 200+412 {
		t.Fatalf("unexpected concurrent update statuses, sum %d", sum)
	}
	reopened, err := openStore(s.config.dir)
	if err != nil {
		t.Fatal(err)
	}
	persisted := reopened.devices()
	if len(persisted) != 1 || persisted[0].Revision != 2 || !strings.HasPrefix(persisted[0].Name, "工作站") {
		t.Fatalf("unexpected persisted devices: %+v", persisted)
	}
	testStatus(t, s.request("DELETE", path, second, d.Revision, nil, fixtureOrigin), 412)
	testStatus(t, s.request("DELETE", path, second, persisted[0].Revision, nil, fixtureOrigin), 204)
	reopened, err = openStore(s.config.dir)
	if err != nil || len(reopened.devices()) != 0 {
		t.Fatalf("deletion not persisted: %v", err)
	}
}

func (s *testService) socketServer(t *testing.T) (*httptest.Server, websocket.Dialer) {
	t.Helper()
	host := httptest.NewTLSServer(s.handler)
	t.Cleanup(host.Close)
	dialer := websocket.Dialer{
		TLSClientConfig:  host.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
		HandshakeTimeout: 2 * time.Second,
	}
	return host, dialer
}

func (s *testService) connect(t *testing.T, host *httptest.Server, dialer websocket.Dialer) *websocket.Conn {
	t.Helper()
	headers := http.Header{"Host": {s.config.host + ":443"}, "Authorization": {"Bearer " + s.token}}
	ws, res, err := dialer.Dial(strings.Replace(host.URL, "https://", "wss://", 1)+"/ws", headers)
	if err != nil {
		t.Fatalf("gateway handshake: %v (%v)", err, res)
	}
	t.Cleanup(func() { ws.Close() })
	command := readCommand(t, ws, "ready")
	if command.ID != "" {
		t.Fatal("unexpected ready ID")
	}
	waitFor(t, func() bool {
		online, _, _ := s.gateway.snapshot()
		return online
	})
	return ws
}

func readCommand(t *testing.T, ws *websocket.Conn, op string) gatewayCommand {
	t.Helper()
	if err := ws.SetReadDeadline(time.Now().Add(7 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var command gatewayCommand
	if err := ws.ReadJSON(&command); err != nil || command.Op != op {
		t.Fatalf("read %s: got %+v, error %v", op, command, err)
	}
	return command
}

func sendMessage(t *testing.T, ws *websocket.Conn, message gatewayMessage) {
	t.Helper()
	if err := ws.WriteJSON(message); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("state didn't update")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGatewayAuthenticationWakeScanAndReplacement(t *testing.T) {
	s := newTestService(t)
	cookie := s.login(t)
	d := s.add(t, cookie, "办公室主机", "02:00:00:00:00:02", "")
	path := "/api/devices/" + d.ID + "/wake"
	testStatus(t, s.request("POST", path, cookie, d.Revision, nil, fixtureOrigin), 503)
	host, dialer := s.socketServer(t)
	url := strings.Replace(host.URL, "https://", "wss://", 1) + "/ws"
	for _, tc := range []struct {
		headers http.Header
		status  int
	}{
		{http.Header{"Host": {s.config.host}, "Cookie": {cookie.Name + "=" + cookie.Value}}, 401},
		{http.Header{"Host": {s.config.host}, "Authorization": {"Bearer " + s.token}, "Origin": {fixtureOrigin}}, 403},
	} {
		conn, res, err := dialer.Dial(url, tc.headers)
		if conn != nil {
			conn.Close()
		}
		if res != nil {
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		if err == nil || res == nil || res.StatusCode != tc.status {
			t.Fatalf("unexpected gateway handshake status: %v (%v)", err, res)
		}
	}

	ws := s.connect(t, host, dialer)
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finished <- s.request("POST", path, cookie, d.Revision, nil, fixtureOrigin)
	}()
	command := readCommand(t, ws, "wake")
	if command.MAC != d.MAC || len(command.ID) != 32 ||
		time.Until(time.UnixMilli(command.ExpiresAt)) <= 0 {
		t.Fatalf("invalid wake command: %+v", command)
	}
	testStatus(t, s.request("POST", path, cookie, d.Revision, nil, fixtureOrigin), 429)
	sendMessage(t, ws, gatewayMessage{Op: "result", ID: randomID(), Outcome: "failed"})
	sendMessage(t, ws, gatewayMessage{Op: "result", ID: command.ID, Outcome: "sent"})
	response := testJSON[map[string]string](t, <-finished, 200)
	view := s.view(t, cookie)
	if response["result"] != "sent" || view.Devices[0].Status != "unknown" ||
		len(view.History) != 2 || view.History[0].Result != "sent" || !view.GatewayOnline {
		t.Fatalf("wake acknowledgement changed reachability or history: %+v", view)
	}

	testStatus(t, s.request("POST", "/api/scan", cookie, 0, nil, fixtureOrigin), 202)
	scan := readCommand(t, ws, "scan")
	testStatus(t, s.request("POST", "/api/scan", cookie, 0, nil, fixtureOrigin), 409)
	sendMessage(t, ws, gatewayMessage{Op: "scan_status", ID: randomID(), Outcome: "done"})
	item := deviceInput{MAC: "02:00:00:00:00:03", IP: "192.168.5.100"}
	sendMessage(t, ws, gatewayMessage{Op: "scan_status", ID: scan.ID, Progress: 55, Devices: []deviceInput{item}})
	item.Name = "工作站"
	sendMessage(t, ws, gatewayMessage{Op: "scan_status", ID: scan.ID, Progress: 100, Outcome: "done", Devices: []deviceInput{item}})
	waitFor(t, func() bool {
		_, _, state := s.gateway.snapshot()
		return state.Status == "done"
	})
	if state := s.view(t, cookie).Scan; len(state.Devices) != 1 || state.Devices[0] != item {
		t.Fatalf("unexpected scan results: %+v", state)
	}

	_, completedGeneration, _ := s.gateway.snapshot()
	ws = s.connect(t, host, dialer)
	waitFor(t, func() bool {
		online, generation, _ := s.gateway.snapshot()
		return online && generation > completedGeneration
	})
	if scan := s.view(t, cookie).Scan; scan.Status != "idle" || scan.Progress != 0 || len(scan.Devices) != 0 {
		t.Fatalf("completed scan survived gateway replacement: %+v", scan)
	}

	testStatus(t, s.request("POST", "/api/scan", cookie, 0, nil, fixtureOrigin), 202)
	pending := readCommand(t, ws, "scan")
	sendMessage(t, ws, gatewayMessage{Op: "scan_status", ID: pending.ID, Progress: 55, Devices: []deviceInput{item}})
	waitFor(t, func() bool { return len(s.view(t, cookie).Scan.Devices) == 1 })
	_, originalGeneration, _ := s.gateway.snapshot()
	replacement := s.connect(t, host, dialer)
	waitFor(t, func() bool {
		online, generation, scan := s.gateway.snapshot()
		return online && generation > originalGeneration && scan.Status == "interrupted"
	})
	if scan := s.view(t, cookie).Scan; scan.Progress != 0 || len(scan.Devices) != 0 {
		t.Fatalf("partial scan survived gateway replacement: %+v", scan)
	}
	ws.Close()
	replacement.Close()
	waitFor(t, func() bool {
		online, _, _ := s.gateway.snapshot()
		return !online
	})
	if state := s.view(t, cookie); state.GatewayOnline || len(state.Devices) != 1 {
		t.Fatalf("unexpected state after disconnect: %+v", state)
	}
}

func TestWakeTriggersFreshReachabilityProbe(t *testing.T) {
	s := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.pollDevices(ctx)
	cookie := s.login(t)
	d := s.add(t, cookie, "工作站", "02:00:00:00:00:04", "192.168.5.27")
	host, dialer := s.socketServer(t)
	ws := s.connect(t, host, dialer)

	check := readCommand(t, ws, "probe")
	if check.MAC != d.MAC || check.IP != d.IP {
		t.Fatalf("probe targets the wrong device: %+v", check)
	}
	sendMessage(t, ws, gatewayMessage{Op: "result", ID: check.ID, Outcome: "no_response"})
	waitFor(t, func() bool { return s.view(t, cookie).Devices[0].Status == "no_response" })

	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finished <- s.request("POST", "/api/devices/"+d.ID+"/wake", cookie, d.Revision, nil, fixtureOrigin)
	}()
	wake := readCommand(t, ws, "wake")
	sendMessage(t, ws, gatewayMessage{Op: "result", ID: wake.ID, Outcome: "sent"})
	testStatus(t, <-finished, 200)
	if status := s.view(t, cookie).Devices[0].Status; status != "no_response" {
		t.Fatalf("wake acknowledgement changed online status to %s", status)
	}
	check = readCommand(t, ws, "probe")
	sendMessage(t, ws, gatewayMessage{Op: "result", ID: check.ID, Outcome: "online"})
	waitFor(t, func() bool { return s.view(t, cookie).Devices[0].Status == "online" })
}

func TestHistoryBounds(t *testing.T) {
	now := time.Now()
	record := wakeEvent{At: now, Name: "工作站", Result: "sent"}
	history := []wakeEvent{{At: now.Add(-historyTTL), Name: "expired"}}
	for i := 0; i < maxHistory+1; i++ {
		history = append(history, record)
	}
	if actual := retainedHistory(history, now); len(actual) != maxHistory || actual[0] != record {
		t.Fatalf("incorrect history retention, count %d", len(actual))
	}
	if actual := retainedHistory(history[:2], now); len(actual) != 1 || actual[0] != record {
		t.Fatalf("expired entry wasn't removed: %+v", actual)
	}
}

func TestDisconnectedWakeIsUnconfirmed(t *testing.T) {
	s := newTestService(t)
	cookie := s.login(t)
	d := s.add(t, cookie, "实验室电脑", "02:00:00:00:00:05", "")
	host, dialer := s.socketServer(t)
	ws := s.connect(t, host, dialer)

	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finished <- s.request("POST", "/api/devices/"+d.ID+"/wake", cookie, d.Revision, nil, fixtureOrigin)
	}()
	readCommand(t, ws, "wake")
	ws.Close()
	testStatus(t, <-finished, 504)
	if state := s.view(t, cookie); state.GatewayOnline || state.Devices[0].Waking ||
		len(state.History) != 1 || state.History[0].Result != "unconfirmed" {
		t.Fatalf("unexpected wake state after losing gateway: %+v", state)
	}

	replacement := s.connect(t, host, dialer)
	replacement.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := replacement.ReadMessage(); err == nil {
		t.Fatal("unexpected replay after reconnection")
	}
}

func TestProvisionPageUsesLocalSerial(t *testing.T) {
	s := newTestService(t)
	page := s.request(http.MethodGet, "/provision", nil, 0, nil, "")
	testStatus(t, page, http.StatusOK)
	policy := page.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "connect-src 'none'") || !strings.Contains(policy, "form-action 'none'") {
		t.Fatalf("unexpected provisioning CSP: %s", policy)
	}
	if !strings.Contains(page.Body.String(), `src="/provision.js"`) {
		t.Fatal("provisioning page does not load its embedded script")
	}
	script := s.request(http.MethodGet, "/provision.js", nil, 0, nil, "")
	testStatus(t, script, http.StatusOK)
	testStatus(t, s.request(http.MethodPost, "/provision", nil, 0, nil, ""), http.StatusMethodNotAllowed)
}

func TestFlashPageUsesDirectDownloads(t *testing.T) {
	service := newTestService(t)
	page := service.request("GET", "/flash", nil, 0, nil, "")
	testStatus(t, page, http.StatusOK)
	policy := page.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "form-action 'none'") ||
		!strings.Contains(policy, "connect-src https://api.github.com/repos/qaq112233/esp32-wol/releases") {
		t.Fatalf("unexpected flash policy: %s", policy)
	}
	if !strings.Contains(page.Body.String(), `href="https://github.com/qaq112233/esp32-wol/releases"`) {
		t.Fatal("missing fallback download link")
	}
	testStatus(t, service.request("POST", "/flash", nil, 0, nil, ""), http.StatusMethodNotAllowed)
	testStatus(t, service.request("GET", "/flash.js", nil, 0, nil, ""), http.StatusOK)
	script := service.request("GET", "/esptool.js", nil, 0, nil, "")
	testStatus(t, script, http.StatusOK)
	if script.Header().Get("Content-Encoding") != "gzip" ||
		!strings.HasPrefix(script.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("unexpected esptool headers: %v", script.Header())
	}
	reader, err := gzip.NewReader(script.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	code, err := io.ReadAll(reader)
	if err != nil || !bytes.Contains(code, []byte("ESPLoader")) {
		t.Fatalf("invalid esptool bundle: %v", err)
	}
}
