package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const secret = "s3cret-value"

func load(t *testing.T, body string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLoad(t *testing.T) {
	t.Setenv("IRTA_NAME", "環境変数の値") // プロセスの環境変数は使わない
	c, err := load(t, "# コメント\n\nIRTA_BASE_URL=https://irta.example.com/\r\nIRTA_ORGANIZATION=\"Example Inc.\"\nIRTA_TITLE=社内 アーカイブ\nIRTA_LISTEN=\n"+
		"IRTA_WEBMAIL_URL=https://mail.example.com/\nIRTA_WEBMAIL_CLIENT_ID=app_1\nIRTA_WEBMAIL_CLIENT_SECRET=x\nIRTA_SSO_SECRET=old\nIRTA_MATTERMOST_WEBHOOK_URL=https://chat.example.com/hooks/x?a=1&b=2\nIRTA_BACKUP_KEEP=7\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Site.BaseURL != "https://irta.example.com" || !c.SecureCookies() || c.Site.Name != "irta" || c.Site.Organization != "Example Inc." || c.Site.Title != "社内 アーカイブ" {
		t.Errorf("site: %+v", c.Site)
	}
	if c.Server.Listen != "127.0.0.1:8090" || c.Storage.MaxUploadMB != 50 || c.Backup.Keep != 7 || c.Backup.Dir != "/var/backups/irta" {
		t.Errorf("初期値と上書き: %+v %+v %+v", c.Server, c.Storage, c.Backup)
	}
	if w := c.Auth.Webmail; !w.Enabled || w.AutoApprove || w.URL != "https://mail.example.com" {
		t.Error("共有メールは、URLを書けば有効になり、初めての人は承認待ちになるはず")
	}
	if m := c.Notify.Mattermost; !m.Enabled || m.WebhookURL != "https://chat.example.com/hooks/x?a=1&b=2" {
		t.Error("Webhookの設定が読めていない")
	}
}

// 見本をコピーしただけの状態では、必須のURLだけが足りないと分かる。項目名の書き間違いもここで見つかる。
func TestExampleFile(t *testing.T) {
	b, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, string(b)); err == nil || !strings.Contains(err.Error(), "IRTA_BASE_URL") || strings.Count(err.Error(), "\n") != 1 {
		t.Errorf("見本のまま: %v", err)
	}
	c, err := load(t, strings.Replace(string(b), "IRTA_BASE_URL=\n", "IRTA_BASE_URL=https://irta.example.com\n", 1))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	if c.Storage != want.Storage || c.Auth != want.Auth || c.Notify != want.Notify || c.Backup != want.Backup || c.Site.Name != want.Site.Name || c.Site.Title != want.Site.Title || c.Server.Listen != want.Server.Listen {
		t.Errorf("見本の値が初期値と違う: %+v", c)
	}
}

func TestReject(t *testing.T) {
	base := "IRTA_BASE_URL=https://irta.example.com\n"
	cases := map[string]string{
		"URLなし":        "IRTA_NAME=irta\n",
		"平文のhttp":      "IRTA_BASE_URL=http://irta.example.com\n",
		"外から見える待ち受け":   base + "IRTA_LISTEN=0.0.0.0:8090\n",
		"知らない項目":       base + "IRTA_LISTEN_ADDR=" + secret + "\n",
		"二重の項目":        base + "IRTA_NAME=a\nIRTA_NAME=" + secret + "\n",
		"値の後ろのコメント":    base + "IRTA_WEBMAIL_CLIENT_SECRET=" + secret + " # 秘密鍵\n",
		"引用符とコメント":     base + "IRTA_WEBMAIL_CLIENT_SECRET=\"" + secret + "\" # 秘密鍵\n",
		"閉じない引用符":      base + "IRTA_WEBMAIL_CLIENT_SECRET=\"" + secret + "\n",
		"円記号":          base + "IRTA_WEBMAIL_CLIENT_SECRET=" + secret + "\\n\n",
		"export付き":     base + "export IRTA_WEBMAIL_CLIENT_SECRET=" + secret + "\n",
		"名前のない行":       base + secret + "\n",
		"client_idなし":  base + "IRTA_WEBMAIL_URL=https://mail.example.com\nIRTA_WEBMAIL_CLIENT_SECRET=" + secret + "\n",
		"通知より長いログイン":   base + "IRTA_WEBMAIL_URL=https://mail.example.com\nIRTA_WEBMAIL_CLIENT_ID=a\nIRTA_WEBMAIL_CLIENT_SECRET=" + secret + "\nIRTA_SESSION_MAX_HOURS=721\n",
		"ログイン方法なし":     base + "IRTA_LOCAL_LOGIN=false\n",
		"httpsでない通知先":  base + "IRTA_MATTERMOST_WEBHOOK_URL=ftp://hooks.invalid/" + secret + "\n",
		"真偽値の書き間違い":    base + "IRTA_WEBMAIL_AUTO_APPROVE=yes\n",
		"数の書き間違い":      base + "IRTA_MAX_UPLOAD_MB=50MB\n",
		"ネットワークの書き間違い": base + "IRTA_ALLOWED_NETWORKS=203.0.113.0/24,203.0.113\n",
		"空のネットワーク":     base + "IRTA_ALLOWED_NETWORKS=,\n",
		"接続元が分からない制限":  base + "IRTA_ALLOWED_NETWORKS=203.0.113.0/24\nIRTA_TRUST_PROXY=false\n",
		"オプションに見える退避先": base + "IRTA_BACKUP_REMOTE=--rsync-path=x\n",
		"残さないバックアップ":   base + "IRTA_BACKUP_KEEP=0\n",
	}
	for name, body := range cases {
		_, err := load(t, body)
		if err == nil {
			t.Errorf("%s: 受け付けてしまった", name)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: エラー文に値が出ている: %v", name, err)
		}
	}
}

func TestAllows(t *testing.T) {
	c, err := load(t, "IRTA_BASE_URL=https://irta.example.com\nIRTA_ALLOWED_NETWORKS=203.0.113.9/24, 2001:db8::/48,198.51.100.7\n")
	if err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]bool{
		"203.0.113.200": true, "::ffff:203.0.113.1": true, "2001:db8:0:1::5": true, "198.51.100.7": true,
		"198.51.100.8": false, "2001:db9::1": false, "127.0.0.1": false, "": false, "unknown": false,
	} {
		if got := c.Server.Allows(ip); got != want {
			t.Errorf("%q: %v", ip, got)
		}
	}
	if d := Default(); !d.Server.Allows("192.0.2.1") {
		t.Error("制限なしのときに拒否した")
	}
}
