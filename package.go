// Package tgmtproto 为 Laravel Go 应用提供基于纯 Go MTProto（github.com/gotd/td）的
// Telegram 个人号协议扩展包：通过 laravel.Package 接入应用容器、配置、数据库迁移与
// MTProto updates 状态持久化，并暴露零框架依赖的子包 mtproto（github.com/runforyou-ai/laravel-go-tgmtproto/mtproto）。
//
// 在 bootstrap/app.go 中安装扩展包：
//
//	laravel.Options{
//		Packages: []laravel.Package{
//			tgmtproto.New(),
//		},
//	}
package tgmtproto

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/redis"

	"github.com/runforyou-ai/laravel-go-tgmtproto/mtproto"
)

const (
	// DefaultUpdateStatesTable 是全局 MTProto updates 状态（pts/qts/date/seq）默认表名。
	DefaultUpdateStatesTable = "telegram_account_update_states"
	// DefaultChannelStatesTable 是频道/超级群 pts 与 access_hash 默认表名。
	DefaultChannelStatesTable = "telegram_account_channel_states"
	// DefaultAccountKeyColumn 是状态表中标识单个 Telegram 账号的主键列名。
	DefaultAccountKeyColumn = "channel_id"
	// DefaultProxyEnv 是默认读取全局 SOCKS5 出口代理的环境变量名。
	DefaultProxyEnv = "TGMTPROTO_PROXY_URL"
	// DefaultKeyPrefix 是 Redis 分布式锁与消息总线频道的默认前缀。
	DefaultKeyPrefix = "tgmtproto:"
)

var validSQLIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// Config 定义 tgmtproto 扩展包的数据库连接、状态表、迁移开关、Redis 托管与底层 MTProto 运行时配置。
type Config struct {
	Connection             string           // Laravel 命名数据库连接名；留空使用默认连接
	RedisConnection        string           // Laravel 命名 Redis 连接名；留空使用 "default"
	KeyPrefix              string           // Redis 锁与消息总线前缀，默认 "tgmtproto:"
	UpdateStatesTable      string           // 全局 updates 状态表名，默认 telegram_account_update_states
	ChannelStatesTable     string           // 频道状态表名，默认 telegram_account_channel_states
	AccountKeyColumn       string           // 账号主键列名，默认 channel_id
	SkipMigrations         bool             // 为 true 时不注册内置迁移（用于复用存量状态表）
	ProxyEnv               string           // 读取默认 SOCKS5 代理地址的环境变量名，默认 TGMTPROTO_PROXY_URL
	DefaultProxyURL        string           // 显式指定的默认 SOCKS5 代理地址；非空时优先于 ProxyEnv
	BaseDialer             mtproto.DialFunc // 可选：底层 TCP 拨号器（如带 SSRF 防护的拨号器）
	Backend                mtproto.Backend  // 可选：底层 MTProto 运行时实现，默认 mtproto.NewGotdBackend()
	Locker                 Locker           // 可选：显式注入分布式锁；留空时自动基于 Redis 构建
	Bus                    Bus              // 可选：显式注入跨实例消息总线；留空时自动基于 Redis 构建
	AvatarMaxBytes         int64            // 可选：下载对端头像大小上限，<=0 使用 mtproto.DefaultAvatarMaxBytes
	AutoFetchAudioMaxBytes int64            // 可选：音频自动拉取体积上限，<=0 使用 mtproto.DefaultAutoFetchAudioMaxBytes
}

// DefaultConfig 返回 tgmtproto 扩展包的默认配置。
func DefaultConfig() Config {
	return Config{
		KeyPrefix:              DefaultKeyPrefix,
		UpdateStatesTable:      DefaultUpdateStatesTable,
		ChannelStatesTable:     DefaultChannelStatesTable,
		AccountKeyColumn:       DefaultAccountKeyColumn,
		ProxyEnv:               DefaultProxyEnv,
		AvatarMaxBytes:         mtproto.DefaultAvatarMaxBytes,
		AutoFetchAudioMaxBytes: mtproto.DefaultAutoFetchAudioMaxBytes,
	}
}

