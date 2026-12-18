package tgmtproto

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// Migrations 返回 tgmtproto 内置的幂等数据库迁移，供全新 Laravel Go 应用开箱创建 MTProto 状态表。
func (p *Package) Migrations() []db.Migration {
	cfg := p.Config()
	return []db.Migration{
		{
			Name: "2026_12_18_180000_create_tgmtproto_state_tables",
			Run: func(ctx context.Context) error {
				return createStateTables(ctx, cfg)
			},
		},
	}
}

// createStateTables 幂等创建 MTProto 全局 updates 状态表与频道状态表。
func createStateTables(ctx context.Context, cfg Config) error {
	hasUpdateTable, err := schema.HasTable(ctx, cfg.UpdateStatesTable)
	if err != nil {
		return err
	}
	if !hasUpdateTable {
		if err := schema.Create(ctx, cfg.UpdateStatesTable, func(table *schema.Blueprint) {
			table.String(cfg.AccountKeyColumn)
			table.BigInteger("user_id")
			table.Integer("pts")
			table.Integer("qts")
			table.Integer("state_date")
			table.Integer("seq")
			table.TimestampTZ("updated_at")
			table.Primary(cfg.AccountKeyColumn)
		}); err != nil {
			return err
		}
	}

	hasChannelTable, err := schema.HasTable(ctx, cfg.ChannelStatesTable)
	if err != nil {
		return err
	}
	if !hasChannelTable {
		if err := schema.Create(ctx, cfg.ChannelStatesTable, func(table *schema.Blueprint) {
			table.String(cfg.AccountKeyColumn)
			table.BigInteger("tg_channel_id")
			table.Integer("pts").Nullable()
			table.BigInteger("access_hash").Nullable()
			table.BigInteger("access_hash_user_id").Nullable()
			table.Boolean("is_megagroup").Nullable()
			table.TimestampTZ("updated_at")
			table.Primary(cfg.AccountKeyColumn, "tg_channel_id")
		}); err != nil {
			return err
		}
	}
	return nil
}
