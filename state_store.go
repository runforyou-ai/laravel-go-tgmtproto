package tgmtproto

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/updates"

	"github.com/runforyou-ai/laravel-go-tgmtproto/mtproto"
)

// UserAccessHashStore 是可选的用户级 access_hash 外部持久化钩子，
// 允许业务应用将运行期观测到的用户 access_hash 与自有会话表联动。
type UserAccessHashStore interface {
	LoadUserAccessHash(ctx context.Context, accountKey string, targetUserID int64) (int64, bool, error)
	SaveUserAccessHash(ctx context.Context, accountKey string, targetUserID, accessHash int64) error
}

// StateStoreOption 配置 SQLStateStore 的表名、列名、时钟与可选用户哈希存储。
type StateStoreOption func(*SQLStateStore)

// WithTableNames 自定义全局 updates 状态表与频道状态表名。
func WithTableNames(updateStatesTable, channelStatesTable string) StateStoreOption {
	return func(s *SQLStateStore) {
		if validSQLIdent.MatchString(updateStatesTable) {
			s.updateTable = updateStatesTable
		}
		if validSQLIdent.MatchString(channelStatesTable) {
			s.channelTable = channelStatesTable
		}
	}
}

// WithAccountKeyColumn 自定义状态表中的账号主键列名。
func WithAccountKeyColumn(col string) StateStoreOption {
	return func(s *SQLStateStore) {
		if validSQLIdent.MatchString(col) {
			s.keyCol = col
		}
	}
}

// WithUserAccessHashStore 注入外部用户 access_hash 持久化钩子。
func WithUserAccessHashStore(store UserAccessHashStore) StateStoreOption {
	return func(s *SQLStateStore) {
		s.userHashStore = store
	}
}

// WithClock 注入自定义时钟函数（主要用于测试控制时间）。
func WithClock(now func() time.Time) StateStoreOption {
	return func(s *SQLStateStore) {
		if now != nil {
			s.now = now
		}
	}
}

// SQLStateStore 使用标准 database/sql（PostgreSQL 语法）持久化 gotd/td 的全局 updates 状态、
// 频道 pts 与 access_hash，避免进程重启后丢失同步游标或无法解密频道差异事件。
type SQLStateStore struct {
	pool          *sql.DB
	accountKey    string
	updateTable   string
	channelTable  string
	keyCol        string
	userHashStore UserAccessHashStore
	now           func() time.Time

	mu         sync.Mutex
	userHashes map[int64]int64
}

var _ mtproto.UpdateStateStore = (*SQLStateStore)(nil)

