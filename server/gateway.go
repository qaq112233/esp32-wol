package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

var (
	errGatewayOffline = errors.New("ESP32 网关离线")
	errUnconfirmed    = errors.New("网关未确认结果，请查看电脑状态")
	errScanActive     = errors.New("已有扫描正在进行")
)

const (
	gatewayHeartbeat = 35 * time.Second
	wakeDeadline     = 5 * time.Second
	probeDeadline    = 2500 * time.Millisecond
	scanDeadline     = 30 * time.Second
)

type gatewayCommand struct {
	Op        string `json:"op"`
	ID        string `json:"id"`
	ExpiresAt int64  `json:"expires_at"`
	MAC       string `json:"mac,omitempty"`
	IP        string `json:"ip,omitempty"`
}

type gatewayMessage struct {
	Op       string        `json:"op"`
	ID       string        `json:"id"`
	Outcome  string        `json:"outcome"`
	Progress int           `json:"progress"`
	Devices  []deviceInput `json:"devices"`
}

type gatewayWaiter struct {
	reply    chan gatewayMessage
	deadline time.Time
}

type gatewayPeer struct {
	conn      *websocket.Conn
	writeMu   sync.Mutex
	closeOnce sync.Once
	done      chan struct{}
	waiters   map[string]gatewayWaiter // guarded by gateway.mu
}

func (p *gatewayPeer) send(message any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := p.conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	return p.conn.WriteJSON(message)
}

func (p *gatewayPeer) stop() {
	p.closeOnce.Do(func() {
		p.conn.Close()
		close(p.done)
	})
}

type scanState struct {
	Status   string        `json:"status"`
	Progress int           `json:"progress"`
	Devices  []deviceInput `json:"devices"`
}

type gateway struct {
	mu         sync.Mutex
	peer       *gatewayPeer
	generation uint64
	scan       scanState
	scanID     string
	scanUntil  time.Time
}

func (g *gateway) snapshot() (bool, uint64, scanState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.scan.Status == "scanning" && !time.Now().Before(g.scanUntil) {
		g.scan.Status = "interrupted"
	}
	scan := g.scan
	// Copy while the gateway is still allowed to update names in its own slice.
	scan.Devices = append([]deviceInput{}, scan.Devices...)
	if scan.Status == "" {
		scan.Status = "idle"
	}
	return g.peer != nil, g.generation, scan
}

func (g *gateway) resetScan() {
	status := "idle"
	if g.scan.Status == "scanning" {
		status = "interrupted"
	}
	g.scan = scanState{Status: status}
	g.scanID = ""
	g.scanUntil = time.Time{}
}

func (g *gateway) attach(peer *gatewayPeer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.peer != nil {
		g.peer.stop()
	}
	g.resetScan()
	g.peer = peer
	g.generation++
}

func (g *gateway) detach(peer *gatewayPeer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	peer.stop()
	if g.peer == peer {
		g.peer = nil
		g.resetScan()
	}
}

func (g *gateway) receive(peer *gatewayPeer, m gatewayMessage) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if peer != g.peer {
		return
	}
	now := time.Now()
	switch m.Op {
	case "result":
		waiter, found := peer.waiters[m.ID]
		if found && now.Before(waiter.deadline) {
			delete(peer.waiters, m.ID)
			waiter.reply <- m
		}
	case "scan_status":
		if m.ID != g.scanID || g.scan.Status != "scanning" || !now.Before(g.scanUntil) ||
			m.Progress < g.scan.Progress || m.Progress > 100 || len(m.Devices) > 10 {
			return
		}
		g.scan.Progress = m.Progress
		for _, input := range m.Devices {
			input.MAC, _ = normalizeMAC(input.MAC)
			ip, validIP := parseIPv4(input.IP)
			if input.MAC == "" || !validIP {
				continue
			}
			input.IP = ip.String()
			input.Name = strings.TrimSpace(input.Name)
			if utf8.RuneCountInString(input.Name) > 48 || strings.ContainsFunc(input.Name, unicode.IsControl) {
				input.Name = ""
			}
			added := false
			for i, known := range g.scan.Devices {
				if known.MAC == input.MAC {
					if input.Name != "" {
						g.scan.Devices[i].Name = input.Name
					}
					added = true
					break
				}
			}
			if !added && len(g.scan.Devices) < maxDevices {
				g.scan.Devices = append(g.scan.Devices, input)
			}
		}
		switch m.Outcome {
		case "done":
			g.scan.Status, g.scan.Progress = "done", 100
		case "failed":
			g.scan.Status = "interrupted"
		}
	}
}

