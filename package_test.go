package tgmtproto_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gotd/td/telegram/updates"
	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
	"go.laravel.com/laraveltest"
	"go.laravel.com/schema"

	"github.com/runforyou-ai/laravel-go-tgmtproto"
	"github.com/runforyou-ai/laravel-go-tgmtproto/mtproto"
)

type memUserHashStore struct {
	hashes map[int64]int64
}

func (m *memUserHashStore) LoadUserAccessHash(_ context.Context, _ string, targetUserID int64) (int64, bool, error) {
	v, ok := m.hashes[targetUserID]
	return v, ok, nil
}

func (m *memUserHashStore) SaveUserAccessHash(_ context.Context, _ string, targetUserID, accessHash int64) error {
	m.hashes[targetUserID] = accessHash
	return nil
}

func newTestClient(t *testing.T, extraEnv map[string]string, pkgOpts ...func(*tgmtproto.Config)) *laraveltest.Client {
	t.Helper()

	env := map[string]string{
		"APP_ENV":              "testing",
		"BROADCAST_CONNECTION": "discard",
		"CACHE_STORE":          "memory",
		"FEATURE_STORE":        "memory",
		"MAIL_MAILER":          "log",
		"OTEL_SDK_DISABLED":    "true",
		"QUEUE_CONNECTION":     "sync",
		"SESSION_DRIVER":       "memory",
		"WORKFLOW_STORE":       "memory",
	}
	for k, v := range extraEnv {
		env[k] = v
	}

	opts := laravel.Options{
		Drivers: []db.Driver{postgres.Driver},
		Packages: []laravel.Package{
			tgmtproto.New(pkgOpts...),
		},
	}
	return laraveltest.New(t, opts, laraveltest.Env(env))
}

// openTempPostgresDB 从 POSTGRES_TEST_URL 创建独立临时 PostgreSQL 数据库，并在测试结束后自动清理。
func openTempPostgresDB(t *testing.T) string {
	t.Helper()

	baseURL := strings.TrimSpace(os.Getenv("POSTGRES_TEST_URL"))
	if baseURL == "" {
		t.Skip("POSTGRES_TEST_URL 未设置，跳过数据库状态存储测试")
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("解析 POSTGRES_TEST_URL 失败: %v", err)
	}

	adminDB, err := db.Open(db.Config{URL: baseURL}, postgres.Driver)
	if err != nil {
		t.Fatalf("连接测试 PostgreSQL 失败: %v", err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	adminPool := adminDB.Pool()

	dbName := "tgmtproto_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	if _, err := adminPool.ExecContext(t.Context(), `CREATE DATABASE "`+dbName+`"`); err != nil {
		t.Fatalf("创建临时测试库失败: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = adminPool.ExecContext(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, dbName))
	})

	tempURL := *u
	tempURL.Path = "/" + dbName
	return tempURL.String()
}

func TestPackageRegistrationAndConfig(t *testing.T) {
	t.Parallel()

	customDialErr := errors.New("custom dialer invoked")
	var seenEnvProxy string
	client := newTestClient(t, map[string]string{
		"TGMTPROTO_PROXY_URL": "socks5://127.0.0.1:1080",
	}, func(cfg *tgmtproto.Config) {
		seenEnvProxy = cfg.DefaultProxyURL
		cfg.BaseDialer = func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, customDialErr
		}
		cfg.AvatarMaxBytes = 2 << 20
	})
	if seenEnvProxy != "socks5://127.0.0.1:1080" {
		t.Fatalf("configure 回调期望先读取到环境变量代理，实际 %q", seenEnvProxy)
	}

	clearedClient := newTestClient(t, map[string]string{
		"TGMTPROTO_PROXY_URL": "socks5://127.0.0.1:1080",
	}, func(cfg *tgmtproto.Config) {
		cfg.DefaultProxyURL = ""
	})
	if got := tgmtproto.From(clearedClient.Context()).Config().DefaultProxyURL; got != "" {
		t.Fatalf("清空 DefaultProxyURL 后期望为空，实际 %q", got)
	}

	pkg := tgmtproto.From(client.Context())
	if pkg == nil {
		t.Fatal("tgmtproto.From(ctx) 返回 nil")
	}
	cfg := pkg.Config()
	if cfg.DefaultProxyURL != "socks5://127.0.0.1:1080" {
		t.Fatalf("DefaultProxyURL = %q, want socks5://127.0.0.1:1080", cfg.DefaultProxyURL)
	}
	if cfg.AvatarMaxBytes != 2<<20 {
		t.Fatalf("AvatarMaxBytes = %d, want %d", cfg.AvatarMaxBytes, 2<<20)
	}
	if pkg.Backend() == nil {
		t.Fatal("Backend() 不应为 nil")
	}

	built := pkg.BuildConfig(12345, "hash", "")
	if built.APIID != 12345 || built.APIHash != "hash" || built.ProxyURL != "socks5://127.0.0.1:1080" || built.BaseDialer == nil {
		t.Fatalf("BuildConfig 结果不符合预期: %+v", built)
	}
	override := pkg.BuildConfig(12345, "hash", "socks5h://10.0.0.2:1080")
	if override.ProxyURL != "socks5h://10.0.0.2:1080" {
		t.Fatalf("账号级代理应覆盖默认代理: %+v", override)
	}

	if _, err := pkg.Dial(client.Context(), "", "tcp", "149.154.167.50:443"); !errors.Is(err, customDialErr) {
		t.Fatalf("Dial 应通过 BaseDialer 执行, got err=%v", err)
	}
}

