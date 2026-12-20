package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/tg"
)

const (
	// TelegramServiceUserID 是 Telegram 官方系统通知账号 ID，协议层自动忽略。
	TelegramServiceUserID int64 = 777000
	// DefaultAvatarMaxBytes 是下载对端头像时的默认单次大小上限（5 MiB）。
	DefaultAvatarMaxBytes int64 = 5 << 20
	// DefaultAutoFetchAudioMaxBytes 是音频附件默认自动拉取的体积上限（10 MiB）。
	DefaultAutoFetchAudioMaxBytes int64 = 10 << 20
	// ReactionPaidKey 是 Telegram 付费表情（Paid Reaction）的规范标识。
	ReactionPaidKey = "tg:paid"
	// ReactionCustomPrefix 是 Telegram 自定义表情（Custom Emoji）的标识前缀。
	ReactionCustomPrefix = "tg:custom:"
)

// Config 是建立 MTProto 连接所需的应用凭据、可选 SOCKS5 代理与拨号/媒体策略配置。
type Config struct {
	APIID                  int      // Telegram 应用 API ID（my.telegram.org）
	APIHash                string   // Telegram 应用 API Hash
	ProxyURL               string   // 可选：SOCKS5 代理地址（socks5:// 或 socks5h://）
	BaseDialer             DialFunc // 可选：底层 TCP 拨号器（如带 SSRF 防护的拨号器）
	AvatarMaxBytes         int64    // 可选：下载对端头像的大小上限，<=0 使用 DefaultAvatarMaxBytes
	AutoFetchAudioMaxBytes int64    // 可选：音频自动拉取体积阈值，<=0 使用 DefaultAutoFetchAudioMaxBytes
}

// effectiveAvatarMaxBytes 返回生效的头像下载大小上限。
func (c Config) effectiveAvatarMaxBytes() int64 {
	if c.AvatarMaxBytes > 0 {
		return c.AvatarMaxBytes
	}
	return DefaultAvatarMaxBytes
}

// effectiveAutoFetchAudioMaxBytes 返回生效的音频自动拉取体积阈值。
func (c Config) effectiveAutoFetchAudioMaxBytes() int64 {
	if c.AutoFetchAudioMaxBytes > 0 {
		return c.AutoFetchAudioMaxBytes
	}
	return DefaultAutoFetchAudioMaxBytes
}

// EqualCredentials 比较两份配置的应用凭据与出口代理地址是否一致。
func (c Config) EqualCredentials(other Config) bool {
	return c.APIID == other.APIID && c.APIHash == other.APIHash && c.ProxyURL == other.ProxyURL
}

// LoginMode 是 Telegram 个人号登录方式：扫码或手机号验证码。
type LoginMode string

const (
	LoginModeQR    LoginMode = "qr"    // 扫码登录（手机 Telegram 扫描二维码）
	LoginModePhone LoginMode = "phone" // 手机号 + 验证码登录
)

// LoginStep 是交互式登录向导所处的阶段。
type LoginStep string

const (
	StepAwaitingQR       LoginStep = "awaiting_qr"       // 等待手机扫码
	StepAwaitingCode     LoginStep = "awaiting_code"     // 等待输入短信或 Telegram App 验证码
	StepAwaitingPassword LoginStep = "awaiting_password" // 等待输入 2FA 两步验证云密码
	StepConnected        LoginStep = "connected"         // 登录成功
	StepFailed           LoginStep = "failed"            // 登录失败或已超时
)

// AccessHash 是 MTProto 对端访问哈希（64 位有符号整数），在 JSON 中以十进制字符串保存，避免 53 位浮点截断。
type AccessHash int64

// MarshalJSON 将 AccessHash 编码为十进制 JSON 字符串。
func (h AccessHash) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(h), 10))
}

