package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

const (
	sessionTTL  = 12 * time.Hour
	maxSessions = 128
	loginWindow = 5 * time.Minute
)

type loginAttempts struct {
	count int
	until time.Time
}

type auth struct {
	mu         sync.Mutex
	sessions   map[[32]byte]time.Time
	attempts   map[netip.Addr]loginAttempts
	limitUntil time.Time
	total      int
	sweepAt    time.Time
}

func newAuth() *auth {
	return &auth{
		sessions: make(map[[32]byte]time.Time),
		attempts: make(map[netip.Addr]loginAttempts),
	}
}

func (a *auth) allowLogin(ip netip.Addr, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !now.Before(a.sweepAt) {
		for addr, entry := range a.attempts {
			if !now.Before(entry.until) {
				delete(a.attempts, addr)
			}
		}
		a.sweepAt = now.Add(time.Minute)
	}
	if !now.Before(a.limitUntil) {
		a.limitUntil, a.total = now.Add(time.Minute), 0
	}
	if a.total >= 40 {
		return false
	}
	entry := a.attempts[ip]
	if !now.Before(entry.until) {
		entry = loginAttempts{until: now.Add(loginWindow)}
	}
	if entry.count >= 8 {
		return false
	}
	entry.count++
	a.total++
	a.attempts[ip] = entry
	return true
}

func (s *server) clientIP(r *http.Request) netip.Addr {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	peer, _ := netip.ParseAddr(host)
	peer = peer.Unmap()
	if peer.IsValid() && peer == s.config.trustedProxy {
		if addr, err := netip.ParseAddr(r.Header.Get("X-Real-IP")); err == nil && addr.Zone() == "" {
			return addr.Unmap()
		}
	}
	return peer
}

func (s *server) cookie(token string, maxAge int) *http.Cookie {
	name := "__Host-wol_session"
	if !s.config.secure {
		name = "wol_local_session"
	}
	return &http.Cookie{
		Name: name, Value: token, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.config.secure, SameSite: http.SameSiteStrictMode,
	}
}

func (a *auth) issue(now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var oldest [32]byte
	var oldestTime time.Time
	for key, expiration := range a.sessions {
		if !now.Before(expiration) {
			delete(a.sessions, key)
		} else if oldestTime.IsZero() || expiration.Before(oldestTime) {
			oldest, oldestTime = key, expiration
		}
	}
	if len(a.sessions) >= maxSessions {
		delete(a.sessions, oldest)
	}
	token := randomID() + randomID()
	a.sessions[sha256.Sum256([]byte(token))] = now.Add(sessionTTL)
	return token
}

func (s *server) sessionKey(r *http.Request) [32]byte {
	cookie, err := r.Cookie(s.cookie("", 0).Name)
	if err != nil || len(cookie.Value) != 64 {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(cookie.Value))
}

func (s *server) authenticated(r *http.Request) bool {
	key := s.sessionKey(r)
	s.auth.mu.Lock()
	defer s.auth.mu.Unlock()
	exp, found := s.auth.sessions[key]
	if !found || !time.Now().Before(exp) {
		delete(s.auth.sessions, key)
		return false
	}
	return true
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	if !s.auth.allowLogin(s.clientIP(r), time.Now()) {
		w.Header().Set("Retry-After", "300")
		fail(w, http.StatusTooManyRequests, "登录尝试过多，请稍后再试")
		return
	}
	var input struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	got := sha256.Sum256([]byte(input.Password))
	if subtle.ConstantTimeCompare(got[:], s.config.password[:]) != 1 {
		fail(w, http.StatusUnauthorized, "共享密码错误")
		return
	}
	if r.Header.Get("Cookie") != "" {
		s.revoke(r)
	}
	http.SetCookie(w, s.cookie(s.auth.issue(time.Now()), int(sessionTTL.Seconds())))
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) revoke(r *http.Request) {
	key := s.sessionKey(r)
	s.auth.mu.Lock()
	defer s.auth.mu.Unlock()
	delete(s.auth.sessions, key)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	s.revoke(r)
	http.SetCookie(w, s.cookie("", -1))
	w.WriteHeader(http.StatusNoContent)
}