func (g *gateway) call(ctx context.Context, op string, d device, ttl time.Duration) (string, uint64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, errUnconfirmed
	}
	deadline := time.Now().Add(ttl)
	command := gatewayCommand{op, randomID(), deadline.UnixMilli(), d.MAC, d.IP}
	reply := make(chan gatewayMessage, 1)

	g.mu.Lock()
	peer, generation := g.peer, g.generation
	if peer == nil {
		g.mu.Unlock()
		return "", generation, errGatewayOffline
	}
	if len(peer.waiters) >= 16 {
		g.mu.Unlock()
		return "", generation, errUnconfirmed
	}
	peer.waiters[command.ID] = gatewayWaiter{reply, deadline}
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(peer.waiters, command.ID)
		g.mu.Unlock()
	}()
	if err := peer.send(command); err != nil {
		g.detach(peer)
		return "", generation, errUnconfirmed
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	select {
	case answer := <-reply:
		return answer.Outcome, generation, nil
	case <-peer.done:
		select {
		case answer := <-reply:
			return answer.Outcome, generation, nil
		default:
			return "", generation, errUnconfirmed
		}
	case <-ctx.Done():
		return "", generation, errUnconfirmed
	}
}

func (g *gateway) startScan() error {
	g.mu.Lock()
	peer := g.peer
	if peer == nil {
		g.mu.Unlock()
		return errGatewayOffline
	}
	now := time.Now()
	if g.scan.Status == "scanning" && now.Before(g.scanUntil) {
		g.mu.Unlock()
		return errScanActive
	}
	g.scanID, g.scanUntil = randomID(), now.Add(scanDeadline)
	g.scan = scanState{Status: "scanning", Devices: []deviceInput{}}
	command := gatewayCommand{Op: "scan", ID: g.scanID, ExpiresAt: now.Add(wakeDeadline).UnixMilli()}
	g.mu.Unlock()

	if err := peer.send(command); err != nil {
		g.detach(peer)
		return errGatewayOffline
	}
	return nil
}

var upgrader = websocket.Upgrader{
	HandshakeTimeout: 3 * time.Second,
	CheckOrigin: func(r *http.Request) bool {
		return len(r.Header.Values("Origin")) == 0
	},
}

func (s *server) connectGateway(w http.ResponseWriter, r *http.Request) {
	header := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(header, "Bearer ")
	got := sha256.Sum256([]byte(token))
	if !ok || subtle.ConstantTimeCompare(got[:], s.config.deviceToken[:]) != 1 {
		fail(w, http.StatusUnauthorized, "设备认证失败")
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	peer := &gatewayPeer{conn: conn, done: make(chan struct{}), waiters: make(map[string]gatewayWaiter)}
	defer s.gateway.detach(peer)
	conn.SetReadLimit(4096)
	conn.SetReadDeadline(time.Now().Add(gatewayHeartbeat))
	defaultPing := conn.PingHandler()
	conn.SetPingHandler(func(payload string) error {
		conn.SetReadDeadline(time.Now().Add(gatewayHeartbeat))
		return defaultPing(payload)
	})
	if err := peer.send(map[string]string{"op": "ready"}); err != nil {
		return
	}
	s.gateway.attach(peer)
	for {
		var message gatewayMessage
		if err := conn.ReadJSON(&message); err != nil {
			return
		}
		conn.SetReadDeadline(time.Now().Add(gatewayHeartbeat))
		s.gateway.receive(peer, message)
	}
}