// UnmarshalJSON 将十进制 JSON 字符串或 JSON 数字解析为 AccessHash。
func (h *AccessHash) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		*h = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			*h = 0
			return nil
		}
		v, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return fmt.Errorf("parse telegram access_hash: %w", err)
		}
		*h = AccessHash(v)
		return nil
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		*h = AccessHash(v)
		return nil
	}
	// JSONB 经 map[string]any 读取时超长整数会被解码为科学计数法浮点数；低位已失真，归零以便后续自动刷新。
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		*h = 0
		return nil
	}
	return fmt.Errorf("invalid telegram access_hash: %s", s)
}

// Peer 表示一个 Telegram 1:1 单聊、群聊或广播频道对端的 MTProto 访问元数据。
type Peer struct {
	ExternalChatID   string     `json:"external_chat_id,omitempty"`
	PeerType         string     `json:"peer_type"`
	PeerID           int64      `json:"peer_id"`
	AccessHash       AccessHash `json:"access_hash,omitempty"`
	Title            string     `json:"title,omitempty"`
	Username         string     `json:"username,omitempty"`
	IsGroup          bool       `json:"is_group"`
	IsBroadcast      bool       `json:"is_broadcast,omitempty"`
	CanPost          bool       `json:"can_post,omitempty"`
	ParticipantCount int        `json:"participant_count,omitempty"`
	PhotoID          string     `json:"photo_id,omitempty"`
	PhotoDC          int        `json:"photo_dc,omitempty"`
	PhotoKnown       bool       `json:"photo_known,omitempty"`
}

// FormatPeerKey 生成稳定的外部对话唯一标识（tg:user:<id> / tg:chat:<id> / tg:channel:<id>）。
func FormatPeerKey(peerType string, peerID int64) string {
	return fmt.Sprintf("tg:%s:%d", peerType, peerID)
}

