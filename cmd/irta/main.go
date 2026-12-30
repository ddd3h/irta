// irta は社内の研究・技術文書を保管し、公開・検索・引用するためのサーバー。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/ddd3h/irta/internal/archive"
	"github.com/ddd3h/irta/internal/auth"
	"github.com/ddd3h/irta/internal/config"
	"github.com/ddd3h/irta/internal/devdata"
	"github.com/ddd3h/irta/internal/files"
	"github.com/ddd3h/irta/internal/library"
	"github.com/ddd3h/irta/internal/notify"
	"github.com/ddd3h/irta/internal/store"
	"github.com/ddd3h/irta/internal/web"
)

var version = "dev" // ビルド時に -X main.version で埋め込む

const usage = `使い方: irta <コマンド> [オプション]

  serve         サーバーを起動する
  migrate       DBを最新の形にする（serve の起動時にも自動で行う）
  user          利用者の管理: add, password, role, state, list
  backup        稼働中のまま整合の取れたバックアップを作る
  restore       バックアップを空のディレクトリへ戻す
  verify        DBと文書ファイルの食い違いを調べる
  export        全書誌情報をJSON Linesで書き出す
  advance-id    採番を進める（復元の後、発行済みの番号を飛ばすとき）
  check-config  設定ファイルを確かめ、有効になる内容を表示する
  nginx-config  設定に合わせたnginxの設定を表示する
  healthcheck   起動中のサーバーの応答を確かめる
  seed          開発用の見本データを入れる（localhost の設定でだけ動く）
  version       バージョンを表示する

共通のオプション: -config 設定ファイル（既定 /etc/irta/.env）
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	commands := map[string]func(context.Context, []string) error{
		"serve": serve, "migrate": migrate, "user": user, "backup": backup, "restore": restore, "verify": verify,
		"export": export, "advance-id": advanceID, "healthcheck": healthcheck, "seed": seed,
		"check-config": checkConfig, "nginx-config": nginxConfig,
		"version": func(context.Context, []string) error { fmt.Println("irta", version); return nil },
		"help":    func(context.Context, []string) error { fmt.Print(usage); return nil },
	}
	cmd, ok := commands[os.Args[1]]
	if !ok {
		fmt.Fprintf(os.Stderr, "知らないコマンドです: %s\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err := cmd(ctx, os.Args[2:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "エラー:", err)
		}
		os.Exit(1)
	}
}

func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	return fs, fs.String("config", envOr("IRTA_CONFIG", "/etc/irta/.env"), "設定ファイル")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type app struct {
	cfg *config.Config
	lib *library.Library
}

// open は設定とデータを開く。
func open(ctx context.Context, path string) (*app, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	// 別の利用者（とくにroot）で動かすと、サーバーが読めないファイルを作ってしまう。
	if st, err := os.Stat(cfg.Storage.DataDir); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Geteuid() {
			return nil, fmt.Errorf("%s の持ち主と違う利用者で実行しています。sudo -u irta を付けて実行してください", cfg.Storage.DataDir)
		}
	}
	fsys, err := files.Open(cfg.Storage.DataDir)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, archive.DatabasePath(cfg.Storage.DataDir))
	if err != nil {
		fsys.Close()
		return nil, err
	}
	return &app{cfg: cfg, lib: library.New(db, fsys, cfg.Site.Location)}, nil
}

func (a *app) close() {
	a.lib.DB.Close()
	a.lib.Files.Close()
}

func serve(ctx context.Context, args []string) error {
	fs, cfgPath := flags("serve")
	if err := fs.Parse(args); err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey && os.Getenv("JOURNAL_STREAM") != "" {
			return slog.Attr{} // journaldが時刻を付ける
		}
		return a
	}})))
	// 小さなサーバーに同居するため、環境変数の指定がなければ回収を早めにする。
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(40 << 20)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}

	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	if err := a.lib.Files.CleanTemp(); err != nil {
		return err
	}
	srv, err := web.New(a.cfg, a.lib, version)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	if mm := a.cfg.Notify.Mattermost; mm.Enabled {
		sender := notify.New(a.lib.DB, mm.WebhookURL, a.cfg.Site.BaseURL, time.Duration(mm.TimeoutSeconds)*time.Second)
		a.lib.Published, srv.Notified = sender.Wake, sender.Wake
		sending, stop := context.WithCancel(ctx)
		wg.Go(func() { sender.Run(sending) })
		defer func() { stop(); wg.Wait() }()
	}
	handler, err := srv.Handler()
	if err != nil {
		return err
	}
	hs := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: time.Minute,
		IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(slogWriter{}, "", 0),
	}
	ln, err := net.Listen("tcp", a.cfg.Server.Listen)
	if err != nil {
		return err
	}
	slog.Info("起動しました", "version", version, "listen", ln.Addr().String(), "data", a.cfg.Storage.DataDir)
	if err := sdNotify("READY=1"); err != nil {
		slog.Warn("systemdへ起動を知らせられません", "err", err)
	}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	slog.Info("停止します。処理中の要求を待っています")
	sdNotify("STOPPING=1")
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

type slogWriter struct{}

func (slogWriter) Write(b []byte) (int, error) {
	slog.Warn("http", "msg", string(b))
	return len(b), nil
}

// sdNotify はsystemd (Type=notify) に状態を伝える。systemdの外では何もしない。
func sdNotify(state string) error {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return nil
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte(state))
	return err
}

func migrate(ctx context.Context, args []string) error {
	fs, cfgPath := flags("migrate")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	fmt.Println("DBは最新の形です。")
	return nil
}

func user(ctx context.Context, args []string) error {
	const help = `使い方:
  irta user add [-admin] [-affiliation 所属] ユーザー名 表示名
  irta user password ユーザー名          仮パスワードを発行する
  irta user role ユーザー名 admin|member
  irta user state ユーザー名 active|disabled
  irta user list`
	if len(args) == 0 {
		return errors.New(help)
	}
	fs, cfgPath := flags("user " + args[0])
	admin := fs.Bool("admin", false, "管理者として追加する")
	affiliation := fs.String("affiliation", "", "所属")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	db, rest := a.lib.DB, fs.Args()

	if args[0] == "list" {
		users, err := db.Users(ctx, false)
		if err != nil {
			return err
		}
		for _, u := range users {
			how := "専用パスワード"
			if u.ExternalID != "" {
				how = "共有メール"
			}
			fmt.Printf("%-20s %-8s %-8s %-8s %s\n", u.Username, u.Role, u.State, how, u.DisplayName)
		}
		return nil
	}
	if (args[0] == "password" && len(rest) != 1) || (args[0] != "password" && len(rest) != 2) {
		return errors.New(help)
	}
	if args[0] == "add" {
		if !auth.ValidUsername(rest[0]) {
			return errors.New("ユーザー名には英小文字・数字・ . _ - を32文字以内で使ってください")
		}
		u := &store.User{Username: rest[0], DisplayName: rest[1], Affiliation: *affiliation, Role: "member", State: "active", MustChange: true}
		if *admin {
			u.Role = "admin"
		}
		return issuePassword(ctx, db, u, "user.create")
	}
	u, err := db.UserByName(ctx, rest[0])
	if err != nil {
		return fmt.Errorf("%s: %w", rest[0], err)
	}
	switch args[0] {
	case "password":
		if u.ExternalID != "" {
			return errors.New("この利用者は共有メールでログインするため、パスワードがありません")
		}
		return issuePassword(ctx, db, u, "user.reset")
	case "role":
		if rest[1] != "admin" && rest[1] != "member" {
			return errors.New(help)
		}
		u.Role = rest[1]
	case "state":
		if rest[1] != "active" && rest[1] != "disabled" {
			return errors.New(help)
		}
		u.State = rest[1]
	default:
		return errors.New(help)
	}
	return db.Write(ctx, func(tx *sql.Tx) error {
		if err := store.ModifyUser(ctx, tx, u.ID, func(x *store.User) error {
			x.Role, x.State = u.Role, u.State
			return nil
		}); err != nil {
			return err
		}
		if u.State != "active" {
			if err := store.DeleteUserSessions(ctx, tx, u.ID, ""); err != nil {
				return err
			}
		}
		return store.Audit(ctx, tx, 0, "user.update", u.Username, u.Role+", "+u.State+"（コマンドから）", "")
	})
}

// issuePassword は仮パスワードを発行する。u がまだDBにいなければ追加する。
func issuePassword(ctx context.Context, db *store.Store, u *store.User, action string) error {
	pw := auth.NewToken()
	hash, err := auth.HashPassword(ctx, pw)
	if err != nil {
		return err
	}
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		if u.ID == 0 {
			u.PasswordHash = hash
			if err := store.CreateUser(ctx, tx, u); err != nil {
				return err
			}
		} else if err := store.ModifyUser(ctx, tx, u.ID, func(x *store.User) error {
			x.PasswordHash, x.MustChange = hash, true
			return nil
		}); err != nil {
			return err
		}
		if err := store.DeleteUserSessions(ctx, tx, u.ID, ""); err != nil {
			return err
		}
		return store.Audit(ctx, tx, 0, action, u.Username, "コマンドから", "")
	}); err != nil {
		return err
	}
	fmt.Printf("%s の仮パスワード: %s\n最初のログインで変更を求めます。\n", u.Username, pw)
	return nil
}

func backup(ctx context.Context, args []string) error {
	fs, cfgPath := flags("backup")
	to := fs.String("to", "", "バックアップ先のディレクトリ（省略すると IRTA_BACKUP_DIR）")
	keep := fs.Int("keep", 0, "残す世代数（省略すると IRTA_BACKUP_KEEP）")
	full := fs.Bool("full", false, "以前のコピーも、今回ですべて読み直して確かめる（省略すると1週間で一巡）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keep < 0 {
		return errors.New("-keep には1以上を指定してください")
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	if *to == "" {
		*to = a.cfg.Backup.Dir
	}
	if *keep == 0 {
		*keep = a.cfg.Backup.Keep
	}
	r, err := archive.Backup(ctx, a.lib.DB, a.lib.Files, *to, *keep, *full)
	if err != nil {
		return err
	}
	fmt.Printf("バックアップ %s を作りました（ファイル %d件、うち新しくコピーしたPDF %d件、読み直して確かめた以前のコピー %d件、消した古い世代 %d件）\n", r.Snapshot, r.Files, r.Copied, r.Checked, r.Removed)
	for _, p := range r.SetAside {
		fmt.Printf("注意: 以前のコピーの中身が記録と違ったため、名前を変えて残し、コピーし直しました: %s\n", p)
	}
	if r.Skipped > 0 {
		fmt.Printf("コピーしている間に差し替えられた下書き: %d件\n", r.Skipped)
	}
	return nil
}

func restore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	from := fs.String("from", "", "バックアップのディレクトリ（必須）")
	name := fs.String("snapshot", "", "戻す世代（省略すると最新）")
	to := fs.String("to", "", "戻す先の空のディレクトリ（必須）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" || *to == "" {
		return errors.New("-from と -to を指定してください")
	}
	res, err := archive.Restore(ctx, *from, *name, *to)
	if err != nil {
		return err
	}
	m := res.Manifest
	years := slices.Sorted(maps.Keys(res.LastSeq))
	defer func() {
		for _, y := range years {
			fmt.Printf("次に発行する%d年の文書IDは、%05dより後の番号になります。\n", y, res.LastSeq[y])
		}
		fmt.Println("このバックアップより後に公開した文書があれば、起動する前に irta advance-id で番号を進めてください。")
	}()
	if len(res.Bad) > 0 {
		for _, p := range res.Bad {
			fmt.Println("戻せなかったファイル:", p)
		}
		return fmt.Errorf("DBと、%d件中%d件のファイルを %s に戻しました。残りはコピーがないか、壊れています", len(m.Files), len(m.Files)-len(res.Bad), *to)
	}
	fmt.Printf("%s 時点のバックアップを %s に戻しました（ファイル %d件、SHA-256は全件一致）\n", m.CreatedAt.Local().Format("2006-01-02 15:04:05"), *to, len(m.Files))
	return nil
}

func verify(ctx context.Context, args []string) error {
	fs, cfgPath := flags("verify")
	full := fs.Bool("full", false, "全ファイルのSHA-256も計算し直す")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	problems := 0
	n, err := archive.Verify(ctx, a.lib.DB, a.lib.Files, *full, func(p string) { problems++; fmt.Println(p) })
	if err != nil {
		return err
	}
	if problems > 0 {
		return fmt.Errorf("%d件のファイルを調べ、%d件の問題が見つかりました", n, problems)
	}
	fmt.Printf("%d件のファイルを調べました。問題はありません。\n", n)
	return nil
}

func export(ctx context.Context, args []string) error {
	fs, cfgPath := flags("export")
	out := fs.String("out", "-", "書き出し先（- は標準出力）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	var w io.WriteCloser = os.Stdout
	if *out != "-" {
		if w, err = os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
			return err
		}
	}
	bw := bufio.NewWriter(w)
	n, err := a.lib.Export(ctx, bw)
	if err := errors.Join(err, bw.Flush(), w.Close()); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%d版を書き出しました\n", n)
	return nil
}

func advanceID(ctx context.Context, args []string) error {
	fs, cfgPath := flags("advance-id")
	year, seq := fs.Int("year", 0, "年"), fs.Int("to", 0, "発行済みとみなす最後の通し番号")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *year < 2000 || *year > 9999 || *seq < 1 {
		return errors.New("-year と -to を指定してください（例: -year 2026 -to 120）")
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	if err := a.lib.DB.Write(ctx, func(tx *sql.Tx) error {
		if err := store.AdvanceSeq(ctx, tx, *year, *seq); err != nil {
			return err
		}
		return store.Audit(ctx, tx, 0, "id.advance", fmt.Sprint(*year), fmt.Sprint(*seq), "")
	}); err != nil {
		return err
	}
	fmt.Printf("%d年の次の文書IDは、%05dより後の番号になります。\n", *year, *seq)
	return nil
}

func healthcheck(ctx context.Context, args []string) error {
	fs, cfgPath := flags("healthcheck")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cfg.Server.Listen+"/healthz", nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	fmt.Println("ok")
	return nil
}

func seed(ctx context.Context, args []string) error {
	fs, cfgPath := flags("seed")
	password := fs.String("password", "irta-dev-password", "見本の利用者全員のパスワード")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := open(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer a.close()
	if a.cfg.SecureCookies() {
		return errors.New("見本データは base_url が http://localhost の開発用設定でだけ入れられます")
	}
	hash, err := auth.HashPassword(ctx, *password)
	if err != nil {
		return err
	}
	for _, u := range []store.User{
		{Username: "admin", DisplayName: "管理者", Role: "admin"},
		{Username: "yamada", DisplayName: "山田 太郎", Affiliation: "基盤開発部", Role: "member"},
		{Username: "suzuki", DisplayName: "鈴木 花子", Affiliation: "研究開発部", Role: "member"},
		{Username: "sato", DisplayName: "Jun Sato", Affiliation: "Platform Engineering", Role: "member"},
	} {
		u.State, u.PasswordHash = "active", hash
		if err := a.lib.DB.Write(ctx, func(tx *sql.Tx) error { return store.CreateUser(ctx, tx, &u) }); err != nil {
			return fmt.Errorf("%s: %w", u.Username, err)
		}
	}
	n, err := devdata.Seed(ctx, a.lib)
	if err != nil {
		return err
	}
	fmt.Printf("利用者4人と文書%d件を入れました。admin / %s でログインできます。\n", n, *password)
	return nil
}
