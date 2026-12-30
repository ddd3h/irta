// Package config は設定ファイル (.env) を読み、起動してよい内容かを確かめる。
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata" // 配置先にタイムゾーン情報がなくても年の境目を正しく扱う
)

type Config struct {
	Site    Site
	Server  Server
	Storage Storage
	Auth    Auth
	Notify  Notify
	Backup  Backup
}

type Site struct {
	Name         string
	Title        string
	Organization string
	LogoFile     string
	BaseURL      string
	Timezone     string

	Location *time.Location
}

type Server struct {
	Listen     string
	TrustProxy bool
	// Cloudflare は、Cloudflareのプロキシを通して公開するかどうか。nginxの設定の内容が変わる。
	Cloudflare bool
	// AllowedNetworks は接続を許す範囲。空なら制限しない。
	AllowedNetworks []netip.Prefix
}

type Storage struct {
	DataDir              string
	MaxUploadMB          int
	MaxConcurrentUploads int
	MinFreeMB            int
}

type Auth struct {
	LocalLogin       bool
	SessionIdleHours int
	SessionMaxHours  int
	Webmail          WebmailAuth
}

// WebmailAuth は共有メールアプリのアカウントでログインするための設定。
type WebmailAuth struct {
	Enabled     bool
	URL         string
	ClientID    string
	AutoApprove bool

	ClientSecret string
}

// 共有メールの「管理 › 社内アプリ」に登録するURLのパス。
const (
	WebmailCallbackPath = "/auth/webmail/callback"
	WebmailLogoutPath   = "/auth/webmail/logout"
)

type Notify struct {
	Mattermost MattermostNotify
}

type MattermostNotify struct {
	Enabled        bool
	TimeoutSeconds int

	WebhookURL string
}

// Backup は夜間のバックアップの設定。Remote は deploy/backup.sh が使う。
type Backup struct {
	Dir    string
	Keep   int
	Remote string
}

// Default は設定ファイルで省略された項目の値。
func Default() Config {
	return Config{
		Site:    Site{Name: "irta", Title: "社内プレプリントアーカイブ", Timezone: "Asia/Tokyo"},
		Server:  Server{Listen: "127.0.0.1:8090", TrustProxy: true},
		Storage: Storage{DataDir: "/var/lib/irta", MaxUploadMB: 50, MaxConcurrentUploads: 2, MinFreeMB: 2048},
		Auth:    Auth{LocalLogin: true, SessionIdleHours: 12, SessionMaxHours: 24},
		Notify:  Notify{Mattermost: MattermostNotify{TimeoutSeconds: 5}},
		Backup:  Backup{Dir: "/var/backups/irta", Keep: 30},
	}
}

// Load は .env を読んで検証する。プロセスの環境変数は見ない。どの値で動いているかを、ファイルだけで分かるようにする。
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("設定ファイルを読めません: %w", err)
	}
	defer f.Close()
	c := Default()
	env, err := parseEnv(f)
	if err == nil {
		err = c.apply(env)
	}
	if err == nil {
		err = c.Validate()
	}
	if err != nil {
		return nil, fmt.Errorf("設定ファイル %s を直してください\n%w", path, err)
	}
	return &c, nil
}

