package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/ddd3h/irta/deploy"
	"github.com/ddd3h/irta/internal/config"
)

// checkConfig は設定を確かめ、有効になる内容を表示する。秘密の値は、あるかどうかだけを示す。
func checkConfig(_ context.Context, args []string) error {
	fs, cfgPath := flags("check-config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	login := []string{}
	if c.Auth.Webmail.Enabled {
		login = append(login, "共有メール "+c.Auth.Webmail.URL)
	}
	if c.Auth.LocalLogin {
		login = append(login, "irta専用のパスワード")
	}
	first := "共有メールでのログインを使わない"
	if c.Auth.Webmail.Enabled {
		first = "管理者が承認するまで使えない"
		if c.Auth.Webmail.AutoApprove {
			first = "すぐに使える（使える人は、共有メールの「利用できる人」で決まる）"
		}
	}
	networks := "なし（ログインだけで守る）"
	if n := c.Server.AllowedNetworks; len(n) > 0 {
		networks = strings.Trim(fmt.Sprint(n), "[]") + " だけを許す"
	}
	notify := "しない"
	if c.Notify.Mattermost.Enabled {
		notify = "する（送り先のチャンネルは、Webhookを作ったときに選んだもの）"
	}
	via := "nginxが直接受ける（DNSのみ）"
	if c.Server.Cloudflare {
		via = "Cloudflareのプロキシを通す（直接の接続は拒否する）"
	}
	remote := "なし（バックアップは同じサーバーの中だけに残る）"
	if c.Backup.Remote != "" {
		remote = c.Backup.Remote
	}
	rows := [][2]string{
		{"IRTA_BASE_URL", c.Site.BaseURL},
		{"ログイン方法", strings.Join(login, "、")},
		{"共有メールで初めて入った人", first},
		{"公開のしかた", via},
		{"接続元の制限", networks},
		{"別のサーバーへの退避", remote},
		{"Mattermostへの通知", notify},
		{"名称と組織名", c.Site.Name + " / " + c.Site.Organization},
		{"PDFの上限", fmt.Sprintf("%dMB", c.Storage.MaxUploadMB)},
		{"データ", c.Storage.DataDir},
		{"バックアップ", fmt.Sprintf("%s（%d世代）", c.Backup.Dir, c.Backup.Keep)},
		{},
		{"共有メールの「管理 › 社内アプリ」に登録する値", ""},
		{"  アプリ名", c.Site.Name},
		{"  戻り先URL", c.Site.BaseURL + config.WebmailCallbackPath},
		// 同じサーバーの中で届くので、Cloudflareや接続元の制限の影響を受けない。
		{"  ログアウト通知の送り先URL", "http://" + c.Server.Listen + config.WebmailLogoutPath + "（共有メールが同じサーバーで動いているとき）"},
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		if row[0] != "" {
			row[0] += ":"
		}
		fmt.Fprintf(w, "%s\t%s\n", row[0], row[1])
	}
	return w.Flush()
}

// nginxConfig は deploy/nginx-irta.conf のホスト名、ポート、大きさの上限を、設定に合わせて表示する。
func nginxConfig(_ context.Context, args []string) error {
	fs, cfgPath := flags("nginx-config")
	before := fs.Bool("before-cert", false, "証明書を取る前に使う、80番だけの設定を表示する")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	u, err := url.Parse(c.Site.BaseURL)
	if err != nil || u.Scheme != "https" || u.Port() != "" {
		return errors.New("IRTA_BASE_URL が https://ホスト名 の形のときだけ使えます")
	}
	out := deploy.NginxConf
	if *before {
		out, _, _ = strings.Cut(out, "# --- ")
	}
	geo, server := "", ""
	if c.Server.Cloudflare {
		ips := strings.Fields(deploy.CloudflareIPs)
		geo = "# Cloudflareから来た接続かどうか。$realip_remote_addr は、訪問者のアドレスに書き換える前の接続元。\n" +
			"geo $realip_remote_addr $irta_via_cloudflare {\n    default 0;\n    " + strings.Join(ips, " 1;\n    ") + " 1;\n}\n"
		server = "    # Cloudflareを通らない接続は拒否し、通った接続は訪問者のアドレスに戻す。\n" +
			"    if ($irta_via_cloudflare = 0) { return 403; }\n" +
			"    set_real_ip_from " + strings.Join(ips, ";\n    set_real_ip_from ") + ";\n    real_ip_header CF-Connecting-IP;\n\n"
	}
	out = replaceMarker(out, "# @cloudflare-geo", geo)
	out = replaceMarker(out, "# @cloudflare-server", server)
	fmt.Print(strings.NewReplacer(
		"irta.example.com", u.Hostname(),
		"127.0.0.1:8090", c.Server.Listen,
		"client_max_body_size 52m", fmt.Sprintf("client_max_body_size %dm", c.Storage.MaxUploadMB+2),
	).Replace(out))
	return nil
}

// replaceMarker は、目印のある行を、続く空行も含めて text に置き換える。
func replaceMarker(s, marker, text string) string {
	i := strings.Index(s, marker)
	if i < 0 {
		return s
	}
	start := strings.LastIndexByte(s[:i], '\n') + 1
	end := i + strings.IndexByte(s[i:], '\n') + 1
	if s[end] == '\n' {
		end++
	}
	return s[:start] + text + s[end:]
}
