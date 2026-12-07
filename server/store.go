package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxDevices = 64
	maxHistory = 200
	historyTTL = 30 * 24 * time.Hour
)

var (
	errMissing   = errors.New("找不到这台电脑")
	errConflict  = errors.New("电脑配置已更新，请刷新后重试")
	errDuplicate = errors.New("这个 MAC 地址已经添加")
	errDeviceCap = errors.New("最多可保存 64 台电脑")
)

type deviceInput struct {
	Name string `json:"name"`
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
}

type device struct {
	deviceInput
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
}

type wakeEvent struct {
	At     time.Time `json:"at"`
	Name   string    `json:"name"`
	Result string    `json:"result"`
}

type diskState struct {
	Devices []device    `json:"devices"`
	History []wakeEvent `json:"history"`
}

type store struct {
	mu    sync.Mutex
	path  string
	state diskState
}

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &store{path: filepath.Join(dir, "state.json")}
	info, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		err := s.commit(diskState{Devices: []device{}, History: []wakeEvent{}})
		return s, err
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("invalid state.json size or type")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("read state.json: %w", err)
	}
	if s.state.Devices == nil || len(s.state.Devices) > maxDevices {
		return nil, errors.New("invalid device list in state.json")
	}
	ids, macs := make(map[string]bool), make(map[string]bool)
	for i, d := range s.state.Devices {
		decodedID, idErr := hex.DecodeString(d.ID)
		input, inputErr := normalizeDevice(d.deviceInput)
		if idErr != nil || len(decodedID) != 16 || d.Revision == 0 || inputErr != nil ||
			ids[d.ID] || macs[input.MAC] {
			return nil, errors.New("invalid or duplicate device in state.json")
		}
		s.state.Devices[i].deviceInput = input
		ids[d.ID], macs[input.MAC] = true, true
	}
	return s, s.pruneHistory(time.Now())
}

// Caller holds the store lock. Write to the same filesystem and publish with rename.
func (s *store) commit(next diskState) error {
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	encodeErr := json.NewEncoder(f).Encode(next)
	if encodeErr == nil {
		encodeErr = f.Sync()
	}
	if err := errors.Join(encodeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.state = next
	if err := dir.Sync(); err != nil {
		log.Printf("sync state directory: %v", err)
	}
	return nil
}

func normalizeMAC(value string) (string, bool) {
	mac, err := net.ParseMAC(strings.TrimSpace(value))
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
		return "", false
	}
	return strings.ToUpper(mac.String()), true
}

func parseIPv4(value string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(strings.TrimSpace(value))
	return ip, err == nil && ip.Is4() && ip.IsGlobalUnicast() && !ip.IsLoopback()
}

func normalizeDevice(input deviceInput) (deviceInput, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.IP = strings.TrimSpace(input.IP)
	if input.Name == "" || utf8.RuneCountInString(input.Name) > 48 ||
		strings.ContainsFunc(input.Name, unicode.IsControl) {
		return deviceInput{}, errors.New("请输入 1 至 48 个字符的电脑名称")
	}
	var ok bool
	if input.MAC, ok = normalizeMAC(input.MAC); !ok {
		return deviceInput{}, errors.New("请输入有效的单播 MAC 地址")
	}
	if input.IP != "" {
		ip, ok := parseIPv4(input.IP)
		if !ok {
			return deviceInput{}, errors.New("请输入有效的 IPv4 地址，或留空")
		}
		input.IP = ip.String()
	}
	return input, nil
}

func (s *store) devices() []device {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.state.Devices)
}

func (s *store) find(id string, revision uint64) (device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.state.Devices {
		if d.ID == id {
			if d.Revision != revision {
				return device{}, errConflict
			}
			return d, nil
		}
	}
	return device{}, errMissing
}

func (s *store) put(id string, revision uint64, input deviceInput) (device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	next.Devices = slices.Clone(next.Devices)
	index := -1
	for i, d := range next.Devices {
		if d.ID == id {
			index = i
		} else if d.MAC == input.MAC {
			return device{}, errDuplicate
		}
	}
	result := device{deviceInput: input, ID: id, Revision: revision + 1}
	if id == "" {
		if len(next.Devices) >= maxDevices {
			return device{}, errDeviceCap
		}
		result.ID = randomID()
		next.Devices = append(next.Devices, result)
	} else {
		if index < 0 {
			return device{}, errMissing
		}
		if next.Devices[index].Revision != revision {
			return device{}, errConflict
		}
		next.Devices[index] = result
	}
	return result, s.commit(next)
}

func (s *store) delete(id string, revision uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, d := range s.state.Devices {
		if d.ID == id {
			if d.Revision != revision {
				return errConflict
			}
			next := s.state
			next.Devices = slices.Delete(slices.Clone(next.Devices), i, i+1)
			return s.commit(next)
		}
	}
	return errMissing
}

func retainedHistory(history []wakeEvent, at time.Time) []wakeEvent {
	cutoff := at.Add(-historyTTL)
	kept := make([]wakeEvent, 0, min(len(history), maxHistory))
	for _, entry := range history {
		if entry.At.After(cutoff) {
			kept = append(kept, entry)
		}
	}
	if len(kept) > maxHistory {
		kept = slices.Clone(kept[len(kept)-maxHistory:])
	}
	return kept
}

func (s *store) history(now time.Time) []wakeEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := retainedHistory(s.state.History, now)
	slices.Reverse(history)
	return history
}

func (s *store) pruneHistory(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	next.History = retainedHistory(next.History, now)
	if len(next.History) == len(s.state.History) {
		return nil
	}
	return s.commit(next)
}

func (s *store) recordWake(name, result string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	next := s.state
	history := append(retainedHistory(next.History, now), wakeEvent{now, name, result})
	if len(history) > maxHistory {
		history = history[1:]
	}
	next.History = history
	if err := s.commit(next); err != nil {
		log.Printf("save wake history: %v", err)
	}
}

func randomID() string {
	var data [16]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}