// NewSQLStateStore 构造绑定指定账号标识的 PostgreSQL MTProto 状态持久化存储。
func NewSQLStateStore(pool *sql.DB, accountKey string, opts ...StateStoreOption) *SQLStateStore {
	s := &SQLStateStore{
		pool:         pool,
		accountKey:   strings.TrimSpace(accountKey),
		updateTable:  DefaultUpdateStatesTable,
		channelTable: DefaultChannelStatesTable,
		keyCol:       DefaultAccountKeyColumn,
		now:          func() time.Time { return time.Now().UTC() },
		userHashes:   map[int64]int64{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// GetState 读取账号最近持久化的全局 updates 状态（pts/qts/date/seq）。
func (s *SQLStateStore) GetState(ctx context.Context, userID int64) (updates.State, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		storedUserID int64
		pts          int
		qts          int
		stateDate    int
		seq          int
	)
	query := fmt.Sprintf(
		`SELECT user_id, pts, qts, state_date, seq FROM %s WHERE %s = $1`,
		s.updateTable, s.keyCol,
	)
	err := s.pool.QueryRowContext(ctx, query, s.accountKey).Scan(&storedUserID, &pts, &qts, &stateDate, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return updates.State{}, false, nil
	}
	if err != nil {
		return updates.State{}, false, fmt.Errorf("load telegram account update state: %w", err)
	}
	if userID != 0 && storedUserID != userID {
		return updates.State{}, false, nil
	}
	return updates.State{
		Pts:  pts,
		Qts:  qts,
		Date: stateDate,
		Seq:  seq,
	}, true, nil
}

// SetState 原子写入完整全局状态，并按 gotd 约定清空各频道的 pts 游标（保留 access_hash 与频道类型）。
func (s *SQLStateStore) SetState(ctx context.Context, userID int64, state updates.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx for telegram update state: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	upsertSQL := fmt.Sprintf(
		`INSERT INTO %s (%s, user_id, pts, qts, state_date, seq, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (%s) DO UPDATE SET
			user_id = EXCLUDED.user_id,
			pts = EXCLUDED.pts,
			qts = EXCLUDED.qts,
			state_date = EXCLUDED.state_date,
			seq = EXCLUDED.seq,
			updated_at = EXCLUDED.updated_at`,
		s.updateTable, s.keyCol, s.keyCol,
	)
	if _, err := tx.ExecContext(ctx, upsertSQL, s.accountKey, userID, state.Pts, state.Qts, state.Date, state.Seq, now); err != nil {
		return fmt.Errorf("upsert telegram account update state: %w", err)
	}

	resetSQL := fmt.Sprintf(
		`UPDATE %s SET pts = NULL, updated_at = $1 WHERE %s = $2`,
		s.channelTable, s.keyCol,
	)
	if _, err := tx.ExecContext(ctx, resetSQL, now, s.accountKey); err != nil {
		return fmt.Errorf("reset channel pts on SetState: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit telegram update state: %w", err)
	}
	return nil
}

// SetPts 更新全局 pts。若全局状态行不存在则返回错误以遵循 updates.StateStorage 契约。
func (s *SQLStateStore) SetPts(ctx context.Context, userID int64, pts int) error {
	return s.updateStateField(ctx, userID, "pts = $1", 2, pts)
}

// SetQts 更新全局 qts。
func (s *SQLStateStore) SetQts(ctx context.Context, userID int64, qts int) error {
	return s.updateStateField(ctx, userID, "qts = $1", 2, qts)
}

// SetDate 更新全局状态时间戳。
func (s *SQLStateStore) SetDate(ctx context.Context, userID int64, date int) error {
	return s.updateStateField(ctx, userID, "state_date = $1", 2, date)
}

// SetSeq 更新全局 seq。
func (s *SQLStateStore) SetSeq(ctx context.Context, userID int64, seq int) error {
	return s.updateStateField(ctx, userID, "seq = $1", 2, seq)
}

// SetDateSeq 同时更新全局 date 与 seq。
func (s *SQLStateStore) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return s.updateStateField(ctx, userID, "state_date = $1, seq = $2", 3, date, seq)
}

func (s *SQLStateStore) updateStateField(ctx context.Context, userID int64, setClause string, nextParam int, args ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	query := fmt.Sprintf(
		`UPDATE %s SET %s, updated_at = $%d WHERE %s = $%d AND user_id = $%d`,
		s.updateTable, setClause, nextParam, s.keyCol, nextParam+1, nextParam+2,
	)
	queryArgs := append(append([]any{}, args...), now, s.accountKey, userID)
	res, err := s.pool.ExecContext(ctx, query, queryArgs...)
	if err != nil {
		return fmt.Errorf("update telegram account update state field: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check affected rows for update state field: %w", err)
	}
	if affected == 0 {
		return errors.New("telegram account update state not initialized")
	}
	return nil
}

// GetChannelPts 读取指定 Telegram 频道/超级群最近持久化的 pts。
func (s *SQLStateStore) GetChannelPts(ctx context.Context, userID, tgChannelID int64) (int, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var pts sql.NullInt64
	query := fmt.Sprintf(
		`SELECT cs.pts
		FROM %s cs
		JOIN %s us ON us.%s = cs.%s
		WHERE cs.%s = $1 AND cs.tg_channel_id = $2 AND us.user_id = $3 AND cs.pts IS NOT NULL`,
		s.channelTable, s.updateTable, s.keyCol, s.keyCol, s.keyCol,
	)
	err := s.pool.QueryRowContext(ctx, query, s.accountKey, tgChannelID, userID).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("load channel pts: %w", err)
	}
	if !pts.Valid {
		return 0, false, nil
	}
	return int(pts.Int64), true, nil
}

// SetChannelPts 更新指定频道的 pts（全局状态必须已初始化；写入时不改动 is_megagroup）。
func (s *SQLStateStore) SetChannelPts(ctx context.Context, userID, tgChannelID int64, pts int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var exists int
	checkSQL := fmt.Sprintf(`SELECT 1 FROM %s WHERE %s = $1 AND user_id = $2`, s.updateTable, s.keyCol)
	err := s.pool.QueryRowContext(ctx, checkSQL, s.accountKey, userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("telegram account update state not initialized")
	}
	if err != nil {
		return fmt.Errorf("verify global state before SetChannelPts: %w", err)
	}

	now := s.now()
	upsertSQL := fmt.Sprintf(
		`INSERT INTO %s (%s, tg_channel_id, pts, updated_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (%s, tg_channel_id) DO UPDATE SET
			pts = EXCLUDED.pts,
			updated_at = EXCLUDED.updated_at`,
		s.channelTable, s.keyCol, s.keyCol,
	)
	if _, err := s.pool.ExecContext(ctx, upsertSQL, s.accountKey, tgChannelID, pts, now); err != nil {
		return fmt.Errorf("persist channel pts: %w", err)
	}
	return nil
}