// Validate 校验 Config 字段取值是否合法。
func (c Config) Validate() error {
	if !validSQLIdent.MatchString(c.UpdateStatesTable) {
		return fmt.Errorf("tgmtproto: UpdateStatesTable 含非法标识符 %q", c.UpdateStatesTable)
	}
	if !validSQLIdent.MatchString(c.ChannelStatesTable) {
		return fmt.Errorf("tgmtproto: ChannelStatesTable 含非法标识符 %q", c.ChannelStatesTable)
	}
	if !validSQLIdent.MatchString(c.AccountKeyColumn) {
		return fmt.Errorf("tgmtproto: AccountKeyColumn 含非法标识符 %q", c.AccountKeyColumn)
	}
	if c.DefaultProxyURL != "" && !mtproto.ValidSOCKS5Proxy(c.DefaultProxyURL) {
		return fmt.Errorf("tgmtproto: DefaultProxyURL 必须为合法 socks5:// 或 socks5h:// 地址")
	}
	return nil
}

// Package 向 Laravel Go 应用注册 MTProto 运行时服务与可选状态表迁移。
type Package struct {
	configure []func(cfg *Config)

	mu      sync.RWMutex
	cfg     Config
	backend mtproto.Backend
}

// New 创建 tgmtproto 扩展包实例；可选的 configure 回调会依次覆盖默认配置。
func New(configure ...func(cfg *Config)) *Package {
	return &Package{configure: configure}
}

// Register 幂等解析配置、注册可选数据库迁移并将自身注册到 Laravel Go 应用服务容器中。
// 配置按默认配置 -> app.Env() 环境变量 -> configure 回调的顺序生效。
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := DefaultConfig()
	if app.Env() != nil && strings.TrimSpace(cfg.ProxyEnv) != "" {
		cfg.DefaultProxyURL = strings.TrimSpace(app.Env().String(cfg.ProxyEnv, ""))
	}
	envProxy := cfg.DefaultProxyURL
	defaultEnvName := cfg.ProxyEnv

	for _, change := range p.configure {
		if change != nil {
			change(&cfg)
		}
	}
	if app.Env() != nil && cfg.ProxyEnv != defaultEnvName && cfg.DefaultProxyURL == envProxy {
		if envName := strings.TrimSpace(cfg.ProxyEnv); envName != "" {
			cfg.DefaultProxyURL = strings.TrimSpace(app.Env().String(envName, ""))
		} else {
			cfg.DefaultProxyURL = ""
		}
	}

	cfg.DefaultProxyURL = strings.TrimSpace(cfg.DefaultProxyURL)
	cfg.Connection = strings.TrimSpace(cfg.Connection)
	cfg.RedisConnection = strings.TrimSpace(cfg.RedisConnection)
	if strings.TrimSpace(cfg.KeyPrefix) == "" {
		cfg.KeyPrefix = DefaultKeyPrefix
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.Connection != "" {
		appCfg := app.Config()
		if appCfg == nil {
			return errors.New("tgmtproto: 应用配置为空，无法解析命名数据库连接")
		}
		if _, ok := appCfg.Database.Connections[cfg.Connection]; !ok {
			return fmt.Errorf("tgmtproto: 未在 config.Database.Connections 中找到连接 %q", cfg.Connection)
		}
	}

	be := cfg.Backend
	if be == nil {
		be = mtproto.NewGotdBackend()
	}

	p.mu.Lock()
	p.cfg = cfg
	p.backend = be
	p.mu.Unlock()

	app.Services(p)
	if !cfg.SkipMigrations {
		app.Migrations(p.Migrations()...)
	}
	return nil
}

// From 从 Laravel Go 应用或请求上下文中取出已注册的 *Package 实例。
func From(ctx context.Context) *Package {
	return laravel.ServicesOf[*Package](ctx)
}

// Config 返回当前生效配置的副本。
func (p *Package) Config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

// Backend 返回当前生效的 MTProto 底层后端实现。
func (p *Package) Backend() mtproto.Backend {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.backend
}

