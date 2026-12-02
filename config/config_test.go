package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseValidConfig(t *testing.T) {
	tmpDir := t.TempDir()
	sshKeyPath := filepath.Join(tmpDir, "id_ed25519.pub")
	if err := os.WriteFile(sshKeyPath, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey user@host\n"), 0o600); err != nil {
		t.Fatalf("write ssh key: %v", err)
	}

	raw := fmt.Sprintf(`{
  "telegram": {
    "token": "123456:ABC-DEF",
    "allowed_user_ids": [111222333],
    "proxy_url": "socks5://127.0.0.1:1080"
  },
  "database": {
    "path": %q
  },
  "timezone": "Asia/Shanghai",
  "log_level": "DEBUG",
  "profiles": {
    "sg": {
      "config_file": "~/.oci/config",
      "default_ssh_authorized_keys": %q
    },
    "tokyo": {
      "tenancy_ocid": "ocid1.tenancy.oc1..aaaa",
      "user_ocid": "ocid1.user.oc1..bbbb",
      "fingerprint": "aa:bb:cc",
      "region": "ap-tokyo-1",
      "private_key_path": %q,
      "default_ssh_authorized_keys": "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQCtest user@host"
    }
  }
}`, filepath.Join(tmpDir, "test.db"), sshKeyPath, filepath.Join(tmpDir, "oci.pem"))

	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Telegram.Token != "123456:ABC-DEF" {
		t.Fatalf("unexpected token: %q", cfg.Telegram.Token)
	}
	if cfg.Location().String() != "Asia/Shanghai" {
		t.Fatalf("unexpected location: %s", cfg.Location())
	}
	if cfg.SlogLevel() != slog.LevelDebug {
		t.Fatalf("unexpected slog level: %v", cfg.SlogLevel())
	}

	sg := cfg.Profiles["sg"]
	if sg.ProfileName != "DEFAULT" {
		t.Fatalf("expected default profile_name DEFAULT, got %q", sg.ProfileName)
	}
	if strings.HasPrefix(sg.ConfigFile, "~") {
		t.Fatalf("expected expanded config_file, got %q", sg.ConfigFile)
	}
	if !strings.HasPrefix(sg.DefaultSSHAuthorizedKeys, "ssh-ed25519 ") {
		t.Fatalf("expected ssh key loaded from file, got %q", sg.DefaultSSHAuthorizedKeys)
	}

	tokyo := cfg.Profiles["tokyo"]
	if tokyo.CompartmentOCID != tokyo.TenancyOCID {
		t.Fatalf("expected compartment_ocid to default to tenancy_ocid, got %q", tokyo.CompartmentOCID)
	}
	if !strings.HasPrefix(tokyo.DefaultSSHAuthorizedKeys, "ssh-rsa ") {
		t.Fatalf("expected inline ssh key preserved, got %q", tokyo.DefaultSSHAuthorizedKeys)
	}
}

func TestParseDefaults(t *testing.T) {
	raw := `{
  "telegram": {
    "token": "tok",
    "allowed_user_ids": [42]
  },
  "profiles": {
    "main": {
      "config_file": "/etc/oci/config"
    }
  }
}`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Database.Path != "./autora.db" {
		t.Fatalf("expected default db path ./autora.db, got %q", cfg.Database.Path)
	}
	if cfg.Timezone != "Local" {
		t.Fatalf("expected default timezone Local, got %q", cfg.Timezone)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("expected default log_level info, got %q", cfg.LogLevel)
	}
}

func TestParseValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "invalid json",
			raw:  `{not valid json`,
		},
		{
			name: "missing token",
			raw: `{
  "telegram": {"allowed_user_ids": [1]},
  "profiles": {"p1": {"config_file": "/tmp/oci"}}
}`,
		},
		{
			name: "empty allowed_user_ids",
			raw: `{
  "telegram": {"token": "tok"},
  "profiles": {"p1": {"config_file": "/tmp/oci"}}
}`,
		},
		{
			name: "invalid proxy scheme",
			raw: `{
  "telegram": {"token": "tok", "allowed_user_ids": [1], "proxy_url": "ftp://127.0.0.1:21"},
  "profiles": {"p1": {"config_file": "/tmp/oci"}}
}`,
		},
		{
			name: "invalid timezone",
			raw: `{
  "telegram": {"token": "tok", "allowed_user_ids": [1]},
  "timezone": "Mars/Olympus",
  "profiles": {"p1": {"config_file": "/tmp/oci"}}
}`,
		},
		{
			name: "invalid log level",
			raw: `{
  "telegram": {"token": "tok", "allowed_user_ids": [1]},
  "log_level": "trace",
  "profiles": {"p1": {"config_file": "/tmp/oci"}}
}`,
		},
		{
			name: "no profiles",
			raw: `{
  "telegram": {"token": "tok", "allowed_user_ids": [1]}
}`,
		},
		{
			name: "incomplete inline profile",
			raw: `{
  "telegram": {"token": "tok", "allowed_user_ids": [1]},
  "profiles": {"p1": {"tenancy_ocid": "ocid1.tenancy..."}}
}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
