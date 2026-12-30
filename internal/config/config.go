// Package config は設定ファイル (TOML) と、秘密情報を渡す環境変数を読む。
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata" // 配置先にタイムゾーン情報がなくても年の境目を正しく扱う

	"github.com/BurntSushi/toml"
)

type Config struct {
	Site    Site    `toml:"site"`
	Server  Server  `toml:"server"`
	Storage Storage `toml:"storage"`
	Auth    Auth    `toml:"auth"`
	Notify  Notify  `toml:"notify"`
}

type Site struct {
	Name         string `toml:"name"`
	Title        string `toml:"title"`
	Organization string `toml:"organization"`
	LogoFile     string `toml:"logo_file"`
	BaseURL      string `toml:"base_url"`
	Timezone     string `toml:"timezone"`

	Location *time.Location `toml:"-"`
}

type Server struct {
	Listen     string `toml:"listen"`
	TrustProxy bool   `toml:"trust_proxy"`
}

type Storage struct {
	DataDir              string `toml:"data_dir"`
	MaxUploadMB          int64  `toml:"max_upload_mb"`
	MaxConcurrentUploads int    `toml:"max_concurrent_uploads"`
	MinFreeMB            int64  `toml:"min_free_mb"`
}

type Auth struct {
	LocalLogin       bool        `toml:"local_login"`
	SessionIdleHours int         `toml:"session_idle_hours"`
	SessionMaxHours  int         `toml:"session_max_hours"`
	Webmail          WebmailAuth `toml:"webmail"`
}

// WebmailAuth は共有メールアプリのアカウントでログインするための設定。
type WebmailAuth struct {
	Enabled     bool   `toml:"enabled"`
	URL         string `toml:"url"`
	AutoApprove bool   `toml:"auto_approve"`

	Secret string `toml:"-"`
}

type Notify struct {
	Mattermost MattermostNotify `toml:"mattermost"`
}

type MattermostNotify struct {
	Enabled        bool `toml:"enabled"`
	TimeoutSeconds int  `toml:"timeout_seconds"`

	WebhookURL string `toml:"-"`
}

// Default は設定ファイルで省略された項目の値。
func Default() Config {
	return Config{
		Site:    Site{Name: "irta", Title: "社内プレプリントアーカイブ", Timezone: "Asia/Tokyo"},
		Server:  Server{Listen: "127.0.0.1:8090", TrustProxy: true},
		Storage: Storage{DataDir: "/var/lib/irta", MaxUploadMB: 50, MaxConcurrentUploads: 2, MinFreeMB: 2048},
		Auth:    Auth{LocalLogin: true, SessionIdleHours: 12, SessionMaxHours: 24, Webmail: WebmailAuth{AutoApprove: true}},
		Notify:  Notify{Mattermost: MattermostNotify{TimeoutSeconds: 5}},
	}
}

// Load は設定ファイルを読み、環境変数を重ねて検証する。
func Load(path string) (*Config, error) {
	c := Default()
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, fmt.Errorf("設定ファイルを読めません: %w", err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("設定ファイル %s に知らない項目があります: %v", path, u)
	}
	c.Auth.Webmail.Secret = os.Getenv("IRTA_SSO_SECRET")
	c.Notify.Mattermost.WebhookURL = os.Getenv("IRTA_MATTERMOST_WEBHOOK_URL")
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate は起動前に危険な設定や矛盾を拒否する。エラー文に秘密情報の値は入れない。
func (c *Config) Validate() error {
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	loc, err := time.LoadLocation(c.Site.Timezone)
	if err != nil {
		fail("site.timezone が正しくありません: %q", c.Site.Timezone)
	}
	c.Site.Location = loc

	c.Site.BaseURL = strings.TrimRight(c.Site.BaseURL, "/")
	if u, err := url.Parse(c.Site.BaseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		fail("site.base_url には https://irta.example.com のようなURLが必要です")
	} else if u.Path != "" || u.RawQuery != "" || u.User != nil {
		fail("site.base_url にはホスト名までを書いてください（パスは使えません）")
	} else if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		fail("site.base_url は https にしてください（http が使えるのは localhost だけです）")
	}

	if host, _, err := net.SplitHostPort(c.Server.Listen); err != nil || !isLoopbackHost(host) {
		fail("server.listen には 127.0.0.1:8090 のようなループバックのアドレスを指定してください")
	}

	if !filepath.IsAbs(c.Storage.DataDir) {
		fail("storage.data_dir には絶対パスを指定してください")
	}
	if c.Storage.MaxUploadMB < 1 || c.Storage.MaxUploadMB > 2048 {
		fail("storage.max_upload_mb は 1〜2048 にしてください")
	}
	if c.Storage.MaxConcurrentUploads < 1 || c.Storage.MaxConcurrentUploads > 16 {
		fail("storage.max_concurrent_uploads は 1〜16 にしてください")
	}
	if c.Storage.MinFreeMB < 0 {
		fail("storage.min_free_mb は 0 以上にしてください")
	}
	if c.Auth.SessionIdleHours < 1 || c.Auth.SessionMaxHours < c.Auth.SessionIdleHours {
		fail("auth.session_idle_hours は1以上、session_max_hours はそれ以上にしてください")
	}

	wm := &c.Auth.Webmail
	if wm.Enabled {
		wm.URL = strings.TrimRight(wm.URL, "/")
		if u, err := url.Parse(wm.URL); err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopbackHost(u.Hostname())) {
			fail("auth.webmail.url には https のURLが必要です")
		}
		if len(wm.Secret) < 32 {
			fail("共有メールでのログインには環境変数 IRTA_SSO_SECRET に32文字以上の鍵が必要です")
		}
	}
	if !c.Auth.LocalLogin && !wm.Enabled {
		fail("ログイン方法がありません: auth.local_login か auth.webmail.enabled を有効にしてください")
	}

	if c.Notify.Mattermost.Enabled {
		if u, err := url.Parse(c.Notify.Mattermost.WebhookURL); err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopbackHost(u.Hostname())) {
			fail("Mattermost通知には環境変数 IRTA_MATTERMOST_WEBHOOK_URL に https のURLが必要です")
		}
		if t := c.Notify.Mattermost.TimeoutSeconds; t < 1 || t > 30 {
			fail("notify.mattermost.timeout_seconds は 1〜30 にしてください")
		}
	}
	return errors.Join(errs...)
}

// SecureCookies は https で公開しているかを返す。
func (c *Config) SecureCookies() bool { return strings.HasPrefix(c.Site.BaseURL, "https://") }

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
