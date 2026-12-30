// Package deploy は、設定に合わせて表示するために、nginxの設定のひな形をバイナリに入れる。
package deploy

import _ "embed"

//go:embed nginx-irta.conf
var NginxConf string