// BuildConfig 将账号级 API 凭据与包级默认代理、底层拨号器和媒体阈值合并为 mtproto.Config。
func (p *Package) BuildConfig(apiID int, apiHash, proxyURL string) mtproto.Config {
	cfg := p.Config()
	resolvedProxy := strings.TrimSpace(proxyURL)
	if resolvedProxy == "" {
		resolvedProxy = strings.TrimSpace(cfg.DefaultProxyURL)
	}
	return mtproto.Config{
		APIID:                  apiID,
		APIHash:                strings.TrimSpace(apiHash),
		ProxyURL:               resolvedProxy,
		BaseDialer:             cfg.BaseDialer,
		AvatarMaxBytes:         cfg.AvatarMaxBytes,
		AutoFetchAudioMaxBytes: cfg.AutoFetchAudioMaxBytes,
	}
}

// Dial 使用包级 BaseDialer 与默认/指定 SOCKS5 代理拨号连接到目标 Telegram 地址。
func (p *Package) Dial(ctx context.Context, proxyURL, network, addr string) (net.Conn, error) {
	cfg := p.Config()
	resolvedProxy := strings.TrimSpace(proxyURL)
	if resolvedProxy == "" {
		resolvedProxy = strings.TrimSpace(cfg.DefaultProxyURL)
	}
	return mtproto.Dial(ctx, resolvedProxy, network, addr, cfg.BaseDialer)
}

// NewStateStore 使用 Laravel Go 上下文中的数据库连接池构造指定账号的持久化状态存储。
func (p *Package) NewStateStore(ctx context.Context, accountKey string, opts ...StateStoreOption) (*SQLStateStore, error) {
	cfg := p.Config()
	dbCtx := ctx
	if cfg.Connection != "" {
		dbCtx = db.Connection(ctx, cfg.Connection)
	}
	pool := db.From(dbCtx).Pool()
	if pool == nil {
		return nil, errors.New("tgmtproto: 数据库连接池未初始化")
	}
	return p.NewStateStoreWithPool(pool, accountKey, opts...), nil
}

// NewStateStoreWithPool 使用给定 *sql.DB 连接池构造指定账号的持久化状态存储。
func (p *Package) NewStateStoreWithPool(pool *sql.DB, accountKey string, opts ...StateStoreOption) *SQLStateStore {
	cfg := p.Config()
	allOpts := make([]StateStoreOption, 0, len(opts)+3)
	allOpts = append(allOpts,
		WithTableNames(cfg.UpdateStatesTable, cfg.ChannelStatesTable),
		WithAccountKeyColumn(cfg.AccountKeyColumn),
	)
	allOpts = append(allOpts, opts...)
	return NewSQLStateStore(pool, accountKey, allOpts...)
}

// RedisClient 从 Laravel Go 上下文中解析 tgmtproto 使用的 Redis 客户端；未配置可用 Redis 连接时返回 nil, false。
func (p *Package) RedisClient(ctx context.Context) (redis.Client, bool) {
	cfg := p.Config()
	connName := cfg.RedisConnection
	if connName == "" {
		connName = "default"
	}
	appCfg := config.From(ctx)
	if appCfg == nil {
		return nil, false
	}
	connCfg, ok := appCfg.Redis.Connections[connName]
	if !ok || (strings.TrimSpace(connCfg.URL) == "" && len(connCfg.Cluster) == 0) {
		return nil, false
	}
	mgr := redis.Manager(ctx)
	if mgr == nil {
		return nil, false
	}
	client, err := mgr.Client(connName)
	if err != nil || client == nil {
		return nil, false
	}
	return client, true
}

// Locker 返回分布式独占租约锁：优先使用显式注入的 Config.Locker，否则在 Redis 可用时返回 RedisLocker。
func (p *Package) Locker(ctx context.Context) Locker {
	cfg := p.Config()
	if cfg.Locker != nil {
		return cfg.Locker
	}
	client, ok := p.RedisClient(ctx)
	if !ok {
		return nil
	}
	return NewRedisLocker(client, cfg.KeyPrefix+"lock:")
}

// Bus 返回跨实例消息总线：优先使用显式注入的 Config.Bus，否则在 Redis 可用时返回 RedisBus。
func (p *Package) Bus(ctx context.Context) Bus {
	cfg := p.Config()
	if cfg.Bus != nil {
		return cfg.Bus
	}
	client, ok := p.RedisClient(ctx)
	if !ok {
		return nil
	}
	return NewRedisBus(client, cfg.KeyPrefix+"bus:")
}
