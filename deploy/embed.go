// Package deploy は、設定に合わせて表示するために、nginxの設定のひな形などをバイナリに入れる。
package deploy

import _ "embed"

//go:embed nginx-irta.conf
var NginxConf string

// CloudflareIPs はCloudflareが公開している接続元の一覧。make cloudflare-ips で取り直す。
//
//go:embed cloudflare-ips.txt
var CloudflareIPs string
