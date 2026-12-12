package main

import (
	"strings"
	"testing"
)

func setConfigTestEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"WOL_PUBLIC_ORIGIN", "WOL_LISTEN", "WOL_DATA_DIR", "WOL_PASSWORD",
		"WOL_DEVICE_TOKEN", "WOL_TRUSTED_PROXY", "WOL_LOGIN_IP_LIMIT", "WOL_LOGIN_GLOBAL_LIMIT"} {
		t.Setenv(name, "")
	}
	t.Setenv("WOL_PUBLIC_ORIGIN", "https://wol.example.test")
	t.Setenv("WOL_PASSWORD", "p@ssword")
	t.Setenv("WOL_DEVICE_TOKEN", "Token-._~1234567")
}

func TestCredentialConfig(t *testing.T) {
	setConfigTestEnv(t)
	for _, tc := range []struct {
		name, password, token, wantError string
	}{
		{"new minimums", "p@ssword", "Token-._~1234567", ""},
		{"old token", "p@ssword", strings.Repeat("ab", 32), ""},
		{"unicode password", "密码测试示例文字", "Token-._~1234567", ""},
		{"maximum password", strings.Repeat("a", 256), "Token-._~1234567", ""},
		{"maximum token", "p@ssword", strings.Repeat("Z", 64), ""},
		{"short password", "1234567", "Token-._~1234567", "WOL_PASSWORD"},
		{"long password", strings.Repeat("a", 257), "Token-._~1234567", "WOL_PASSWORD"},
		{"surrounding whitespace", " p@ssword", "Token-._~1234567", "WOL_PASSWORD"},
		{"short token", "p@ssword", strings.Repeat("x", 15), "WOL_DEVICE_TOKEN"},
		{"long token", "p@ssword", strings.Repeat("x", 65), "WOL_DEVICE_TOKEN"},
		{"space in token", "p@ssword", "Token 1234567890", "WOL_DEVICE_TOKEN"},
		{"header control", "p@ssword", "Token1234567890\r\n", "WOL_DEVICE_TOKEN"},
		{"non ASCII", "p@ssword", "Token1234567890字", "WOL_DEVICE_TOKEN"},
		{"non URL-safe", "p@ssword", "Token1234567890+", "WOL_DEVICE_TOKEN"},
		{"same credentials", "Token-._~1234567", "Token-._~1234567", "WOL_DEVICE_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WOL_PASSWORD", tc.password)
			t.Setenv("WOL_DEVICE_TOKEN", tc.token)
			_, err := loadConfig()
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %s error, got %v", tc.wantError, err)
			}
		})
	}
}

func TestLoginLimitConfig(t *testing.T) {
	setConfigTestEnv(t)
	for _, tc := range []struct {
		name, ip, global, wantError string
		wantIP, wantGlobal int
	}{
		{"defaults", "", "", "", 30, 0},
		{"custom", "90", "120", "", 90, 120},
		{"disabled", "0", "0", "", 0, 0},
		{"only global", "0", "40", "", 0, 40},
		{"negative IP", "-1", "", "WOL_LOGIN_IP_LIMIT", 0, 0},
		{"invalid global", "", "abc", "WOL_LOGIN_GLOBAL_LIMIT", 0, 0},
		{"overflow", "99999999999999999999999", "", "WOL_LOGIN_IP_LIMIT", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WOL_LOGIN_IP_LIMIT", tc.ip)
			t.Setenv("WOL_LOGIN_GLOBAL_LIMIT", tc.global)
			cfg, err := loadConfig()
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %s error, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.loginIPLimit != tc.wantIP || cfg.loginGlobalLimit != tc.wantGlobal {
				t.Fatalf("limits = %d, %d; want %d, %d", cfg.loginIPLimit, cfg.loginGlobalLimit, tc.wantIP, tc.wantGlobal)
			}
		})
	}
}