// Validate は起動前に危険な設定や矛盾を拒否する。エラー文に秘密情報の値は入れない。
func (c *Config) Validate() error {
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	loc, err := time.LoadLocation(c.Site.Timezone)
	if err != nil {
		fail("IRTA_TIMEZONE が正しくありません: %q", c.Site.Timezone)
	}
	c.Site.Location = loc

	c.Site.BaseURL = strings.TrimRight(c.Site.BaseURL, "/")
	if u, err := url.Parse(c.Site.BaseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		fail("IRTA_BASE_URL には https://irta.example.com のようなURLが必要です")
	} else if u.Path != "" || u.RawQuery != "" || u.User != nil {
		fail("IRTA_BASE_URL にはホスト名までを書いてください（パスは使えません）")
	} else if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		fail("IRTA_BASE_URL は https にしてください（http が使えるのは localhost だけです）")
	}

	if host, _, err := net.SplitHostPort(c.Server.Listen); err != nil || !isLoopbackHost(host) {
		fail("IRTA_LISTEN には 127.0.0.1:8090 のようなループバックのアドレスを指定してください")
	}

	if !filepath.IsAbs(c.Storage.DataDir) {
		fail("IRTA_DATA_DIR には絶対パスを指定してください")
	}
	if c.Storage.MaxUploadMB < 1 || c.Storage.MaxUploadMB > 2048 {
		fail("IRTA_MAX_UPLOAD_MB は 1〜2048 にしてください")
	}
	if c.Storage.MaxConcurrentUploads < 1 || c.Storage.MaxConcurrentUploads > 16 {
		fail("IRTA_MAX_CONCURRENT_UPLOADS は 1〜16 にしてください")
	}
	if c.Storage.MinFreeMB < 0 {
		fail("IRTA_MIN_FREE_MB は 0 以上にしてください")
	}
	if c.Auth.SessionIdleHours < 1 || c.Auth.SessionMaxHours < c.Auth.SessionIdleHours {
		fail("IRTA_SESSION_IDLE_HOURS は1以上、IRTA_SESSION_MAX_HOURS はそれ以上にしてください")
	}

	wm := &c.Auth.Webmail
	if wm.Enabled {
		wm.URL = strings.TrimRight(wm.URL, "/")
		if u, err := url.Parse(wm.URL); err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopbackHost(u.Hostname())) {
			fail("IRTA_WEBMAIL_URL には https のURLが必要です")
		}
		if wm.ClientID == "" || wm.ClientSecret == "" {
			fail("共有メールでのログインには IRTA_WEBMAIL_CLIENT_ID と IRTA_WEBMAIL_CLIENT_SECRET が必要です（共有メールの「管理 › 社内アプリ」で発行します）")
		}
		if c.Auth.SessionMaxHours > 30*24 {
			fail("IRTA_SESSION_MAX_HOURS は 720（30日）以下にしてください（それより長いと、共有メールからログアウトの通知が届きません）")
		}
	}
	if !c.Auth.LocalLogin && !wm.Enabled {
		fail("ログイン方法がありません: IRTA_LOCAL_LOGIN を true にするか、IRTA_WEBMAIL_URL を書いてください")
	}

	if c.Notify.Mattermost.Enabled {
		if u, err := url.Parse(c.Notify.Mattermost.WebhookURL); err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopbackHost(u.Hostname())) {
			fail("IRTA_MATTERMOST_WEBHOOK_URL には https のURLが必要です")
		}
		if t := c.Notify.Mattermost.TimeoutSeconds; t < 1 || t > 30 {
			fail("IRTA_MATTERMOST_TIMEOUT_SECONDS は 1〜30 にしてください")
		}
	}

	if len(c.Server.AllowedNetworks) > 0 && !c.Server.TrustProxy {
		fail("IRTA_ALLOWED_NETWORKS を使うには IRTA_TRUST_PROXY を true にしてください（接続元が分からず、全員を拒否します）")
	}
	if !filepath.IsAbs(c.Backup.Dir) {
		fail("IRTA_BACKUP_DIR には絶対パスを指定してください")
	}
	if c.Backup.Keep < 1 {
		fail("IRTA_BACKUP_KEEP は1以上にしてください")
	}
	if r := c.Backup.Remote; strings.HasPrefix(r, "-") || strings.ContainsAny(r, " \t") {
		fail("IRTA_BACKUP_REMOTE は backup@nas.example.com:/srv/irta のように書いてください")
	}
	return errors.Join(errs...)
}

// Allows は、接続元のアドレスからの利用を許すかを返す。読み取れないアドレスは、制限があるときは拒否する。
func (s *Server) Allows(ip string) bool {
	if len(s.AllowedNetworks) == 0 {
		return true
	}
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range s.AllowedNetworks {
		if p.Contains(a) {
			return true
		}
	}
	return false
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