// ForEachChannels 遍历所有具备有效 pts 的频道；释放锁后再执行回调，避免回调内调用 SetChannelPts 死锁。
func (s *SQLStateStore) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	s.mu.Lock()
	var stateExists int
	checkSQL := fmt.Sprintf(`SELECT 1 FROM %s WHERE %s = $1 AND user_id = $2`, s.updateTable, s.keyCol)
	err := s.pool.QueryRowContext(ctx, checkSQL, s.accountKey, userID).Scan(&stateExists)
	if errors.Is(err, sql.ErrNoRows) {
		s.mu.Unlock()
		return errors.New("telegram account update state not initialized")
	}
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("verify global state before ForEachChannels: %w", err)
	}

	type channelPtsRow struct {
		tgChannelID int64
		pts         int
	}
	listSQL := fmt.Sprintf(
		`SELECT tg_channel_id, pts FROM %s WHERE %s = $1 AND pts IS NOT NULL ORDER BY tg_channel_id ASC`,
		s.channelTable, s.keyCol,
	)
	sqlRows, err := s.pool.QueryContext(ctx, listSQL, s.accountKey)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("list channel pts: %w", err)
	}
	var rows []channelPtsRow
	for sqlRows.Next() {
		var r channelPtsRow
		if scanErr := sqlRows.Scan(&r.tgChannelID, &r.pts); scanErr != nil {
			_ = sqlRows.Close()
			s.mu.Unlock()
			return fmt.Errorf("scan channel pts: %w", scanErr)
		}
		rows = append(rows, r)
	}
	closeErr := sqlRows.Close()
	rowsErr := sqlRows.Err()
	s.mu.Unlock()
	if rowsErr != nil {
		return fmt.Errorf("iterate channel pts: %w", rowsErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close channel pts rows: %w", closeErr)
	}

	for _, r := range rows {
		if err := f(ctx, r.tgChannelID, r.pts); err != nil {
			return err
		}
	}
	return nil
}

// SetChannelAccessHash 记录 gotd 提取的频道 access_hash，保留未知的 is_megagroup 状态（NULL）。
func (s *SQLStateStore) SetChannelAccessHash(ctx context.Context, userID, tgChannelID, accessHash int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	upsertSQL := fmt.Sprintf(
		`INSERT INTO %s (%s, tg_channel_id, access_hash, access_hash_user_id, updated_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (%s, tg_channel_id) DO UPDATE SET
			access_hash = EXCLUDED.access_hash,
			access_hash_user_id = EXCLUDED.access_hash_user_id,
			updated_at = EXCLUDED.updated_at`,
		s.channelTable, s.keyCol, s.keyCol,
	)
	if _, err := s.pool.ExecContext(ctx, upsertSQL, s.accountKey, tgChannelID, accessHash, userID, now); err != nil {
		return fmt.Errorf("persist channel access_hash: %w", err)
	}
	return nil
}

// GetChannelAccessHash 读取频道级 access_hash。
func (s *SQLStateStore) GetChannelAccessHash(ctx context.Context, userID, tgChannelID int64) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		accessHash sql.NullInt64
		hashUserID sql.NullInt64
	)
	query := fmt.Sprintf(
		`SELECT access_hash, access_hash_user_id FROM %s WHERE %s = $1 AND tg_channel_id = $2 AND access_hash IS NOT NULL`,
		s.channelTable, s.keyCol,
	)
	err := s.pool.QueryRowContext(ctx, query, s.accountKey, tgChannelID).Scan(&accessHash, &hashUserID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("load channel access_hash: %w", err)
	}
	if !accessHash.Valid {
		return 0, false, nil
	}
	if userID != 0 && hashUserID.Valid && hashUserID.Int64 != 0 && hashUserID.Int64 != userID {
		return 0, false, nil
	}
	return accessHash.Int64, true, nil
}

// SetUserAccessHash 缓存运行期观测到的 Telegram 用户 access_hash，并可选写入外部持久化钩子。
func (s *SQLStateStore) SetUserAccessHash(ctx context.Context, _, targetUserID, accessHash int64) error {
	if targetUserID == 0 || accessHash == 0 {
		return nil
	}
	s.mu.Lock()
	s.userHashes[targetUserID] = accessHash
	store := s.userHashStore
	s.mu.Unlock()

	if store == nil {
		return nil
	}
	if err := store.SaveUserAccessHash(ctx, s.accountKey, targetUserID, accessHash); err != nil {
		return fmt.Errorf("persist user access_hash: %w", err)
	}
	return nil
}

