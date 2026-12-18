# laravel-go-tgmtproto

面向 [Laravel for Go](https://go.laravel.com) 的 Telegram MTProto 个人号协议扩展包，底层基于纯 Go 的 [gotd/td](https://github.com/gotd/td)，采用双层解耦结构：

- 根包 `github.com/runforyou-ai/laravel-go-tgmtproto`（包名 `tgmtproto`）：实现 `laravel.Package`，提供应用容器接入、PostgreSQL/SQL 状态持久化（`SQLStateStore` + 可选数据库迁移 `Migrations`）、多实例独占租约锁（`RedisLocker`）、跨实例命令/事件总线（`RedisBus` / `MemoryBus`）与长连接生命周期托管器（`Supervisor`）。
- 纯 Go 子包 `github.com/runforyou-ai/laravel-go-tgmtproto/mtproto`（包名 `mtproto`）：零框架依赖的 MTProto 个人号客户端、扫码/手机号/2FA 登录流、消息收发/编辑/删除/转发/回应、媒体流式拉取、SOCKS5 代理拨号与结构化错误分类。

## 特性

- **原生 Laravel Go Package 集成**：在 `bootstrap/app.go` 中通过 `tgmtproto.New(...)` 注册，自动接入配置、数据库连接与 Redis 客户端；支持 `SkipMigrations` 复用存量业务状态表。
- **单活租约与跨实例路由**：内置 `RedisLocker` 与 `RedisBus`，配合 `Supervisor` 确保同一账号在多副本部署下全局仅有一个活跃长连接，HTTP 节点可透明将发送/拉取/登出等 RPC 命令路由至持有连接的 Worker 节点。
- **断线续传与状态持久化**：内置 `SQLStateStore` 实现 `gotd/td` 的 `updates.StateStorage` 与 `updates.ChannelAccessHasher`，持久化全局 `pts/qts/date/seq` 与频道 `pts/access_hash`，重启与主备切换不丢消息。
- **完整协议错误与代理抽象**：统一映射 `FLOOD_WAIT`、`AUTH_KEY_UNREGISTERED`、`SESSION_PASSWORD_NEEDED`、`PHONE_CODE_*` 等协议错误；支持全局与账号级 `socks5://` / `socks5h://` 代理与自定义底层 TCP 拨号器（如 SSRF 防护拨号器）。

## 安装与接入

```shell
go get github.com/runforyou-ai/laravel-go-tgmtproto
```

在 `bootstrap/app.go` 中注册扩展包：

```go
package bootstrap

import (
	tgmtproto "github.com/runforyou-ai/laravel-go-tgmtproto"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			tgmtproto.New(func(cfg *tgmtproto.Config) {
				// 若复用存量迁移表，可设为 true；默认自动注册状态表迁移。
				cfg.SkipMigrations = false
			}),
		},
	}
}
```

从上下文中取出扩展包并使用状态存储、分布式锁与消息总线：

```go
pkg := tgmtproto.From(ctx)
store, err := pkg.NewStateStore(ctx, accountID)
locker := pkg.Locker(ctx)
bus := pkg.Bus(ctx)
```

## 环境变量

| 变量 | 说明 | 默认值 |
| :--- | :--- | :--- |
| `TGMTPROTO_PROXY_URL` | 默认 SOCKS5 出口代理地址（`socks5://` 或 `socks5h://`） | 空（直连） |