func TestConfigValidationAndSkipMigrations(t *testing.T) {
	t.Parallel()

	badCfg := tgmtproto.DefaultConfig()
	badCfg.UpdateStatesTable = "bad;table"
	if err := badCfg.Validate(); err == nil {
		t.Fatal("非法表名应校验失败")
	}
	badProxy := tgmtproto.DefaultConfig()
	badProxy.DefaultProxyURL = "http://127.0.0.1:8080"
	if err := badProxy.Validate(); err == nil {
		t.Fatal("非 SOCKS5 默认代理应校验失败")
	}

	dsn := openTempPostgresDB(t)
	client := newTestClient(t, map[string]string{
		"DATABASE_URL": dsn,
	}, func(cfg *tgmtproto.Config) {
		cfg.SkipMigrations = true
	})
	hasUpdate, err := schema.HasTable(client.Context(), tgmtproto.DefaultUpdateStatesTable)
	if err != nil {
		t.Fatalf("HasTable: %v", err)
	}
	if hasUpdate {
		t.Fatal("SkipMigrations=true 时不应创建默认状态表")
	}
}

func TestMigrationsAndSQLStateStoreLifecycle(t *testing.T) {
	t.Parallel()

	dsn := openTempPostgresDB(t)
	client := newTestClient(t, map[string]string{
		"DATABASE_URL": dsn,
	})
	ctx := client.Context()

	pkg := tgmtproto.From(ctx)
	if _, err := (db.Migrator{DB: db.From(ctx), Migrations: pkg.Migrations()}).Migrate(ctx); err != nil {
		t.Fatalf("执行 tgmtproto 迁移失败: %v", err)
	}

	userStore := &memUserHashStore{hashes: map[int64]int64{}}
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	store, err := pkg.NewStateStore(ctx, "acct-1",
		tgmtproto.WithUserAccessHashStore(userStore),
		tgmtproto.WithClock(func() time.Time { return fixedNow }),
	)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	const userID int64 = 10001
	if _, ok, err := store.GetState(ctx, userID); err != nil || ok {
		t.Fatalf("初始状态应不存在: ok=%v err=%v", ok, err)
	}
	if err := store.SetPts(ctx, userID, 10); err == nil {
		t.Fatal("未初始化时 SetPts 应返回错误")
	}

	// 初始化全局状态并验证读写及单项更新
	if err := store.SetState(ctx, userID, updates.State{Pts: 10, Qts: 2, Date: 1700000000, Seq: 5}); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := store.SetPts(ctx, userID, 11); err != nil {
		t.Fatalf("SetPts: %v", err)
	}
	if err := store.SetQts(ctx, userID, 3); err != nil {
		t.Fatalf("SetQts: %v", err)
	}
	if err := store.SetDateSeq(ctx, userID, 1700000100, 6); err != nil {
		t.Fatalf("SetDateSeq: %v", err)
	}
	got, ok, err := store.GetState(ctx, userID)
	if err != nil || !ok {
		t.Fatalf("GetState: ok=%v err=%v", ok, err)
	}
	if got.Pts != 11 || got.Qts != 3 || got.Date != 1700000100 || got.Seq != 6 {
		t.Fatalf("全局状态不一致: %+v", got)
	}

	// 频道 pts、access_hash 与三态 is_megagroup
	const chID int64 = 9001
	if err := store.SetChannelAccessHash(ctx, userID, chID, 88888888); err != nil {
		t.Fatalf("SetChannelAccessHash: %v", err)
	}
	if ah, ok, err := store.GetChannelAccessHash(ctx, userID, chID); err != nil || !ok || ah != 88888888 {
		t.Fatalf("GetChannelAccessHash: ah=%d ok=%v err=%v", ah, ok, err)
	}
	if err := store.SetChannelPts(ctx, userID, chID, 42); err != nil {
		t.Fatalf("SetChannelPts: %v", err)
	}
	if pts, ok, err := store.GetChannelPts(ctx, userID, chID); err != nil || !ok || pts != 42 {
		t.Fatalf("GetChannelPts: pts=%d ok=%v err=%v", pts, ok, err)
	}

	var visited []int64
	if err := store.ForEachChannels(ctx, userID, func(_ context.Context, id int64, pts int) error {
		visited = append(visited, id)
		if pts != 42 {
			t.Fatalf("unexpected channel pts: %d", pts)
		}
		return nil
	}); err != nil || len(visited) != 1 || visited[0] != chID {
		t.Fatalf("ForEachChannels: visited=%v err=%v", visited, err)
	}

	if err := store.RecordChannelMeta(ctx, chID, 99999999, true); err != nil {
		t.Fatalf("RecordChannelMeta: %v", err)
	}
	meta, ok, err := store.ResolveChannelMeta(ctx, chID)
	if err != nil || !ok || meta.AccessHash != 99999999 || meta.IsMegagroup == nil || !*meta.IsMegagroup {
		t.Fatalf("ResolveChannelMeta: meta=%+v ok=%v err=%v", meta, ok, err)
	}
	allMeta, err := store.LoadAllChannelMeta(ctx)
	if err != nil || len(allMeta) != 1 || allMeta[chID].AccessHash != 99999999 {
		t.Fatalf("LoadAllChannelMeta: meta=%+v err=%v", allMeta, err)
	}

	// SetState 应清空各频道 pts 但保留 access_hash 与 is_megagroup
	if err := store.SetState(ctx, userID, updates.State{Pts: 20, Qts: 4, Date: 1700000200, Seq: 7}); err != nil {
		t.Fatalf("SetState reset: %v", err)
	}
	if _, ok, err := store.GetChannelPts(ctx, userID, chID); err != nil || ok {
		t.Fatalf("SetState 后频道 pts 应被清空: ok=%v err=%v", ok, err)
	}
	if meta, ok, err := store.ResolveChannelMeta(ctx, chID); err != nil || !ok || meta.AccessHash != 99999999 {
		t.Fatalf("SetState 后频道元信息应保留: meta=%+v ok=%v err=%v", meta, ok, err)
	}

	// 用户 access_hash 钩子联动
	if err := store.SetUserAccessHash(ctx, userID, 5555, 77777777); err != nil {
		t.Fatalf("SetUserAccessHash: %v", err)
	}
	if ah, ok, err := store.GetUserAccessHash(ctx, userID, 5555); err != nil || !ok || ah != 77777777 {
		t.Fatalf("GetUserAccessHash: ah=%d ok=%v err=%v", ah, ok, err)
	}
	if userStore.hashes[5555] != 77777777 {
		t.Fatalf("外部 UserAccessHashStore 未收到持久化写入: %+v", userStore.hashes)
	}
	var _ mtproto.UpdateStateStore = store
}
