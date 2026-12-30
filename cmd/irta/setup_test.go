package main

import (
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddd3h/irta/deploy"
)

func output(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	err = f()
	os.Stdout = old
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestSetupCommands(t *testing.T) {
	env := filepath.Join(t.TempDir(), ".env")
	key := strings.Repeat("k", 40)
	if err := os.WriteFile(env, []byte("IRTA_BASE_URL=https://papers.example.org\nIRTA_LISTEN=127.0.0.1:9999\nIRTA_MAX_UPLOAD_MB=100\n"+
		"IRTA_WEBMAIL_URL=https://mail.example.org\nIRTA_WEBMAIL_CLIENT_ID=app_1\nIRTA_WEBMAIL_CLIENT_SECRET="+key+"\nIRTA_MATTERMOST_WEBHOOK_URL=https://chat.example.org/hooks/"+key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := output(t, func() error { return checkConfig(t.Context(), []string{"-config", env}) })
	if strings.Contains(check, key) {
		t.Errorf("秘密の値が出ている:\n%s", check)
	}
	for _, want := range []string{"管理者が承認するまで", "https://papers.example.org/auth/webmail/callback", "http://127.0.0.1:9999/auth/webmail/logout"} {
		if !strings.Contains(check, want) {
			t.Errorf("check-config に %q がない:\n%s", want, check)
		}
	}
	full := output(t, func() error { return nginxConfig(t.Context(), []string{"-config", env}) })
	for _, want := range []string{"server_name papers.example.org;", "live/papers.example.org/fullchain.pem", "proxy_pass http://127.0.0.1:9999;", "client_max_body_size 102m;", "listen 443"} {
		if !strings.Contains(full, want) {
			t.Errorf("nginx-config に %q がない", want)
		}
	}
	// 443番の待ち受けはほかのサイトと共用なので、ポート全体に効く指定を入れない。
	if strings.Contains(full, "443 ssl http2") || strings.Contains(full, "default_server") {
		t.Error("ほかのサイトの動作を変える指定がある")
	}
	if strings.Contains(full, "irta.example.com") || strings.Contains(full, ":8090") {
		t.Error("ひな形の値が残っている")
	}
	if strings.Contains(full, "cloudflare") || strings.Contains(full, "CF-Connecting-IP") {
		t.Error("Cloudflareを使わないのに、その設定が入っている")
	}
	ips := strings.Fields(deploy.CloudflareIPs)
	for _, ip := range ips {
		if _, err := netip.ParsePrefix(ip); err != nil {
			t.Errorf("cloudflare-ips.txt: %v", err)
		}
	}
	f, err := os.OpenFile(env, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("IRTA_CLOUDFLARE=true\n")
	f.Close()
	proxied := output(t, func() error { return nginxConfig(t.Context(), []string{"-config", env}) })
	if len(ips) < 10 || strings.Count(proxied, "set_real_ip_from ") != len(ips) || strings.Count(proxied, " 1;\n") != len(ips) ||
		!strings.Contains(proxied, "real_ip_header CF-Connecting-IP;") || !strings.Contains(proxied, "= 0) { return 403; }") || strings.Contains(proxied, "@cloudflare") {
		t.Errorf("Cloudflare用の設定:\n%s", proxied)
	}

	before := output(t, func() error { return nginxConfig(t.Context(), []string{"-config", env, "-before-cert"}) })
	if strings.Contains(before, "443") || !strings.Contains(before, "acme-challenge") || strings.Count(before, "{") != strings.Count(before, "}") {
		t.Errorf("証明書を取る前の設定:\n%s", before)
	}
}
