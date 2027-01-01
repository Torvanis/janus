package config

import (
	"strings"
	"testing"
)

func loadWith(t *testing.T, env map[string]string) (*Config, error) {
	t.Helper()
	t.Setenv("JANUS_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	for k, v := range env {
		t.Setenv(k, v)
	}
	return Load()
}

func TestMisspelledSecuritySwitchRefusesToStart(t *testing.T) {
	for _, key := range []string{"JANUS_OFFLINE", "JANUS_STIG_PROFILE", "JANUS_TLS_REQUIRE", "JANUS_TLS_SELF_SIGNED", "JANUS_TRUST_DOD_ROOTS",
		"JANUS_COOKIE_SECURE", "JANUS_UPDATE_CHECK", "JANUS_PRICE_CATALOG_REQUIRE_SIGNATURE", "JANUS_DEV_AUTH", "JANUS_DEV_AUTH_ALLOW_UNSAFE"} {
		for _, value := range []string{"enabled", "ture", "y", "t"} {
			t.Run(key+"="+value, func(t *testing.T) {
				_, err := loadWith(t, map[string]string{key: value})
				if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "true or false") {
					t.Fatalf("got %v, want a refusal that names %s and the accepted values", err, key)
				}
			})
		}
	}
	for _, value := range []string{"", " ", "true", "TRUE", " on ", "yes", "1"} {
		if _, err := loadWith(t, map[string]string{"JANUS_OFFLINE": value}); err != nil {
			t.Errorf("JANUS_OFFLINE=%q: %v", value, err)
		}
	}
}

func TestRetentionBelowOneDayRefusesToStart(t *testing.T) {
	for _, key := range []string{"JANUS_USAGE_RETENTION_DAYS", "JANUS_AUDIT_RETENTION_DAYS"} {
		for _, value := range []string{"0", "-1"} {
			t.Run(key+"="+value, func(t *testing.T) {
				if _, err := loadWith(t, map[string]string{key: value}); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("got %v, want a refusal that names %s", err, key)
				}
			})
		}
		t.Run(key+"=1", func(t *testing.T) {
			if _, err := loadWith(t, map[string]string{key: "1"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestValuesThatCannotWorkRefuseToStart(t *testing.T) {
	for key, values := range map[string]struct{ bad, good []string }{
		"JANUS_PURGE_JOB_TIME_UTC": {[]string{"2am", "24:00", "02:60", "0200", "-1"}, []string{"", "02:00", "2:30", " 23:59 "}},
		"JANUS_SMTP_PORT":          {[]string{"-5", "0", "65536"}, []string{"", "25", "587", "65535"}},
		"JANUS_MAX_RESPONSE_BYTES": {[]string{"-1", "0"}, []string{"", "1", "104857600"}},
	} {
		for _, value := range values.bad {
			if _, err := loadWith(t, map[string]string{key: value}); err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), value) {
				t.Errorf("%s=%s: got %v, want a refusal that names both", key, value, err)
			}
		}
		for _, value := range values.good {
			if _, err := loadWith(t, map[string]string{key: value}); err != nil {
				t.Errorf("%s=%q: %v", key, value, err)
			}
		}
		t.Setenv(key, "")
	}
}