// ParsePeerKey 从 tg:<type>:<id> 还原对端类型与数字 ID。
func ParsePeerKey(extChatID string) (string, int64, bool) {
	parts := strings.Split(strings.TrimSpace(extChatID), ":")
	if len(parts) != 3 || parts[0] != "tg" {
		return "", 0, false
	}
	if parts[1] != "user" && parts[1] != "chat" && parts[1] != "channel" {
		return "", 0, false
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id == 0 {
		return "", 0, false
	}
	return parts[1], id, true
}

// PeerKeyFromTG 将 MTProto tg.PeerClass 转换为 (external_chat_id, peer_type, peer_id, ok)。
func PeerKeyFromTG(p tg.PeerClass) (string, string, int64, bool) {
	switch v := p.(type) {
	case *tg.PeerUser:
		return FormatPeerKey("user", v.UserID), "user", v.UserID, true
	case *tg.PeerChat:
		return FormatPeerKey("chat", v.ChatID), "chat", v.ChatID, true
	case *tg.PeerChannel:
		return FormatPeerKey("channel", v.ChannelID), "channel", v.ChannelID, true
	default:
		return "", "", 0, false
	}
}

// ToInputPeer 将 Peer 转换为 MTProto 请求使用的 tg.InputPeerClass。
func (p Peer) ToInputPeer() (tg.InputPeerClass, error) {
	switch p.PeerType {
	case "user":
		return &tg.InputPeerUser{UserID: p.PeerID, AccessHash: int64(p.AccessHash)}, nil
	case "chat":
		return &tg.InputPeerChat{ChatID: p.PeerID}, nil
	case "channel":
		return &tg.InputPeerChannel{ChannelID: p.PeerID, AccessHash: int64(p.AccessHash)}, nil
	default:
		return nil, fmt.Errorf("unsupported telegram peer type %q", p.PeerType)
	}
}

// ToInputChannel 将超级群/频道 Peer 转换为 MTProto 的 tg.InputChannel。
func (p Peer) ToInputChannel() (*tg.InputChannel, error) {
	if p.PeerType != "channel" {
		return nil, fmt.Errorf("peer %q is not a telegram channel", p.PeerType)
	}
	return &tg.InputChannel{ChannelID: p.PeerID, AccessHash: int64(p.AccessHash)}, nil
}

// ScopeKey 返回该 Peer 的外部消息 ID 命名空间：
// 单聊和普通群共用账号全局消息 ID 空间（"account"），超级群与频道使用独立命名空间（"channel:<id>"）。
func (p Peer) ScopeKey() string {
	if p.PeerType == "channel" {
		return ChannelScopeKey(p.PeerID)
	}
	return "account"
}

// ChannelScopeKey 返回指定超级群/频道 ID 对应的外部消息命名空间。
func ChannelScopeKey(channelID int64) string {
	return fmt.Sprintf("channel:%d", channelID)
}

// FormatExternalMessageID 生成由外部会话标识与 Telegram 消息编号组成的统一消息标识。
func FormatExternalMessageID(extChatID string, msgID int) string {
	return extChatID + ":" + strconv.Itoa(msgID)
}

// ParseExternalMessageID 从 "<extChatID>:<msgID>" 或纯 "<msgID>" 中解析出 Telegram 消息数字 ID。
func ParseExternalMessageID(extID string) (int, bool) {
	trimmed := strings.TrimSpace(extID)
	if trimmed == "" {
		return 0, false
	}
	if idx := strings.LastIndex(trimmed, ":"); idx >= 0 {
		if idx+1 >= len(trimmed) {
			return 0, false
		}
		trimmed = strings.TrimSpace(trimmed[idx+1:])
	}
	id, err := strconv.Atoi(trimmed)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// MuteState 表示 Telegram 对话通知设置相对于全局默认规则的三态静音覆盖状态。
type MuteState string

const (
	MuteDefault MuteState = "default" // 继承账号对应类别（单聊/群聊）的全局默认通知设置
	MuteMuted   MuteState = "muted"   // 明确开启静音
	MuteUnmuted MuteState = "unmuted" // 明确开启提醒（覆盖全局静音）
)

// NotifyDefaults 是 Telegram 个人号在官方客户端中的全局默认静音策略。
type NotifyDefaults struct {
	UsersMuted      bool `json:"users_muted"`      // 全部 1:1 单聊（inputNotifyUsers）是否默认静音
	ChatsMuted      bool `json:"chats_muted"`      // 全部普通群与超级群（inputNotifyChats）是否默认静音
	BroadcastsMuted bool `json:"broadcasts_muted"` // 全部广播频道（inputNotifyBroadcasts）是否默认静音
}

// Resolve 结合全局默认策略与单对话覆写状态计算该对话当前是否静音。
func (d NotifyDefaults) Resolve(isGroup bool, override MuteState) bool {
	return d.ResolvePeer(isGroup, false, override)
}

// ResolvePeer 结合全局默认策略与单对话覆写状态计算该对端当前是否静音（区分单聊、群聊与广播频道）。
func (d NotifyDefaults) ResolvePeer(isGroup, isBroadcast bool, override MuteState) bool {
	switch override {
	case MuteMuted:
		return true
	case MuteUnmuted:
		return false
	default:
		if isBroadcast {
			return d.BroadcastsMuted
		}
		if isGroup {
			return d.ChatsMuted
		}
		return d.UsersMuted
	}
}

// NotifyScope 表示 Telegram 通知设置实时变更的作用范围。
type NotifyScope string

const (
	NotifyScopePeer       NotifyScope = "peer"       // 单个 1:1 单聊、群聊或广播频道的通知设置变更
	NotifyScopeUsers      NotifyScope = "users"      // 全部 1:1 单聊的全局默认通知设置变更
	NotifyScopeChats      NotifyScope = "chats"      // 全部普通群与超级群的全局默认通知设置变更
	NotifyScopeBroadcasts NotifyScope = "broadcasts" // 全部广播频道的全局默认通知设置变更
)

// NotifyUpdate 是从 MTProto UpdateNotifySettings 解析出的静音设置实时变更事件。
type NotifyUpdate struct {
	Scope          NotifyScope
	ExternalChatID string    // Scope == NotifyScopePeer 时的外部会话标识
	IsGroup        bool      // Scope == NotifyScopePeer 时是否为群聊
	State          MuteState // 单对话为三态覆盖；全局级中 MuteMuted 表示默认静音，其余表示默认提醒
}

// ReadInboxUpdate 是从 MTProto UpdateReadHistoryInbox / UpdateReadChannelInbox 解析出的入站已读水位变更事件。
type ReadInboxUpdate struct {
	ExternalChatID string // 外部会话标识（tg:user:<id> / tg:chat:<id> / tg:channel:<id>）
	ScopeKey       string // 外部消息命名空间（"account" 或 "channel:<id>"）
	MaxID          int    // Telegram 中已读的最大入站消息编号
}

// AttachmentKind 是入站或出站媒体附件的类别。
type AttachmentKind string

const (
	AttachmentImage AttachmentKind = "image"
	AttachmentVideo AttachmentKind = "video"
	AttachmentAudio AttachmentKind = "audio"
	AttachmentFile  AttachmentKind = "file"
)

// Attachment 是发出到 Telegram 的媒体附件元数据。
type Attachment struct {
	ID          string // 附件 ID
	FileID      string // 主文件 ID
	ThumbFileID string // 封面缩略图文件 ID
	Kind        string // "image"、"video"、"audio" 或 "file"
	Filename    string // 原始文件名
	ContentType string // MIME 类型
	Size        int64  // 文件大小（字节）
	Width       int    // 图片或视频宽度（像素）
	Height      int    // 图片或视频高度（像素）
	DurationMs  int    // 音频或视频时长（毫秒）
	IsVoice     bool   // 是否为语音条消息
	URL         string // 可选公开地址
	ThumbURL    string // 可选封面缩略图地址
}

// FetchedMedia 是按外部引用流式下载到的媒体流与提示信息，调用方负责关闭 Body。
type FetchedMedia struct {
	Body         io.ReadCloser // 媒体正文流
	Filename     string        // 推断的文件名
	ContentType  string        // 声明的 MIME 类型
	Size         int64         // 已知字节数；未知时为 -1
	RefreshedRef func() string // 下载期间若刷新了远端媒体引用，读完流后调用返回最新引用
}

// Mention 描述消息正文中结构化的 @ 提及及其 UTF-16 偏移区间。
type Mention struct {
	ActorType  string `json:"actor_type"`
	ActorID    string `json:"actor_id,omitempty"`
	ExternalID string `json:"external_id,omitempty"`
	Username   string `json:"username,omitempty"`
	Name       string `json:"name"`
	Offset     int    `json:"offset,omitempty"`
	Length     int    `json:"length,omitempty"`
}

// Link 描述消息正文中结构化的链接区间及其目标地址（UTF-16 偏移）。
type Link struct {
	URL    string `json:"url"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

// ForwardOrigin 描述转发消息的来源元数据。
type ForwardOrigin struct {
	FromName       string     `json:"from_name,omitempty"`
	FromExternalID string     `json:"from_external_id,omitempty"`
	FromUsername   string     `json:"from_username,omitempty"`
	FromKind       string     `json:"from_kind,omitempty"`
	ChannelPostID  int        `json:"channel_post_id,omitempty"`
	PostAuthor     string     `json:"post_author,omitempty"`
	OriginalDate   *time.Time `json:"original_date,omitempty"`
}

// BotCommand 描述从 Telegram 群组读取到的机器人斜杠命令。
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	BotID       string `json:"bot_id"`
	BotName     string `json:"bot_name"`
	BotUsername string `json:"bot_username,omitempty"`
}

// CanonicalReactionEmoji 规范化表情标识：保留自定义与付费标识，对标准 Unicode 表情去除变体选择符 U+FE0F。
func CanonicalReactionEmoji(emoji string) string {
	s := strings.TrimSpace(emoji)
	if s == "" || s == ReactionPaidKey || strings.HasPrefix(s, ReactionCustomPrefix) {
		return s
	}
	return strings.ReplaceAll(s, "\uFE0F", "")
}

// ReactionActor 描述做出表情回应的外部用户。
type ReactionActor struct {
	ExternalID string `json:"external_id"`
	Name       string `json:"name,omitempty"`
	Username   string `json:"username,omitempty"`
	IsSelf     bool   `json:"is_self,omitempty"`
	PhotoID    string `json:"photo_id,omitempty"`
	PhotoDC    int    `json:"photo_dc,omitempty"`
	PhotoKnown bool   `json:"photo_known,omitempty"`
	AccessHash int64  `json:"access_hash,omitempty"`
}

// ReactionSnapshot 描述消息上某一种表情回应的当前权威计数与自身状态。
type ReactionSnapshot struct {
	Emoji            string          `json:"emoji"`
	Display          string          `json:"display,omitempty"`
	Count            int             `json:"count"`
	ReactedByChannel bool            `json:"reacted_by_channel"`
	ChosenOrder      *int            `json:"chosen_order,omitempty"`
	RecentActors     []ReactionActor `json:"recent_actors,omitempty"`
}

// GroupMemberRole 描述外部群成员角色。
type GroupMemberRole string

const (
	GroupRoleOwner  GroupMemberRole = "owner"
	GroupRoleAdmin  GroupMemberRole = "admin"
	GroupRoleMember GroupMemberRole = "member"
)

// GroupParticipant 描述外部群参与者信息。
type GroupParticipant struct {
	ExternalID string `json:"external_id"`
	Username   string `json:"username,omitempty"`
	Name       string `json:"name"`
	AvatarURL  string `json:"avatar_url,omitempty"`
	AccessHash int64  `json:"access_hash,omitempty"`
	IsBot      bool   `json:"is_bot,omitempty"`
	PhotoID    string `json:"photo_id,omitempty"`
	PhotoDC    int    `json:"photo_dc,omitempty"`
	PhotoKnown bool   `json:"photo_known,omitempty"`
}

// ExternalMemberSummary 描述从外部群聊拉取到的一名群成员概要。
type ExternalMemberSummary struct {
	ExternalID string          `json:"external_id"`
	Name       string          `json:"name"`
	Username   string          `json:"username,omitempty"`
	AvatarURL  string          `json:"avatar_url,omitempty"`
	Role       GroupMemberRole `json:"role,omitempty"`
	Rank       string          `json:"rank,omitempty"`
	AccessHash int64           `json:"access_hash,omitempty"`
	IsBot      bool            `json:"is_bot,omitempty"`
	IsSelf     bool            `json:"is_self,omitempty"`
	Verified   bool            `json:"verified,omitempty"`
	Scam       bool            `json:"scam,omitempty"`
	Fake       bool            `json:"fake,omitempty"`
	Premium    bool            `json:"premium,omitempty"`
	PhotoID    string          `json:"photo_id,omitempty"`
	PhotoDC    int             `json:"photo_dc,omitempty"`
	PhotoKnown bool            `json:"photo_known,omitempty"`
}

// ExternalMemberListResult 描述外部群聊成员列表拉取结果。
type ExternalMemberListResult struct {
	Members            []ExternalMemberSummary `json:"members,omitempty"`
	TotalCount         int                     `json:"total_count,omitempty"`
	ParticipantsHidden bool                    `json:"participants_hidden,omitempty"`
}

// ExternalMemberProfile 描述外部群聊成员的详细资料。
type ExternalMemberProfile struct {
	ExternalID            string          `json:"external_id"`
	Name                  string          `json:"name"`
	FirstName             string          `json:"first_name,omitempty"`
	LastName              string          `json:"last_name,omitempty"`
	Username              string          `json:"username,omitempty"`
	Phone                 string          `json:"phone,omitempty"`
	About                 string          `json:"about,omitempty"`
	AvatarURL             string          `json:"avatar_url,omitempty"`
	Role                  GroupMemberRole `json:"role,omitempty"`
	Rank                  string          `json:"rank,omitempty"`
	AccessHash            int64           `json:"access_hash,omitempty"`
	IsBot                 bool            `json:"is_bot,omitempty"`
	IsSelf                bool            `json:"is_self,omitempty"`
	Deleted               bool            `json:"deleted,omitempty"`
	Verified              bool            `json:"verified,omitempty"`
	Scam                  bool            `json:"scam,omitempty"`
	Fake                  bool            `json:"fake,omitempty"`
	Premium               bool            `json:"premium,omitempty"`
	Blocked               bool            `json:"blocked,omitempty"`
	ContactRequirePremium bool            `json:"contact_require_premium,omitempty"`
	CommonChatsCount      int             `json:"common_chats_count,omitempty"`
	PhotoID               string          `json:"photo_id,omitempty"`
	PhotoDC               int             `json:"photo_dc,omitempty"`
	PhotoKnown            bool            `json:"photo_known,omitempty"`
}

// LinkTargetKind 描述外部链接指向的目标对象类型。
type LinkTargetKind string

const (
	LinkTargetGroup     LinkTargetKind = "group"
	LinkTargetUser      LinkTargetKind = "user"
	LinkTargetBroadcast LinkTargetKind = "broadcast"
	LinkTargetBot       LinkTargetKind = "bot"
	LinkTargetOther     LinkTargetKind = "other"
)

// ExternalLinkTarget 描述外部链接解析出的预览目标信息。
type ExternalLinkTarget struct {
	Kind             LinkTargetKind `json:"kind"`
	Title            string         `json:"title,omitempty"`
	Username         string         `json:"username,omitempty"`
	About            string         `json:"about,omitempty"`
	ParticipantCount int            `json:"participant_count,omitempty"`
	Verified         bool           `json:"verified,omitempty"`
	Scam             bool           `json:"scam,omitempty"`
	Fake             bool           `json:"fake,omitempty"`
	RequestNeeded    bool           `json:"request_needed,omitempty"`
	AlreadyJoined    bool           `json:"already_joined,omitempty"`
}

// ChannelMeta 保存从持久化表读出的频道元信息。
// IsMegagroup 为指针以区分“未知(nil)”与“明确为超级群/广播频道”。
type ChannelMeta struct {
	AccessHash  int64
	IsMegagroup *bool
}

// DialogEntry 是从 MTProto MessagesGetDialogs 解析出的一个 Telegram 对话及其目录、置顶、最近消息与已读水位。
type DialogEntry struct {
	Peer                 Peer
	FolderID             int
	Pinned               bool
	TopMessageID         int
	LastMessage          *IncomingMessage
	LastMessageAt        *time.Time
	NotifyMute           MuteState
	ReadInboxMaxID       int
	UnreadReactionsCount int
}

// DialogsPageRequest 描述单次 MTProto MessagesGetDialogs 分页请求参数。
type DialogsPageRequest struct {
	FolderID   int
	OffsetDate int
	OffsetID   int
	OffsetPeer Peer
	Limit      int
}

// DialogsPage 是单次 MessagesGetDialogs 响应解析出的一页对话与下一页游标。
type DialogsPage struct {
	Entries        []DialogEntry
	HasMore        bool
	NextOffsetDate int
	NextOffsetID   int
	NextOffsetPeer Peer
}

// HistoryPage 是从 MTProto MessagesGetHistory 解析出的一页历史消息及基于原始响应的翻页水位信息。
type HistoryPage struct {
	Messages    []IncomingMessage `json:"messages,omitempty"`
	RawCount    int               `json:"raw_count"`
	OldestMsgID int               `json:"oldest_msg_id"`
	NewestMsgID int               `json:"newest_msg_id"`
	RawNewer    int               `json:"raw_newer"`
	Exhausted   bool              `json:"exhausted"`
}

// MemSessionStorage 在内存里暂存 MTProto 会话字节，适用于交互式登录或单元测试。
type MemSessionStorage struct {
	mu   sync.Mutex
	data []byte
}

// LoadSession 读取内存中的 MTProto 会话数据。
func (m *MemSessionStorage) LoadSession(_ context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data) == 0 {
		return nil, session.ErrNotFound
	}
	return bytes.Clone(m.data), nil
}

// StoreSession 保存内存中的 MTProto 会话数据。
func (m *MemSessionStorage) StoreSession(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = bytes.Clone(data)
	return nil
}

// Bytes 返回内存会话数据的副本。
func (m *MemSessionStorage) Bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return bytes.Clone(m.data)
}