// GetUserAccessHash 从内存缓存或可选外部存储查询单聊用户的 access_hash。
func (s *SQLStateStore) GetUserAccessHash(ctx context.Context, _, targetUserID int64) (int64, bool, error) {
	s.mu.Lock()
	if h, ok := s.userHashes[targetUserID]; ok && h != 0 {
		s.mu.Unlock()
		return h, true, nil
	}
	store := s.userHashStore
	s.mu.Unlock()

	if store == nil {
		return 0, false, nil
	}
	accessHash, ok, err := store.LoadUserAccessHash(ctx, s.accountKey, targetUserID)
	if err != nil {
		return 0, false, fmt.Errorf("load user access_hash: %w", err)
	}
	if !ok || accessHash == 0 {
		return 0, false, nil
	}
	s.mu.Lock()
	s.userHashes[targetUserID] = accessHash
	s.mu.Unlock()
	return accessHash, true, nil
}

// RecordChannelMeta 持久化已知频道的真实 access_hash 与超级群标识。
func (s *SQLStateStore) RecordChannelMeta(ctx context.Context, tgChannelID int64, accessHash int64, isMegagroup bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var hashArg sql.NullInt64
	if accessHash != 0 {
		hashArg = sql.NullInt64{Int64: accessHash, Valid: true}
	}
	now := s.now()
	upsertSQL := fmt.Sprintf(
		`INSERT INTO %s (%s, tg_channel_id, access_hash, is_megagroup, updated_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (%s, tg_channel_id) DO UPDATE SET
			access_hash = COALESCE(EXCLUDED.access_hash, %s.access_hash),
			is_megagroup = EXCLUDED.is_megagroup,
			updated_at = EXCLUDED.updated_at`,
		s.channelTable, s.keyCol, s.keyCol, s.channelTable,
	)
	if _, err := s.pool.ExecContext(ctx, upsertSQL, s.accountKey, tgChannelID, hashArg, isMegagroup, now); err != nil {
		return fmt.Errorf("record channel meta: %w", err)
	}
	return nil
}

// ResolveChannelMeta 从持久化状态读取频道的 access_hash 与严格三态超级群标识。
func (s *SQLStateStore) ResolveChannelMeta(ctx context.Context, tgChannelID int64) (mtproto.ChannelMeta, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		accessHash  sql.NullInt64
		isMegagroup sql.NullBool
	)
	query := fmt.Sprintf(
		`SELECT access_hash, is_megagroup FROM %s WHERE %s = $1 AND tg_channel_id = $2`,
		s.channelTable, s.keyCol,
	)
	err := s.pool.QueryRowContext(ctx, query, s.accountKey, tgChannelID).Scan(&accessHash, &isMegagroup)
	if errors.Is(err, sql.ErrNoRows) {
		return mtproto.ChannelMeta{}, false, nil
	}
	if err != nil {
		return mtproto.ChannelMeta{}, false, fmt.Errorf("resolve channel meta: %w", err)
	}
	var meta mtproto.ChannelMeta
	if accessHash.Valid {
		meta.AccessHash = accessHash.Int64
	}
	if isMegagroup.Valid {
		v := isMegagroup.Bool
		meta.IsMegagroup = &v
	}
	return meta, true, nil
}

// LoadAllChannelMeta 一次读取本账号所有持久化频道元信息。
func (s *SQLStateStore) LoadAllChannelMeta(ctx context.Context) (map[int64]mtproto.ChannelMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := fmt.Sprintf(
		`SELECT tg_channel_id, access_hash, is_megagroup FROM %s WHERE %s = $1`,
		s.channelTable, s.keyCol,
	)
	sqlRows, err := s.pool.QueryContext(ctx, query, s.accountKey)
	if err != nil {
		return nil, fmt.Errorf("load all channel meta: %w", err)
	}
	defer func() { _ = sqlRows.Close() }()

	out := map[int64]mtproto.ChannelMeta{}
	for sqlRows.Next() {
		var (
			tgChannelID int64
			accessHash  sql.NullInt64
			isMegagroup sql.NullBool
		)
		if err := sqlRows.Scan(&tgChannelID, &accessHash, &isMegagroup); err != nil {
			return nil, fmt.Errorf("scan channel meta: %w", err)
		}
		var meta mtproto.ChannelMeta
		if accessHash.Valid {
			meta.AccessHash = accessHash.Int64
		}
		if isMegagroup.Valid {
			v := isMegagroup.Bool
			meta.IsMegagroup = &v
		}
		out[tgChannelID] = meta
	}
	if err := sqlRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate channel meta: %w", err)
	}
	return out, nil
}
