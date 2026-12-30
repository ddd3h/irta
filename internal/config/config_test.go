package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, body string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLoadDefaults(t *testing.T) {
	c, err := load(t, "[site]\nbase_url = \"https://irta.example.com/\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Site.BaseURL != "https://irta.example.com" || !c.SecureCookies() || c.Storage.MaxUploadMB != 50 {
		t.Errorf("unexpected config: %+v", c)
	}
}

func TestRejectUnsafe(t *testing.T) {
	t.Setenv("IRTA_SSO_SECRET", "s3cret-value")
	t.Setenv("IRTA_MATTERMOST_WEBHOOK_URL", "ftp://hooks.invalid/s3cret-value")
	base := "[site]\nbase_url = \"https://irta.example.com\"\n"
	cases := map[string]string{
		"plain http":       "[site]\nbase_url = \"http://irta.example.com\"\n",
		"public listen":    base + "[server]\nlisten = \"0.0.0.0:8090\"\n",
		"unknown key":      base + "[server]\nlisten_addr = \"127.0.0.1:1\"\n",
		"short sso secret": base + "[auth.webmail]\nenabled = true\nurl = \"https://mail.example.com\"\n",
		"no login":         base + "[auth]\nlocal_login = false\n",
		"bad webhook":      base + "[notify.mattermost]\nenabled = true\n",
	}
	for name, body := range cases {
		_, err := load(t, body)
		if err == nil {
			t.Errorf("%s: want error", name)
		} else if strings.Contains(err.Error(), "s3cret-value") {
			t.Errorf("%s: error leaks a secret: %v", name, err)
		}
	}
}
