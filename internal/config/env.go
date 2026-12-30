package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

var envKey = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// parseEnv は .env を読む。同じファイルを夜間バックアップではsystemdも読むので、
// systemdと解釈が分かれる書き方は、推測で読まずに拒否する。
// 書き間違えた行に秘密の値があるかもしれないので、エラー文には行番号と項目名だけを入れる。
func parseEnv(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	var errs []error
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || !envKey.MatchString(key) {
			errs = append(errs, fmt.Errorf("%d行目が「名前=値」の形になっていません", n))
			continue
		}
		if _, dup := out[key]; dup {
			errs = append(errs, fmt.Errorf("%d行目: %s が2回書かれています", n, key))
			continue
		}
		val, err := unquote(strings.TrimSpace(val))
		if err != nil {
			errs = append(errs, fmt.Errorf("%d行目: %s %w", n, key, err))
		}
		out[key] = val
	}
	return out, errors.Join(append(errs, sc.Err())...)
}

func unquote(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	quoted := v[0] == '"' || v[0] == '\''
	if quoted {
		if len(v) < 2 || v[len(v)-1] != v[0] {
			return "", errors.New("の引用符が閉じていません（コメントは別の行に書いてください）")
		}
		v = v[1 : len(v)-1]
	} else if v[0] == '#' || strings.Contains(v, " #") || strings.Contains(v, "\t#") {
		return "", errors.New("の値の後ろにコメントは書けません。別の行に書いてください")
	}
	if strings.ContainsAny(v, "\\\"'") {
		return "", errors.New("の値に引用符と \\ は使えません")
	}
	return v, nil
}

// apply は .env の値を設定に入れる。空の値は「書いていない」と同じに扱い、初期値を残す。
func (c *Config) apply(env map[string]string) error {
	var errs []error
	take := func(key string) (string, bool) {
		v := env[key]
		delete(env, key)
		return v, v != ""
	}
	str := func(key string, dst *string) {
		if v, ok := take(key); ok {
			*dst = v
		}
	}
	boolean := func(key string, dst *bool) {
		if v, ok := take(key); ok {
			if v != "true" && v != "false" {
				errs = append(errs, fmt.Errorf("%s は true か false にしてください", key))
			}
			*dst = v == "true"
		}
	}
	number := func(key string, dst *int) {
		if v, ok := take(key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s は整数にしてください", key))
			}
			*dst = n
		}
	}

	str("IRTA_BASE_URL", &c.Site.BaseURL)
	str("IRTA_NAME", &c.Site.Name)
	str("IRTA_TITLE", &c.Site.Title)
	str("IRTA_ORGANIZATION", &c.Site.Organization)
	str("IRTA_LOGO_FILE", &c.Site.LogoFile)
	str("IRTA_TIMEZONE", &c.Site.Timezone)

	str("IRTA_LISTEN", &c.Server.Listen)
	boolean("IRTA_TRUST_PROXY", &c.Server.TrustProxy)
	boolean("IRTA_CLOUDFLARE", &c.Server.Cloudflare)
	if v, ok := take("IRTA_ALLOWED_NETWORKS"); ok {
		nets, err := parseNetworks(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("IRTA_ALLOWED_NETWORKS %w", err))
		}
		c.Server.AllowedNetworks = nets
	}

	str("IRTA_DATA_DIR", &c.Storage.DataDir)
	number("IRTA_MAX_UPLOAD_MB", &c.Storage.MaxUploadMB)
	number("IRTA_MAX_CONCURRENT_UPLOADS", &c.Storage.MaxConcurrentUploads)
	number("IRTA_MIN_FREE_MB", &c.Storage.MinFreeMB)

	boolean("IRTA_LOCAL_LOGIN", &c.Auth.LocalLogin)
	number("IRTA_SESSION_IDLE_HOURS", &c.Auth.SessionIdleHours)
	number("IRTA_SESSION_MAX_HOURS", &c.Auth.SessionMaxHours)
	str("IRTA_WEBMAIL_URL", &c.Auth.Webmail.URL)
	boolean("IRTA_WEBMAIL_AUTO_APPROVE", &c.Auth.Webmail.AutoApprove)
	str("IRTA_WEBMAIL_CLIENT_ID", &c.Auth.Webmail.ClientID)
	str("IRTA_WEBMAIL_CLIENT_SECRET", &c.Auth.Webmail.ClientSecret)
	take("IRTA_SSO_SECRET") // v0.3.0までの項目。残っていても、更新のあとに起動できるようにする
	c.Auth.Webmail.Enabled = c.Auth.Webmail.URL != ""

	str("IRTA_MATTERMOST_WEBHOOK_URL", &c.Notify.Mattermost.WebhookURL)
	number("IRTA_MATTERMOST_TIMEOUT_SECONDS", &c.Notify.Mattermost.TimeoutSeconds)
	c.Notify.Mattermost.Enabled = c.Notify.Mattermost.WebhookURL != ""

	str("IRTA_BACKUP_DIR", &c.Backup.Dir)
	number("IRTA_BACKUP_KEEP", &c.Backup.Keep)
	str("IRTA_BACKUP_REMOTE", &c.Backup.Remote)

	for key := range env {
		errs = append(errs, fmt.Errorf("%s という項目はありません", key))
	}
	return errors.Join(errs...)
}

// parseNetworks は「203.0.113.0/24, 2001:db8::/48」のような一覧を読む。1つのアドレスだけでも書ける。
func parseNetworks(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for i, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(f)
		if err != nil {
			a, addrErr := netip.ParseAddr(f)
			if addrErr != nil || a.Zone() != "" {
				return nil, fmt.Errorf("の%d番目が正しくありません（例: 203.0.113.0/24）", i+1)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		out = append(out, p.Masked())
	}
	if len(out) == 0 {
		return nil, errors.New("にアドレスがありません")
	}
	return out, nil
}
