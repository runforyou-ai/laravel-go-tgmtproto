package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/gotd/td/session"
	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/downloader/fileref"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"rsc.io/qr"
)

// TelegramProfile 是成功登录后的 Telegram 个人号基础资料。
type TelegramProfile struct {
	UserID      int64
	Phone       string
	Username    string
	DisplayName string
	Premium     bool
}

// LoginState 是交互式登录驱动器当前的快照状态。
type LoginState struct {
	Step         LoginStep
	QRDataURL    string
	QRExpiresAt  *time.Time
	PasswordHint string
	Error        string
	Profile      TelegramProfile
	SessionData  []byte
}

// IncomingMedia 是从 MTProto 消息中提取的一个入站媒体附件元数据与下载引用。
type IncomingMedia struct {
	Kind           AttachmentKind
	Filename       string
	ContentType    string
	Size           int64
	Width          int
	Height         int
	DurationMs     int
	IsVoice        bool
	SourceRef      string
	ThumbSourceRef string
	AutoFetch      bool
}

// IncomingMessage 是从 MTProto 实时更新或历史拉取中解析出的一条 Telegram 消息。
type IncomingMessage struct {
	ExternalChatID   string
	Peer             Peer // 该消息所属对端的访问元数据（由 MTProto 实体解析）
	MessageID        int
	SenderID         string // 发送者的渠道外部标识，如 tg:user:12345
	SenderName       string
	SenderUsername   string
	SenderAccessHash int64
	SenderPhotoID    string
	SenderPhotoDC    int
	SenderPhotoKnown bool
	ReplyToMsgID     int // 可选：同会话内被引用回复的 Telegram 消息编号
	Text             string
	Mentions         []Mention
	Links            []Link
	Reactions        []ReactionSnapshot
	FromOwner        bool
	Mentioned        bool // 群聊中是否 @ 提及或回复了当前账号
	ForwardedFrom    *ForwardOrigin
	NoForwards       bool // 对端对话或单条消息开启了禁止转发保护
	Media            []IncomingMedia
	CreatedAt        time.Time
	EditedAt         *time.Time // 可选：该消息在 Telegram 中最近一次编辑时间
}

// ForwardedMessageInfo 描述 MTProto messages.forwardMessages 返回的单条已转发消息结果。
type ForwardedMessageInfo struct {
	SourceMessageID int            `json:"source_message_id"`
	MessageID       int            `json:"message_id"`
	ForwardedFrom   *ForwardOrigin `json:"forwarded_from,omitempty"`
	CreatedAt       time.Time      `json:"created_at,omitempty"`
}

// MessageEditEvent 是 MTProto 实时收到的消息编辑事件（单聊、普通群或超级群）。
type MessageEditEvent struct {
	ScopeKey  string
	MessageID int
	IsGroup   bool
	Mentioned bool // 群聊编辑后的消息是否 @ 提及或回复了当前账号
	Text      string
	Mentions  []Mention
	Links     []Link
	EditedAt  time.Time
}

// MessageDeleteEvent 是 MTProto 实时收到的消息删除事件（单聊/普通群按 ScopeKey="account" 定位，超级群按 "channel:<id>" 定位）。
type MessageDeleteEvent struct {
	ScopeKey   string
	MessageIDs []int
}

// MessageReactionsEvent 是 MTProto 实时收到的消息表情回应变化事件。
type MessageReactionsEvent struct {
	ScopeKey       string
	ExternalChatID string
	MsgID          int
	Reactions      []ReactionSnapshot
	Min            bool
}

// PeerPhotoEvent 是 MTProto 实时收到的联系人或群聊头像变更事件。
type PeerPhotoEvent struct {
	ExternalPeerID string
	PhotoID        string
	PhotoDC        int
	PhotoKnown     bool
	AccessHash     int64
}

// DownloadedPhoto 是从 MTProto 下载到的对端头像内容与远端标识。
type DownloadedPhoto struct {
	Data        []byte
	ContentType string
	PhotoID     int64
	DCID        int
	Empty       bool
}

// OutgoingEntity 描述发出或编辑 Telegram 消息时附带的文本实体（当前支持 @ 提及用户名与 @ 指定用户）。
type OutgoingEntity struct {
	Type       string `json:"type"` // mention 或 mention_name
	Offset     int    `json:"offset"`
	Length     int    `json:"length"`
	UserID     int64  `json:"user_id,omitempty"`
	AccessHash int64  `json:"access_hash,omitempty"`
}

// GroupReactionsMeta 描述 Telegram 群组开放的表情回应能力与白名单。
type GroupReactionsMeta struct {
	Available []string `json:"available,omitempty"`
	Disabled  bool     `json:"disabled,omitempty"`
}

// CheckedChatInvite 是 MTProto messages.checkChatInvite 返回的群邀请预览结果。
type CheckedChatInvite struct {
	AlreadyJoined   bool
	IsBroadcast     bool
	RequiresPayment bool
	Peer            *Peer
	Target          ExternalLinkTarget
}

// ResolvedUsername 是 MTProto contacts.resolveUsername 返回的对端解析结果。
type ResolvedUsername struct {
	AlreadyJoined bool
	IsBroadcast   bool
	IsBot         bool
	Unsupported   bool
	RequestNeeded bool
	Peer          *Peer
	Target        ExternalLinkTarget
}

// JoinedChatResult 是 MTProto 加入私有邀请群或公开超级群后的结构化结果。
type JoinedChatResult struct {
	Peer            *Peer
	IsBroadcast     bool
	PendingApproval bool
	WebViewRequired bool
	PaymentRequired bool
}

// LoginDriver 封装一次交互式登录（扫码或手机号）的后台 MTProto 生命周期，支持在测试中替换模拟实现。
type LoginDriver interface {
	State() LoginState
	SubmitCode(ctx context.Context, code string) (LoginState, error)
	SubmitPassword(ctx context.Context, password string) (LoginState, error)
	Close()
}

// LiveClient 封装单个已连接 Telegram 个人号的 MTProto 操作，供同步对话列表、静音状态、群机器人命令、成员查询、按需分页拉历史、媒体下载、发送、编辑、删除与表情回应使用。
type LiveClient interface {
	SelfPremium() bool
	ListDialogsPage(ctx context.Context, req DialogsPageRequest) (DialogsPage, error)
	FetchHistory(ctx context.Context, peer Peer, offsetID int, limit int) (HistoryPage, error)
	FetchNewerHistory(ctx context.Context, peer Peer, afterID int, limit int) (HistoryPage, error)
	ListGroupBotCommands(ctx context.Context, peer Peer) ([]BotCommand, error)
	DownloadMedia(ctx context.Context, ref string, maxBytes int64) (*FetchedMedia, error)
	DownloadPeerPhoto(ctx context.Context, peer Peer, groupPeer Peer, hintMsgID int, photoID int64, dcID int, big bool) (*DownloadedPhoto, error)
	SendText(ctx context.Context, peer Peer, text string, replyToMsgID int, randomID int64, entities []OutgoingEntity) (int, error)
	SendMedia(ctx context.Context, peer Peer, att Attachment, data io.Reader, caption string, replyToMsgID int, randomID int64, entities []OutgoingEntity) (int, error)
	EditMessage(ctx context.Context, peer Peer, msgID int, text string, entities []OutgoingEntity) (time.Time, error)
	DeleteMessages(ctx context.Context, peer Peer, msgIDs []int, revoke bool) error
	ForwardMessages(ctx context.Context, fromPeer, toPeer Peer, msgIDs []int, randomIDs []int64, dropAuthor bool) ([]ForwardedMessageInfo, error)
	SendReaction(ctx context.Context, peer Peer, msgID int, emojis []string) ([]ReactionSnapshot, error)
	GetMessageReactions(ctx context.Context, peer Peer, msgID int) ([]ReactionSnapshot, error)
	GetMessagesReactions(ctx context.Context, peer Peer, msgIDs []int) (map[int][]ReactionSnapshot, error)
	GetUnreadReactions(ctx context.Context, peer Peer, limit int) ([]IncomingMessage, error)
	GetAvailableReactions(ctx context.Context) ([]string, error)
	SearchGroupParticipants(ctx context.Context, peer Peer, query string, limit int) ([]GroupParticipant, *GroupReactionsMeta, error)
	ListExternalGroupMembers(ctx context.Context, peer Peer, query string, limit int) (*ExternalMemberListResult, *GroupReactionsMeta, error)
	GetExternalMemberProfile(ctx context.Context, groupPeer Peer, userID int64, accessHash int64, username string, hintMsgID int) (*ExternalMemberProfile, error)
	GetNotifyDefaults(ctx context.Context) (NotifyDefaults, error)
	GetPeerMuteState(ctx context.Context, peer Peer) (MuteState, error)
	SetPeerMuted(ctx context.Context, peer Peer, muted bool) error
	MarkReadHistory(ctx context.Context, peer Peer, maxID int) error
	CheckChatInvite(ctx context.Context, hash string) (CheckedChatInvite, error)
	ImportChatInvite(ctx context.Context, hash string) (JoinedChatResult, error)
	ResolveUsername(ctx context.Context, username string) (ResolvedUsername, error)
	JoinChannel(ctx context.Context, peer Peer) (JoinedChatResult, error)
}

// UpdateStateStore 统一封装 gotd updates.Manager 与频道元信息的持久化能力。
type UpdateStateStore interface {
	updates.StateStorage
	updates.ChannelAccessHasher
	updates.UserAccessHasher
	RecordChannelMeta(ctx context.Context, tgChannelID int64, accessHash int64, isMegagroup bool) error
	ResolveChannelMeta(ctx context.Context, tgChannelID int64) (ChannelMeta, bool, error)
}

// AccountCallbacks 是长连接运行期间由 MTProto 后端回调的实时事件钩子与状态存储依赖。
type AccountCallbacks struct {
	OnMessage          func(context.Context, IncomingMessage) error
	OnMessageEdited    func(context.Context, MessageEditEvent) error
	OnMessagesDeleted  func(context.Context, MessageDeleteEvent) error
	OnMessageReactions func(context.Context, MessageReactionsEvent) error
	OnNotify           func(context.Context, NotifyUpdate) error
	OnReadInbox        func(context.Context, ReadInboxUpdate) error
	OnBotCommands      func(context.Context, string)
	OnPeerPhotoChanged func(context.Context, PeerPhotoEvent) error
	OnReady            func(LiveClient)
	OnStateGap         func(reason string)
	OnChannelGap       func(channelID int64, accessHash int64, topMsgID int)
	StateStore         UpdateStateStore
}

// Backend 抽象底层 MTProto 运行时，默认使用纯 Go 的 GotdBackend（github.com/gotd/td）。
type Backend interface {
	StartPhoneLogin(ctx context.Context, cfg Config, phone string) (LoginDriver, error)
	StartQRLogin(ctx context.Context, cfg Config) (LoginDriver, error)
	RunAccount(ctx context.Context, cfg Config, storage session.Storage, cb AccountCallbacks) error
	RunOneShot(ctx context.Context, cfg Config, storage session.Storage, fn func(context.Context, LiveClient) error) error
}

// GotdBackend 是基于纯 Go github.com/gotd/td 的默认 MTProto 实现。
type GotdBackend struct{}

// NewGotdBackend 返回纯 Go MTProto 后端。
func NewGotdBackend() Backend { return GotdBackend{} }

// gotdOptions 按 Config 构造 gotd.Options；配置了 SOCKS5 代理时通过 DialTelegram 拨号。
func gotdOptions(cfg Config, storage session.Storage, handler gotd.UpdateHandler, noUpdates bool) gotd.Options {
	opts := gotd.Options{
		SessionStorage: storage,
		UpdateHandler:  handler,
		NoUpdates:      noUpdates,
	}
	if proxyURL := strings.TrimSpace(cfg.ProxyURL); proxyURL != "" || cfg.BaseDialer != nil {
		opts.Resolver = dcs.Plain(dcs.PlainOptions{
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return Dial(ctx, proxyURL, network, addr, cfg.BaseDialer)
			},
		})
	}
	return opts
}

// StartPhoneLogin 启动后台 MTProto 客户端并向手机号 phone 发送登录验证码。
func (GotdBackend) StartPhoneLogin(ctx context.Context, cfg Config, phone string) (LoginDriver, error) {
	d := newGotdLoginDriver(cfg, LoginModePhone, phone)
	if err := d.waitInitial(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// StartQRLogin 启动后台 MTProto 客户端并生成首个扫码登录二维码。
func (GotdBackend) StartQRLogin(ctx context.Context, cfg Config) (LoginDriver, error) {
	d := newGotdLoginDriver(cfg, LoginModeQR, "")
	if err := d.waitInitial(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// RunAccount 为已授权的 Telegram 个人号建立长连接，监听 1:1 单聊与群聊新消息及通知静音设置变更并保持 LiveClient 可用。
// 通过 updates.Manager 维护 pts/qts/channel pts，重连时从服务端补齐离线期间遗漏的更新。
func (GotdBackend) RunAccount(ctx context.Context, cfg Config, storage session.Storage, cb AccountCallbacks) error {
	var selfID atomic.Int64
	var liveRef atomic.Pointer[gotdLiveClient]
	var stateStorage updates.StateStorage
	var accessHasher updates.ChannelAccessHasher = newMemChannelAccessHasher()
	var userHasher updates.UserAccessHasher
	if cb.StateStore != nil {
		stateStorage = cb.StateStore
		accessHasher = cb.StateStore
		userHasher = cb.StateStore
	}
	dispatcher := tg.NewUpdateDispatcher()
	dispatcher.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		if cb.OnMessage == nil {
			return nil
		}
		msg, ok := parseTGMessage(u.Message, e, selfID.Load(), true, nil)
		if !ok {
			return nil
		}
		return cb.OnMessage(ctx, msg)
	})
	dispatcher.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		if cb.StateStore != nil {
			for _, ch := range e.Channels {
				if ch != nil && ch.ID > 0 {
					if err := cb.StateStore.RecordChannelMeta(ctx, ch.ID, ch.AccessHash, ch.Megagroup); err != nil {
						slog.WarnContext(ctx, "record telegram channel meta failed", "channel_id", ch.ID, "error", err)
					}
				}
			}
		}
		if cb.OnMessage == nil {
			return nil
		}
		var resolver func(int64) (int64, bool, bool)
		if cb.StateStore != nil {
			resolver = func(channelID int64) (int64, bool, bool) {
				meta, ok, err := cb.StateStore.ResolveChannelMeta(ctx, channelID)
				if err != nil {
					slog.WarnContext(ctx, "resolve telegram channel meta failed", "channel_id", channelID, "error", err)
					return 0, false, false
				}
				if !ok || meta.IsMegagroup == nil {
					return 0, false, false
				}
				return meta.AccessHash, *meta.IsMegagroup, true
			}
		}
		msg, ok := parseTGMessage(u.Message, e, selfID.Load(), true, resolver)
		if !ok {
			return nil
		}
		return cb.OnMessage(ctx, msg)
	})
	handleReactions := func(ctx context.Context, e tg.Entities, peerTG tg.PeerClass, msgID int, mr tg.MessageReactions) error {
		if cb.OnMessageReactions == nil || peerTG == nil || msgID <= 0 {
			return nil
		}
		extChatID, peerType, peerID, ok := PeerKeyFromTG(peerTG)
		if !ok {
			return nil
		}
		peer := Peer{
			ExternalChatID: extChatID,
			PeerType:       peerType,
			PeerID:         peerID,
			IsGroup:        peerType == "chat" || peerType == "channel",
		}
		switch peerType {
		case "user":
			if usr := e.Users[peerID]; usr != nil {
				peer.AccessHash = AccessHash(usr.AccessHash)
			}
		case "channel":
			if ch := e.Channels[peerID]; ch != nil {
				peer.AccessHash = AccessHash(ch.AccessHash)
			}
		}
		uid := selfID.Load()
		if peer.AccessHash == 0 && cb.StateStore != nil && uid > 0 {
			switch peerType {
			case "user":
				if ah, found, err := cb.StateStore.GetUserAccessHash(ctx, uid, peerID); err == nil && found {
					peer.AccessHash = AccessHash(ah)
				}
			case "channel":
				if ah, found, err := cb.StateStore.GetChannelAccessHash(ctx, uid, peerID); err == nil && found {
					peer.AccessHash = AccessHash(ah)
				}
			}
		}
		snaps := parseTGReactions(mr, e.Users, uid)
		isMin := mr.Min
		if isMin {
			if cli := liveRef.Load(); cli != nil && (peerType == "chat" || peer.AccessHash != 0) {
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				fullSnaps, rerr := cli.GetMessageReactions(rctx, peer, msgID)
				cancel()
				if rerr == nil {
					snaps = fullSnaps
					isMin = false
				} else {
					slog.WarnContext(ctx, "fetch full telegram reactions on min update failed",
						"peer", extChatID, "msg_id", msgID, "error", rerr)
				}
			}
		} else if cli := liveRef.Load(); cli != nil && len(snaps) > 0 {
			snaps = cli.enrichReactionDisplays(ctx, snaps)
		}
		return cb.OnMessageReactions(ctx, MessageReactionsEvent{
			ScopeKey:       peer.ScopeKey(),
			ExternalChatID: extChatID,
			MsgID:          msgID,
			Reactions:      snaps,
			Min:            isMin,
		})
	}
	dispatcher.OnEditMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
		if cb.OnMessageEdited != nil {
			if ev, ok := parseTGEditEvent(u.Message, e); ok {
				if err := cb.OnMessageEdited(ctx, ev); err != nil {
					return err
				}
			}
		}
		if msg, ok := u.Message.(*tg.Message); ok && msg != nil {
			if mr, hasReactions := msg.GetReactions(); hasReactions {
				return handleReactions(ctx, e, msg.PeerID, msg.ID, mr)
			}
		}
		return nil
	})
	dispatcher.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		if cb.OnMessageEdited != nil {
			if ev, ok := parseTGEditEvent(u.Message, e); ok {
				if err := cb.OnMessageEdited(ctx, ev); err != nil {
					return err
				}
			}
		}
		if msg, ok := u.Message.(*tg.Message); ok && msg != nil {
			if mr, hasReactions := msg.GetReactions(); hasReactions {
				return handleReactions(ctx, e, msg.PeerID, msg.ID, mr)
			}
		}
		return nil
	})
	dispatcher.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		if cb.OnMessagesDeleted == nil || len(u.Messages) == 0 {
			return nil
		}
		return cb.OnMessagesDeleted(ctx, MessageDeleteEvent{
			ScopeKey:   "account",
			MessageIDs: u.Messages,
		})
	})
	dispatcher.OnDeleteChannelMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		if cb.OnMessagesDeleted == nil || len(u.Messages) == 0 {
			return nil
		}
		return cb.OnMessagesDeleted(ctx, MessageDeleteEvent{
			ScopeKey:   ChannelScopeKey(u.ChannelID),
			MessageIDs: u.Messages,
		})
	})
	dispatcher.OnMessageReactions(func(ctx context.Context, e tg.Entities, u *tg.UpdateMessageReactions) error {
		if u == nil {
			return nil
		}
		return handleReactions(ctx, e, u.Peer, u.MsgID, u.Reactions)
	})
	dispatcher.OnNotifySettings(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNotifySettings) error {
		if cb.OnNotify == nil {
			return nil
		}
		upd, ok := parseNotifyUpdate(u, time.Now().UTC())
		if !ok {
			return nil
		}
		return cb.OnNotify(ctx, upd)
	})
	dispatcher.OnReadHistoryInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadHistoryInbox) error {
		if cb.OnReadInbox == nil {
			return nil
		}
		upd, ok := parseReadHistoryInboxUpdate(u)
		if !ok {
			return nil
		}
		return cb.OnReadInbox(ctx, upd)
	})
	dispatcher.OnReadChannelInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadChannelInbox) error {
		if cb.OnReadInbox == nil {
			return nil
		}
		upd, ok := parseReadChannelInboxUpdate(u)
		if !ok {
			return nil
		}
		return cb.OnReadInbox(ctx, upd)
	})
	dispatcher.OnBotCommands(func(ctx context.Context, _ tg.Entities, u *tg.UpdateBotCommands) error {
		if cb.OnBotCommands == nil || u == nil || u.Peer == nil {
			return nil
		}
		if extChatID, _, _, ok := PeerKeyFromTG(u.Peer); ok {
			cb.OnBotCommands(ctx, extChatID)
		}
		return nil
	})
	dispatcher.OnUser(func(ctx context.Context, e tg.Entities, u *tg.UpdateUser) error {
		if cb.OnPeerPhotoChanged == nil || u == nil || u.UserID <= 0 {
			return nil
		}
		usr := e.Users[u.UserID]
		if usr == nil || usr.Self || usr.Bot || usr.Deleted || usr.ID == TelegramServiceUserID || (selfID.Load() > 0 && usr.ID == selfID.Load()) {
			return nil
		}
		pid, pdc, known := extractUserPhoto(usr)
		if !known {
			return nil
		}
		return cb.OnPeerPhotoChanged(ctx, PeerPhotoEvent{
			ExternalPeerID: FormatPeerKey("user", usr.ID),
			PhotoID:        pid,
			PhotoDC:        pdc,
			PhotoKnown:     true,
			AccessHash:     usr.AccessHash,
		})
	})
	dispatcher.OnChat(func(ctx context.Context, e tg.Entities, u *tg.UpdateChat) error {
		if cb.OnPeerPhotoChanged == nil || u == nil || u.ChatID <= 0 {
			return nil
		}
		ch := e.Chats[u.ChatID]
		if ch == nil || ch.Deactivated || ch.Left {
			return nil
		}
		pid, pdc, known := extractChatPhoto(ch.Photo, false)
		if !known {
			return nil
		}
		return cb.OnPeerPhotoChanged(ctx, PeerPhotoEvent{
			ExternalPeerID: FormatPeerKey("chat", ch.ID),
			PhotoID:        pid,
			PhotoDC:        pdc,
			PhotoKnown:     true,
		})
	})
	dispatcher.OnChannel(func(ctx context.Context, e tg.Entities, u *tg.UpdateChannel) error {
		if u == nil || u.ChannelID <= 0 {
			return nil
		}
		ch := e.Channels[u.ChannelID]
		if ch == nil {
			return nil
		}
		if accessHasher != nil && ch.AccessHash != 0 && selfID.Load() > 0 {
			_ = accessHasher.SetChannelAccessHash(ctx, selfID.Load(), ch.ID, ch.AccessHash)
		}
		if cb.StateStore != nil {
			if err := cb.StateStore.RecordChannelMeta(ctx, ch.ID, ch.AccessHash, ch.Megagroup); err != nil {
				slog.WarnContext(ctx, "record telegram channel meta failed", "channel_id", ch.ID, "error", err)
			}
		}
		if cb.OnPeerPhotoChanged == nil || ch.Left || (!ch.Megagroup && !ch.Broadcast) {
			return nil
		}
		pid, pdc, known := extractChatPhoto(ch.Photo, ch.Min)
		if !known {
			return nil
		}
		return cb.OnPeerPhotoChanged(ctx, PeerPhotoEvent{
			ExternalPeerID: FormatPeerKey("channel", ch.ID),
			PhotoID:        pid,
			PhotoDC:        pdc,
			PhotoKnown:     true,
			AccessHash:     ch.AccessHash,
		})
	})

	gapsCfg := updates.Config{
		Handler:                         dispatcher,
		Storage:                         stateStorage,
		AccessHasher:                    accessHasher,
		UserAccessHasher:                userHasher,
		MaxChannelDifferenceConcurrency: 1,
		BeforeRun:                       updates.BeforeRunBuffer,
	}
	if cb.OnStateGap != nil {
		gapsCfg.OnTooLong = func() {
			cb.OnStateGap("difference_too_long")
		}
		gapsCfg.OnLoadUserStateFailed = func() {
			cb.OnStateGap("load_user_state_failed")
		}
	}
	if cb.OnChannelGap != nil {
		gapsCfg.OnChannelGap = func(gap updates.ChannelGap) {
			cb.OnChannelGap(gap.ChannelID, gap.AccessHash, gap.TopMessage)
		}
		gapsCfg.OnLoadChannelStateFailed = func(channelID int64) {
			cb.OnChannelGap(channelID, 0, 0)
		}
	}
	gaps := updates.New(gapsCfg)
	client := gotd.NewClient(cfg.APIID, cfg.APIHash, gotdOptions(cfg, storage, gaps, false))
	err := client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("check telegram auth status: %w", err)
		}
		if !status.Authorized {
			return ErrNotConnected
		}
		self, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("get telegram self: %w", err)
		}
		selfID.Store(self.ID)
		live := &gotdLiveClient{
			client:                 client,
			avatarMaxBytes:         cfg.effectiveAvatarMaxBytes(),
			autoFetchAudioMaxBytes: cfg.effectiveAutoFetchAudioMaxBytes(),
			api:                    client.API(),
			selfID:                 self.ID,
			selfPremium:            self.Premium,
			gaps:                   gaps,
			accessHasher:           accessHasher,
			stateStore:             cb.StateStore,
		}
		liveRef.Store(live)
		if cb.OnReady != nil {
			cb.OnReady(live)
		}
		return gaps.Run(ctx, client.API(), self.ID, updates.AuthOptions{
			Forget: false,
		})
	})
	if IsAuthRevokedError(err) {
		return fmt.Errorf("%w: %w", ErrNotConnected, err)
	}
	return err
}

// RunOneShot 用已保存的会话临时连接 Telegram 执行一次操作（用于无 NATS 的单进程模式复用）。
func (GotdBackend) RunOneShot(ctx context.Context, cfg Config, storage session.Storage, fn func(context.Context, LiveClient) error) error {
	client := gotd.NewClient(cfg.APIID, cfg.APIHash, gotdOptions(cfg, storage, nil, true))
	err := client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("check telegram auth status: %w", err)
		}
		if !status.Authorized {
			return ErrNotConnected
		}
		self, _ := client.Self(ctx)
		var sid int64
		var selfPremium bool
		if self != nil {
			sid = self.ID
			selfPremium = self.Premium
		}
		return fn(ctx, &gotdLiveClient{client: client, api: client.API(), selfID: sid, selfPremium: selfPremium, avatarMaxBytes: cfg.effectiveAvatarMaxBytes(), autoFetchAudioMaxBytes: cfg.effectiveAutoFetchAudioMaxBytes()})
	})
	if IsAuthRevokedError(err) {
		return fmt.Errorf("%w: %w", ErrNotConnected, err)
	}
	return err
}

// gotdLoginDriver 在单个长生命周期 MTProto 连接中驱动扫码或手机号登录（含 2FA），保证 DC 迁移与会话一致性。
type gotdLoginDriver struct {
	cancel     context.CancelFunc
	storage    *MemSessionStorage
	readyCh    chan error
	codeCh     chan codeSubmission
	passwordCh chan passwordSubmission

	mu    sync.RWMutex
	state LoginState
}

type codeSubmission struct {
	code string
	resp chan submitResult
}

type passwordSubmission struct {
	password string
	resp     chan submitResult
}

type submitResult struct {
	state LoginState
	err   error
}

func newGotdLoginDriver(cfg Config, mode LoginMode, phone string) *gotdLoginDriver {
	runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	d := &gotdLoginDriver{
		cancel:     cancel,
		storage:    &MemSessionStorage{},
		readyCh:    make(chan error, 1),
		codeCh:     make(chan codeSubmission, 1),
		passwordCh: make(chan passwordSubmission, 1),
	}
	go d.run(runCtx, cfg, mode, phone)
	return d
}

func (d *gotdLoginDriver) waitInitial(ctx context.Context) error {
	select {
	case err := <-d.readyCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *gotdLoginDriver) signalReady(err error) {
	select {
	case d.readyCh <- err:
	default:
	}
}

func (d *gotdLoginDriver) setState(fn func(*LoginState)) LoginState {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn(&d.state)
	return d.state
}

func (d *gotdLoginDriver) State() LoginState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.state
}

func (d *gotdLoginDriver) Close() { d.cancel() }

func (d *gotdLoginDriver) SubmitCode(ctx context.Context, code string) (LoginState, error) {
	resp := make(chan submitResult, 1)
	select {
	case d.codeCh <- codeSubmission{code: strings.TrimSpace(code), resp: resp}:
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
	select {
	case r := <-resp:
		return r.state, r.err
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
}

func (d *gotdLoginDriver) SubmitPassword(ctx context.Context, password string) (LoginState, error) {
	resp := make(chan submitResult, 1)
	select {
	case d.passwordCh <- passwordSubmission{password: password, resp: resp}:
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
	select {
	case r := <-resp:
		return r.state, r.err
	case <-ctx.Done():
		return d.State(), ctx.Err()
	}
}

// qrLoginClient 定义扫码登录所需的 MTProto 客户端能力，由 *gotd.Client 实现。
type qrLoginClient interface {
	// API 返回底层 Telegram RPC 客户端。
	API() *tg.Client
	// MigrateTo 将主连接切换到目标数据中心。
	MigrateTo(ctx context.Context, dcID int) error
}

func (d *gotdLoginDriver) run(ctx context.Context, cfg Config, mode LoginMode, phone string) {
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := gotd.NewClient(cfg.APIID, cfg.APIHash, gotdOptions(cfg, d.storage, dispatcher, false))
	err := client.Run(ctx, func(ctx context.Context) error {
		if mode == LoginModeQR {
			return d.runQR(ctx, client, cfg.APIID, cfg.APIHash, loggedIn, func(ctx context.Context) error {
				return d.finishPassword(ctx, client)
			})
		}
		return d.runPhone(ctx, client, phone)
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("telegram account login ended with error", "mode", mode, "error", err)
		d.setState(func(s *LoginState) {
			if s.Step != StepConnected {
				s.Step = StepFailed
				s.Error = err.Error()
			}
		})
		d.signalReady(err)
	}
}

// runQR 驱动 Telegram 扫码登录流程，生成二维码并在账号位于其他 DC 时通过 client.MigrateTo 完成跨 DC 导入。
func (d *gotdLoginDriver) runQR(
	ctx context.Context,
	client qrLoginClient,
	appID int,
	appHash string,
	loggedIn qrlogin.LoggedIn,
	onPasswordNeeded func(context.Context) error,
) error {
	qrAuth := qrlogin.NewQR(client.API(), appID, appHash, qrlogin.Options{
		Migrate: func(ctx context.Context, dcID int) error {
			slog.Info("telegram qr login migrating dc", "dc_id", dcID)
			if err := client.MigrateTo(ctx, dcID); err != nil {
				slog.Warn("telegram qr login migrate dc failed", "dc_id", dcID, "error", err)
				return err
			}
			return nil
		},
	})
	authorized, err := qrAuth.Auth(ctx, loggedIn, func(_ context.Context, token qrlogin.Token) error {
		dataURL, encErr := encodeQRDataURL(token)
		if encErr != nil {
			return encErr
		}
		exp := token.Expires()
		d.setState(func(s *LoginState) {
			s.Step = StepAwaitingQR
			s.QRDataURL = dataURL
			s.QRExpiresAt = &exp
			s.Error = ""
		})
		d.signalReady(nil)
		return nil
	})
	if err != nil {
		if errors.Is(err, auth.ErrPasswordAuthNeeded) || tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
			return onPasswordNeeded(ctx)
		}
		return err
	}
	d.finishAuthorized(authorized, "")
	return nil
}

func (d *gotdLoginDriver) runPhone(ctx context.Context, client *gotd.Client, phone string) error {
	sent, err := client.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	if err != nil {
		return fmt.Errorf("send telegram login code: %w", err)
	}
	sentCode, ok := sent.(*tg.AuthSentCode)
	if !ok {
		return errors.New("telegram login code already confirmed")
	}
	codeHash := sentCode.PhoneCodeHash
	d.setState(func(s *LoginState) {
		s.Step = StepAwaitingCode
		s.Error = ""
	})
	d.signalReady(nil)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sub := <-d.codeCh:
			authorized, err := client.Auth().SignIn(ctx, phone, sub.code, codeHash)
			if err != nil {
				if errors.Is(err, auth.ErrPasswordAuthNeeded) || tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
					hint := loadPasswordHint(ctx, client.API())
					st := d.setState(func(s *LoginState) {
						s.Step = StepAwaitingPassword
						s.PasswordHint = hint
						s.Error = ""
					})
					sub.resp <- submitResult{state: st}
					return d.waitPasswordLoop(ctx, client, phone)
				}
				st := d.setState(func(s *LoginState) { s.Error = err.Error() })
				sub.resp <- submitResult{state: st, err: fmt.Errorf("%w: %w", ErrLoginFailed, err)}
				continue
			}
			st := d.finishAuthorized(authorized, phone)
			sub.resp <- submitResult{state: st}
			return nil
		}
	}
}

func (d *gotdLoginDriver) finishPassword(ctx context.Context, client *gotd.Client) error {
	hint := loadPasswordHint(ctx, client.API())
	d.setState(func(s *LoginState) {
		s.Step = StepAwaitingPassword
		s.PasswordHint = hint
		s.Error = ""
	})
	return d.waitPasswordLoop(ctx, client, "")
}

func (d *gotdLoginDriver) waitPasswordLoop(ctx context.Context, client *gotd.Client, phone string) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sub := <-d.passwordCh:
			authorized, err := client.Auth().Password(ctx, sub.password)
			if err != nil {
				st := d.setState(func(s *LoginState) { s.Error = err.Error() })
				sub.resp <- submitResult{state: st, err: fmt.Errorf("%w: %w", ErrLoginFailed, err)}
				continue
			}
			st := d.finishAuthorized(authorized, phone)
			sub.resp <- submitResult{state: st}
			return nil
		}
	}
}

func (d *gotdLoginDriver) finishAuthorized(authorized *tg.AuthAuthorization, fallbackPhone string) LoginState {
	prof := TelegramProfile{Phone: fallbackPhone}
	if u, ok := authorized.User.AsNotEmpty(); ok {
		prof.UserID = u.ID
		prof.Username = u.Username
		if u.Phone != "" {
			prof.Phone = u.Phone
		}
		prof.DisplayName = formatUserName(u)
		prof.Premium = u.Premium
	}
	raw := d.storage.Bytes()
	return d.setState(func(s *LoginState) {
		s.Step = StepConnected
		s.Profile = prof
		s.SessionData = raw
		s.QRDataURL = ""
		s.Error = ""
	})
}

func loadPasswordHint(ctx context.Context, api *tg.Client) string {
	pw, err := api.AccountGetPassword(ctx)
	if err != nil {
		return ""
	}
	return pw.Hint
}

func encodeQRDataURL(token qrlogin.Token) (string, error) {
	code, err := qr.Encode(token.URL(), qr.M)
	if err != nil {
		return "", fmt.Errorf("render telegram qr image: %w", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()), nil
}

// memChannelAccessHasher 在内存中缓存 (userID, channelID) -> accessHash，供 gotd updates.Manager 追踪新加入频道。
type memChannelAccessHasher struct {
	mu     sync.RWMutex
	hashes map[channelHashKey]int64
}

type channelHashKey struct {
	userID    int64
	channelID int64
}

func newMemChannelAccessHasher() *memChannelAccessHasher {
	return &memChannelAccessHasher{hashes: make(map[channelHashKey]int64)}
}

// SetChannelAccessHash 记录超级群或频道的 access_hash。
func (h *memChannelAccessHasher) SetChannelAccessHash(_ context.Context, userID, channelID, accessHash int64) error {
	if h == nil || userID == 0 || channelID == 0 || accessHash == 0 {
		return nil
	}
	h.mu.Lock()
	h.hashes[channelHashKey{userID: userID, channelID: channelID}] = accessHash
	h.mu.Unlock()
	return nil
}

// GetChannelAccessHash 读取缓存的超级群或频道 access_hash。
func (h *memChannelAccessHasher) GetChannelAccessHash(_ context.Context, userID, channelID int64) (int64, bool, error) {
	if h == nil || userID == 0 || channelID == 0 {
		return 0, false, nil
	}
	h.mu.RLock()
	val, ok := h.hashes[channelHashKey{userID: userID, channelID: channelID}]
	h.mu.RUnlock()
	return val, ok, nil
}

// gotdLiveClient 实现 LiveClient，直接通过 MTProto tg.Client 读取对话列表、分页拉取历史、下载媒体与发送文字/媒体消息。
type gotdLiveClient struct {
	client                 *gotd.Client
	avatarMaxBytes         int64
	autoFetchAudioMaxBytes int64
	api                    *tg.Client
	selfID                 int64
	selfPremium            bool
	gaps                   *updates.Manager
	accessHasher           updates.ChannelAccessHasher
	stateStore             UpdateStateStore
	customEmojiMu          sync.RWMutex
	customEmojiAlt         map[int64]string
}

// SelfPremium 返回当前登录的 Telegram 个人号是否为 Premium 会员账号。
func (c *gotdLiveClient) effectiveAvatarMaxBytes() int64 {
	if c != nil && c.avatarMaxBytes > 0 {
		return c.avatarMaxBytes
	}
	return DefaultAvatarMaxBytes
}

func (c *gotdLiveClient) SelfPremium() bool {
	return c != nil && c.selfPremium
}

func randomJitterDuration(minWait, maxWait time.Duration) time.Duration {
	if maxWait <= minWait {
		return max(minWait, 0)
	}
	return minWait + time.Duration(mathrand.Int64N(int64(maxWait-minWait)+1))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ListDialogsPage 执行单次原子化的 MTProto MessagesGetDialogs 分页请求，返回规范化对话条目与下一页游标。
func (c *gotdLiveClient) ListDialogsPage(ctx context.Context, req DialogsPageRequest) (DialogsPage, error) {
	const maxDialogsPageSize = 100
	limit := req.Limit
	if limit <= 0 || limit > maxDialogsPageSize {
		limit = maxDialogsPageSize
	}
	var offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
	if req.OffsetPeer.PeerType != "" {
		ip, err := req.OffsetPeer.ToInputPeer()
		if err != nil {
			return DialogsPage{}, err
		}
		offsetPeer = ip
	}
	tgReq := &tg.MessagesGetDialogsRequest{
		OffsetDate: req.OffsetDate,
		OffsetID:   req.OffsetID,
		OffsetPeer: offsetPeer,
		Limit:      limit,
	}
	tgReq.SetFolderID(req.FolderID)

	res, err := c.api.MessagesGetDialogs(ctx, tgReq)
	if err != nil {
		if req.FolderID == 1 && tgerr.Is(err, "FOLDER_ID_INVALID") {
			return DialogsPage{}, nil
		}
		return DialogsPage{}, WrapTGError(err, "telegram get dialogs")
	}

	var (
		dialogs  []tg.DialogClass
		messages []tg.MessageClass
		users    []tg.UserClass
		chats    []tg.ChatClass
		isSlice  bool
	)
	switch d := res.(type) {
	case *tg.MessagesDialogs:
		dialogs, messages, users, chats = d.Dialogs, d.Messages, d.Users, d.Chats
	case *tg.MessagesDialogsSlice:
		dialogs, messages, users, chats = d.Dialogs, d.Messages, d.Users, d.Chats
		isSlice = true
	default:
		return DialogsPage{}, nil
	}
	if len(dialogs) == 0 {
		return DialogsPage{}, nil
	}

	msgDates := map[string]int{}
	msgByPeerAndID := map[string]tg.MessageClass{}
	for _, mc := range messages {
		switch m := mc.(type) {
		case *tg.Message:
			if k, _, _, ok := PeerKeyFromTG(m.PeerID); ok {
				key := FormatExternalMessageID(k, m.ID)
				msgDates[key] = m.Date
				msgByPeerAndID[key] = m
			}
		case *tg.MessageService:
			if k, _, _, ok := PeerKeyFromTG(m.PeerID); ok {
				msgDates[FormatExternalMessageID(k, m.ID)] = m.Date
			}
		}
	}
	entities := tg.Entities{
		Users:    map[int64]*tg.User{},
		Chats:    map[int64]*tg.Chat{},
		Channels: map[int64]*tg.Channel{},
	}
	for _, uc := range users {
		if u, ok := uc.(*tg.User); ok {
			entities.Users[u.ID] = u
		}
	}
	for _, cc := range chats {
		switch ch := cc.(type) {
		case *tg.Chat:
			entities.Chats[ch.ID] = ch
		case *tg.Channel:
			entities.Channels[ch.ID] = ch
			if c.stateStore != nil && ch.ID > 0 {
				if err := c.stateStore.RecordChannelMeta(ctx, ch.ID, ch.AccessHash, ch.Megagroup); err != nil {
					slog.WarnContext(ctx, "record telegram channel meta failed", "channel_id", ch.ID, "error", err)
				}
			}
		}
	}

	now := time.Now().UTC()
	seen := make(map[string]bool, len(dialogs))
	entries := make([]DialogEntry, 0, len(dialogs))
	var lastPeer Peer
	var lastMsgID, lastDate int

	for _, dc := range dialogs {
		dlg, ok := dc.(*tg.Dialog)
		if !ok {
			continue
		}
		lastMsgID = dlg.TopMessage
		if k, _, _, ok := PeerKeyFromTG(dlg.Peer); ok {
			if dt, has := msgDates[FormatExternalMessageID(k, dlg.TopMessage)]; has {
				lastDate = dt
			}
		}

		var peer Peer
		var include bool
		switch p := dlg.Peer.(type) {
		case *tg.PeerUser:
			u, ok := entities.Users[p.UserID]
			if !ok {
				continue
			}
			lastPeer = Peer{
				ExternalChatID: FormatPeerKey("user", u.ID),
				PeerType:       "user",
				PeerID:         u.ID,
				AccessHash:     AccessHash(u.AccessHash),
			}
			if u.Self || u.ID == c.selfID || u.Bot || u.Deleted || u.ID == TelegramServiceUserID {
				continue
			}
			pid, pdc, pknown := extractUserPhoto(u)
			peer = Peer{
				ExternalChatID: FormatPeerKey("user", u.ID),
				PeerType:       "user",
				PeerID:         u.ID,
				AccessHash:     AccessHash(u.AccessHash),
				Title:          formatUserName(u),
				Username:       u.Username,
				IsGroup:        false,
				PhotoID:        pid,
				PhotoDC:        pdc,
				PhotoKnown:     pknown,
			}
			include = true
		case *tg.PeerChat:
			ch, ok := entities.Chats[p.ChatID]
			if !ok {
				continue
			}
			lastPeer = Peer{
				ExternalChatID: FormatPeerKey("chat", ch.ID),
				PeerType:       "chat",
				PeerID:         ch.ID,
				IsGroup:        true,
			}
			if ch.Deactivated || ch.Left {
				continue
			}
			pid, pdc, pknown := extractChatPhoto(ch.Photo, false)
			peer = Peer{
				ExternalChatID:   FormatPeerKey("chat", ch.ID),
				PeerType:         "chat",
				PeerID:           ch.ID,
				Title:            ch.Title,
				IsGroup:          true,
				ParticipantCount: ch.ParticipantsCount,
				PhotoID:          pid,
				PhotoDC:          pdc,
				PhotoKnown:       pknown,
			}
			include = true
		case *tg.PeerChannel:
			ch, ok := entities.Channels[p.ChannelID]
			if !ok {
				continue
			}
			lastPeer = Peer{
				ExternalChatID: FormatPeerKey("channel", ch.ID),
				PeerType:       "channel",
				PeerID:         ch.ID,
				AccessHash:     AccessHash(ch.AccessHash),
				IsGroup:        true,
			}
			if c.accessHasher != nil && ch.AccessHash != 0 && c.selfID > 0 {
				if err := c.accessHasher.SetChannelAccessHash(ctx, c.selfID, ch.ID, ch.AccessHash); err != nil {
					slog.WarnContext(ctx, "persist channel access_hash failed", "channel_id", ch.ID, "error", err)
				}
			}
			if ch.Left || (!ch.Megagroup && !ch.Broadcast) {
				continue
			}
			isBroadcast := ch.Broadcast && !ch.Megagroup
			if c.gaps != nil && dlg.Pts > 0 && ch.AccessHash != 0 {
				_ = c.gaps.TrackChannel(ctx, ch.ID, ch.AccessHash, dlg.Pts)
			}
			count, _ := ch.GetParticipantsCount()
			pid, pdc, pknown := extractChatPhoto(ch.Photo, ch.Min)
			peer = Peer{
				ExternalChatID:   FormatPeerKey("channel", ch.ID),
				PeerType:         "channel",
				PeerID:           ch.ID,
				AccessHash:       AccessHash(ch.AccessHash),
				Title:            ch.Title,
				Username:         ch.Username,
				IsGroup:          true,
				IsBroadcast:      isBroadcast,
				CanPost:          channelCanPost(ch),
				ParticipantCount: count,
				PhotoID:          pid,
				PhotoDC:          pdc,
				PhotoKnown:       pknown,
			}
			include = true
		}
		if !include || seen[peer.ExternalChatID] {
			continue
		}
		seen[peer.ExternalChatID] = true
		entry := DialogEntry{
			Peer:                 peer,
			FolderID:             req.FolderID,
			Pinned:               dlg.Pinned,
			TopMessageID:         dlg.TopMessage,
			NotifyMute:           parseMuteState(dlg.NotifySettings, now),
			ReadInboxMaxID:       dlg.ReadInboxMaxID,
			UnreadReactionsCount: dlg.UnreadReactionsCount,
		}
		if dt, ok := msgDates[FormatExternalMessageID(peer.ExternalChatID, dlg.TopMessage)]; ok && dt > 0 {
			t := time.Unix(int64(dt), 0).UTC()
			entry.LastMessageAt = &t
		}
		if mc, ok := msgByPeerAndID[FormatExternalMessageID(peer.ExternalChatID, dlg.TopMessage)]; ok {
			if parsed, ok := parseTGMessage(mc, entities, c.selfID, false, nil); ok {
				parsed.ExternalChatID = peer.ExternalChatID
				parsed.Peer = peer
				if len(parsed.Reactions) > 0 {
					parsed.Reactions = c.enrichReactionDisplays(ctx, parsed.Reactions)
				}
				entry.LastMessage = &parsed
			}
		}
		entries = append(entries, entry)
	}

	hasMore := isSlice && len(dialogs) >= limit && lastPeer.PeerType != "" && (lastDate != req.OffsetDate || lastMsgID != req.OffsetID)
	return DialogsPage{
		Entries:        entries,
		HasMore:        hasMore,
		NextOffsetDate: lastDate,
		NextOffsetID:   lastMsgID,
		NextOffsetPeer: lastPeer,
	}, nil
}

func unpackMessagesResponse(res tg.MessagesMessagesClass) ([]tg.MessageClass, []tg.UserClass, []tg.ChatClass) {
	switch m := res.(type) {
	case *tg.MessagesMessages:
		return m.Messages, m.Users, m.Chats
	case *tg.MessagesMessagesSlice:
		return m.Messages, m.Users, m.Chats
	case *tg.MessagesChannelMessages:
		return m.Messages, m.Users, m.Chats
	default:
		return nil, nil, nil
	}
}

func (c *gotdLiveClient) buildHistoryEntities(ctx context.Context, users []tg.UserClass, chats []tg.ChatClass) tg.Entities {
	entities := tg.Entities{
		Users:    map[int64]*tg.User{},
		Chats:    map[int64]*tg.Chat{},
		Channels: map[int64]*tg.Channel{},
	}
	for _, uc := range users {
		if u, ok := uc.(*tg.User); ok {
			entities.Users[u.ID] = u
		}
	}
	for _, cc := range chats {
		switch ch := cc.(type) {
		case *tg.Chat:
			entities.Chats[ch.ID] = ch
		case *tg.Channel:
			entities.Channels[ch.ID] = ch
			if c.stateStore != nil && ch.ID > 0 {
				if err := c.stateStore.RecordChannelMeta(ctx, ch.ID, ch.AccessHash, ch.Megagroup); err != nil {
					slog.WarnContext(ctx, "record telegram channel meta failed", "channel_id", ch.ID, "error", err)
				}
			}
		}
	}
	return entities
}

// FetchHistory 拉取指定对端早于 offsetID 的最多 limit 条历史消息（offsetID 为 0 时拉取最新一页），按时间从旧到新返回，并按原始返回判定耗尽状态。
func (c *gotdLiveClient) FetchHistory(ctx context.Context, peer Peer, offsetID int, limit int) (HistoryPage, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return HistoryPage{}, err
	}
	res, err := c.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:     inputPeer,
		OffsetID: offsetID,
		Limit:    limit,
	})
	if err != nil {
		return HistoryPage{}, WrapTGError(err, "telegram get history")
	}
	msgs, users, chats := unpackMessagesResponse(res)
	entities := c.buildHistoryEntities(ctx, users, chats)

	rawCount := len(msgs)
	oldestID := 0
	newestID := 0
	for _, mc := range msgs {
		id := mc.GetID()
		if id <= 0 {
			continue
		}
		if oldestID == 0 || id < oldestID {
			oldestID = id
		}
		if id > newestID {
			newestID = id
		}
	}
	exhausted := rawCount == 0 || rawCount < limit || oldestID <= 1 || (offsetID > 0 && oldestID >= offsetID)

	// MTProto 历史消息按时间倒序返回，反转为时间升序返回
	out := make([]IncomingMessage, 0, rawCount)
	for i := rawCount - 1; i >= 0; i-- {
		parsed, ok := parseTGMessage(msgs[i], entities, c.selfID, false, nil)
		if !ok {
			continue
		}
		parsed.ExternalChatID = peer.ExternalChatID
		parsed.Peer = peer
		if len(parsed.Reactions) > 0 {
			parsed.Reactions = c.enrichReactionDisplays(ctx, parsed.Reactions)
		}
		out = append(out, parsed)
	}
	return HistoryPage{
		Messages:    out,
		RawCount:    rawCount,
		OldestMsgID: oldestID,
		NewestMsgID: newestID,
		Exhausted:   exhausted,
	}, nil
}

// FetchNewerHistory 正向拉取指定对端严格晚于 afterID 的最多 limit 条消息，按时间从旧到新返回以补齐断线空洞。
func (c *gotdLiveClient) FetchNewerHistory(ctx context.Context, peer Peer, afterID int, limit int) (HistoryPage, error) {
	if afterID <= 0 {
		return c.FetchHistory(ctx, peer, 0, limit)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit < 2 {
		limit = 2
	}
	if limit > 100 {
		limit = 100
	}
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return HistoryPage{}, err
	}
	res, err := c.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:      inputPeer,
		OffsetID:  afterID,
		AddOffset: -limit,
		Limit:     limit,
	})
	if err != nil {
		return HistoryPage{}, WrapTGError(err, "telegram get newer history")
	}
	msgs, users, chats := unpackMessagesResponse(res)
	entities := c.buildHistoryEntities(ctx, users, chats)

	rawNewer := 0
	oldestID := 0
	newestID := 0
	for _, mc := range msgs {
		id := mc.GetID()
		if id <= afterID {
			continue
		}
		rawNewer++
		if oldestID == 0 || id < oldestID {
			oldestID = id
		}
		if id > newestID {
			newestID = id
		}
	}
	exhausted := len(msgs) == 0 || rawNewer == 0 || newestID <= afterID || rawNewer < limit-1

	out := make([]IncomingMessage, 0, rawNewer)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].GetID() <= afterID {
			continue
		}
		parsed, ok := parseTGMessage(msgs[i], entities, c.selfID, false, nil)
		if !ok {
			continue
		}
		parsed.ExternalChatID = peer.ExternalChatID
		parsed.Peer = peer
		if len(parsed.Reactions) > 0 {
			parsed.Reactions = c.enrichReactionDisplays(ctx, parsed.Reactions)
		}
		out = append(out, parsed)
	}
	return HistoryPage{
		Messages:    out,
		RawCount:    len(msgs),
		OldestMsgID: oldestID,
		NewestMsgID: newestID,
		RawNewer:    rawNewer,
		Exhausted:   exhausted,
	}, nil
}

// ListGroupBotCommands 读取普通群或超级群的完整群信息，并提取群内所有机器人的可用斜杠命令列表。
func (c *gotdLiveClient) ListGroupBotCommands(ctx context.Context, peer Peer) ([]BotCommand, error) {
	var full *tg.MessagesChatFull
	var err error
	switch peer.PeerType {
	case "chat":
		full, err = c.api.MessagesGetFullChat(ctx, peer.PeerID)
		if err != nil {
			return nil, WrapTGError(err, "telegram get full chat")
		}
	case "channel":
		inputCh, chErr := peer.ToInputChannel()
		if chErr != nil {
			return nil, chErr
		}
		full, err = c.api.ChannelsGetFullChannel(ctx, inputCh)
		if err != nil {
			return nil, WrapTGError(err, "telegram get full channel")
		}
	default:
		return nil, nil
	}
	return parseGroupBotCommands(full), nil
}

// parseGroupBotCommands 从 MTProto MessagesChatFull 中解析群内机器人的命令目录与所属机器人资料。
func parseGroupBotCommands(full *tg.MessagesChatFull) []BotCommand {
	if full == nil || full.FullChat == nil {
		return nil
	}
	var botInfos []tg.BotInfo
	switch fc := full.FullChat.(type) {
	case *tg.ChatFull:
		botInfos = fc.BotInfo
	case *tg.ChannelFull:
		botInfos = fc.BotInfo
	default:
		return nil
	}
	if len(botInfos) == 0 {
		return nil
	}
	usersByID := make(map[int64]*tg.User, len(full.Users))
	for _, uc := range full.Users {
		if u, ok := uc.(*tg.User); ok && u != nil {
			usersByID[u.ID] = u
		}
	}
	var out []BotCommand
	for _, bi := range botInfos {
		if len(bi.Commands) == 0 {
			continue
		}
		botID := FormatPeerKey("user", bi.UserID)
		botName := "Bot"
		var botUsername string
		if u, ok := usersByID[bi.UserID]; ok {
			botName = formatUserName(u)
			botUsername = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
		}
		for _, bc := range bi.Commands {
			cmd := strings.TrimPrefix(strings.TrimSpace(bc.Command), "/")
			if cmd == "" {
				continue
			}
			out = append(out, BotCommand{
				Command:     cmd,
				Description: strings.TrimSpace(bc.Description),
				BotID:       botID,
				BotName:     botName,
				BotUsername: botUsername,
			})
		}
	}
	return out
}

// mediaRef 是保存在 IncomingAttachment.SourceRef 中的 MTProto 文件下载定位信息。
type mediaRef struct {
	Kind           string `json:"k"`
	ID             int64  `json:"id"`
	AccessHash     int64  `json:"ah"`
	FileRef        []byte `json:"fr,omitempty"`
	ThumbSize      string `json:"ts,omitempty"`
	Filename       string `json:"fn,omitempty"`
	ContentType    string `json:"ct,omitempty"`
	Size           int64  `json:"sz,omitempty"`
	PeerType       string `json:"pt,omitempty"`   // 来源对端类型：user、chat 或 channel
	PeerID         int64  `json:"pid,omitempty"`  // 来源对端数字 ID
	PeerAccessHash int64  `json:"pah,omitempty"`  // 来源对端访问哈希（user、channel 使用）
	MessageID      int    `json:"mid,omitempty"`  // 来源消息数字 ID
	MessageIDs     []int  `json:"mids,omitempty"` // 存量历史附件反查时的候选消息 ID 列表
}

// refreshMessageIDs 按序去重汇总可用于反查刷新 file_reference 的候选消息 ID。
func (r mediaRef) refreshMessageIDs() []int {
	seen := make(map[int]struct{}, 1+len(r.MessageIDs))
	out := make([]int, 0, 1+len(r.MessageIDs))
	if r.MessageID > 0 {
		seen[r.MessageID] = struct{}{}
		out = append(out, r.MessageID)
	}
	for _, id := range r.MessageIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// canRefresh 报告当前引用是否包含反查原消息所需的对端与消息编号。
func (r mediaRef) canRefresh() bool {
	if len(r.refreshMessageIDs()) == 0 {
		return false
	}
	switch r.PeerType {
	case "user", "chat":
		return true
	case "channel":
		return r.PeerID != 0
	default:
		return false
	}
}

func encodeMediaRef(r mediaRef) string {
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeMediaRef(raw string) (mediaRef, error) {
	var r mediaRef
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return r, ErrMediaUnavailable
	}
	if err := json.Unmarshal(b, &r); err != nil || r.ID == 0 {
		return r, ErrMediaUnavailable
	}
	return r, nil
}

// limitedWriter 限制单次媒体流写入的字节上限，超过 maxBytes 时立刻终止下载并返回 ErrMediaTooLarge。
type limitedWriter struct {
	w        io.Writer
	written  int64
	maxBytes int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.maxBytes > 0 && l.written+int64(len(p)) > l.maxBytes {
		return 0, ErrMediaTooLarge
	}
	n, err := l.w.Write(p)
	l.written += int64(n)
	return n, err
}

const (
	// parallelDownloadMinSize 是启用 MTProto 多线程并发分块下载的文件体积阈值（2 MiB）。
	parallelDownloadMinSize = 2 << 20
	// parallelDownloadThreads 是单文件 MTProto 并发下载协程数，在加速传输与避免触发 FLOOD_WAIT 之间取得平衡。
	parallelDownloadThreads = 4
	// maxParallelReorderBytes 是乱序重组窗口允许缓存的最大字节数，防止极端网络抖动撑大内存。
	maxParallelReorderBytes = 32 << 20
)

// orderedPipeWriter 实现 io.WriterAt，将 gotd 并行下载乱序到达的块按偏移量重组并顺序写入底层 io.Writer。
// gotd 的 parallel 写入循环在单协程内串行调用 WriteAt，因此本实现在 WriteAt 中缓存在途乱序块并立即刷出已连续的块。
type orderedPipeWriter struct {
	w          io.Writer
	nextOffset int64
	maxBytes   int64
	pending    map[int64][]byte
	buffered   int64
}

// WriteAt 将偏移 off 处的分块 p 按序刷出到底层写入器，乱序块暂存于 pending 直到前驱块到达。
func (o *orderedPipeWriter) WriteAt(p []byte, off int64) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if off < o.nextOffset {
		return 0, fmt.Errorf("tgaccount: overlapping download offset %d < %d", off, o.nextOffset)
	}
	if o.maxBytes > 0 && off+int64(n) > o.maxBytes {
		return 0, ErrMediaTooLarge
	}
	if off == o.nextOffset {
		if _, err := o.w.Write(p); err != nil {
			return 0, err
		}
		o.nextOffset += int64(n)
		for {
			chunk, ok := o.pending[o.nextOffset]
			if !ok {
				break
			}
			delete(o.pending, o.nextOffset)
			o.buffered -= int64(len(chunk))
			if _, err := o.w.Write(chunk); err != nil {
				return 0, err
			}
			o.nextOffset += int64(len(chunk))
		}
		return n, nil
	}
	if o.buffered+int64(n) > maxParallelReorderBytes {
		return 0, errors.New("tgaccount: parallel download reorder buffer exceeded")
	}
	if o.pending == nil {
		o.pending = make(map[int64][]byte, parallelDownloadThreads*2)
	}
	cp := make([]byte, n)
	copy(cp, p)
	o.pending[off] = cp
	o.buffered += int64(n)
	return n, nil
}

// CheckComplete 核对所有乱序块都已按序刷出，没有残留空洞。
func (o *orderedPipeWriter) CheckComplete() error {
	if len(o.pending) > 0 {
		return errors.New("tgaccount: incomplete parallel download with gap")
	}
	return nil
}

// refreshMediaLocation 在遇到 FILE_REFERENCE_* 过期错误时通过原消息重新拉取最新 FileReference 并回调最新编码引用。
func refreshMediaLocation(ctx context.Context, api *tg.Client, mr mediaRef, loc tg.InputFileLocationClass, onRefreshed func(string)) (tg.InputFileLocationClass, error) {
	msgIDs := mr.refreshMessageIDs()
	if len(msgIDs) == 0 {
		return nil, fileref.ErrNotFound
	}
	ids := make([]tg.InputMessageClass, 0, len(msgIDs))
	idSet := make(map[int]bool, len(msgIDs))
	for _, id := range msgIDs {
		ids = append(ids, &tg.InputMessageID{ID: id})
		idSet[id] = true
	}

	var (
		res tg.MessagesMessagesClass
		err error
	)
	if mr.PeerType == "channel" {
		if mr.PeerID == 0 {
			return nil, fileref.ErrNotFound
		}
		res, err = api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: mr.PeerID, AccessHash: mr.PeerAccessHash},
			ID:      ids,
		})
	} else {
		res, err = api.MessagesGetMessages(ctx, ids)
	}
	if err != nil {
		return nil, fmt.Errorf("get telegram message for file_reference refresh: %w", err)
	}
	modified, ok := res.AsModified()
	if !ok {
		return nil, fmt.Errorf("unexpected messages response %T", res)
	}

	for _, mc := range modified.GetMessages() {
		msg, ok := mc.(*tg.Message)
		if !ok || !idSet[msg.ID] {
			continue
		}
		if msg.PeerID != nil && mr.PeerType != "" && mr.PeerID != 0 {
			if _, pt, pid, ok := PeerKeyFromTG(msg.PeerID); !ok || pt != mr.PeerType || pid != mr.PeerID {
				continue
			}
		}
		media, hasMedia := msg.GetMedia()
		if !hasMedia {
			continue
		}
		updatedLoc, fErr := fileref.FromMedia(loc, media)
		if fErr != nil {
			if errors.Is(fErr, fileref.ErrNotFound) {
				continue
			}
			return nil, fErr
		}
		slog.InfoContext(ctx, "refreshed telegram media file_reference",
			"kind", mr.Kind, "media_id", mr.ID, "peer_type", mr.PeerType, "peer_id", mr.PeerID, "msg_id", msg.ID)
		updatedRef := mr
		switch u := updatedLoc.(type) {
		case *tg.InputDocumentFileLocation:
			updatedRef.AccessHash = u.AccessHash
			updatedRef.FileRef = bytes.Clone(u.FileReference)
		case *tg.InputPhotoFileLocation:
			updatedRef.AccessHash = u.AccessHash
			updatedRef.FileRef = bytes.Clone(u.FileReference)
		}
		updatedRef.MessageID = msg.ID
		updatedRef.MessageIDs = nil
		if encoded := encodeMediaRef(updatedRef); encoded != "" && onRefreshed != nil {
			onRefreshed(encoded)
		}
		return updatedLoc, nil
	}
	return nil, fileref.ErrNotFound
}

// DownloadMedia 根据编码的 MTProto mediaRef 流式下载图片或文档附件正文。
// 超过 2 MiB 的大文件自动启用多线程分块并发下载并通过有序窗口流式喂给下游，小文件保持单流零开销；
// 当 file_reference 过期且具备来源消息定位时，自动拉取原消息刷新凭据并续传。
func (c *gotdLiveClient) DownloadMedia(ctx context.Context, ref string, maxBytes int64) (*FetchedMedia, error) {
	mr, err := decodeMediaRef(ref)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && mr.Size > maxBytes {
		return nil, ErrMediaTooLarge
	}
	var loc tg.InputFileLocationClass
	switch mr.Kind {
	case "photo":
		loc = &tg.InputPhotoFileLocation{
			ID:            mr.ID,
			AccessHash:    mr.AccessHash,
			FileReference: mr.FileRef,
			ThumbSize:     mr.ThumbSize,
		}
	case "doc":
		loc = &tg.InputDocumentFileLocation{
			ID:            mr.ID,
			AccessHash:    mr.AccessHash,
			FileReference: mr.FileRef,
			ThumbSize:     mr.ThumbSize,
		}
	default:
		return nil, ErrMediaUnavailable
	}

	canRefresh := mr.canRefresh()
	var refreshedRef atomic.Value
	pr, pw := io.Pipe()
	go func() {
		b := downloader.NewDownloader().Download(c.api, loc)
		if mr.Size > 0 {
			b = b.WithSize(mr.Size)
		}
		if canRefresh {
			b = b.WithRefresh(func(rctx context.Context) (tg.InputFileLocationClass, error) {
				return refreshMediaLocation(rctx, c.api, mr, loc, func(encoded string) {
					refreshedRef.Store(encoded)
				})
			})
		}
		var dlErr error
		if mr.Size >= parallelDownloadMinSize {
			ow := &orderedPipeWriter{w: pw, maxBytes: maxBytes}
			_, dlErr = b.WithThreads(parallelDownloadThreads).Parallel(ctx, ow)
			if dlErr == nil {
				dlErr = ow.CheckComplete()
			}
		} else {
			lw := &limitedWriter{w: pw, maxBytes: maxBytes}
			_, dlErr = b.Stream(ctx, lw)
		}
		if dlErr != nil {
			switch {
			case errors.Is(dlErr, downloader.ErrFileNotFound):
				dlErr = fmt.Errorf("%w: %w", ErrMediaUnavailable, dlErr)
			case tgerr.Is(dlErr, "FILE_ID_INVALID", "LOCATION_INVALID", "MESSAGE_ID_INVALID", "MSG_ID_INVALID", "CHANNEL_PRIVATE", "USER_BANNED_IN_CHANNEL"):
				dlErr = fmt.Errorf("%w: %w", ErrMediaUnavailable, dlErr)
			case !canRefresh && downloader.IsFileReferenceError(dlErr):
				slog.WarnContext(ctx, "telegram media file_reference expired without message locator",
					"kind", mr.Kind, "media_id", mr.ID)
				dlErr = fmt.Errorf("%w: %w", ErrMediaUnavailable, dlErr)
			case tgerr.Is(dlErr, "CHANNEL_INVALID", "PEER_ID_INVALID"):
				// 保留原始 tgerr 供上层 Manager 识别并刷新 PeerAccessHash 后重试。
			default:
				if !errors.Is(dlErr, ErrMediaTooLarge) &&
					!errors.Is(dlErr, ErrMediaUnavailable) &&
					!errors.Is(dlErr, context.Canceled) &&
					!errors.Is(dlErr, context.DeadlineExceeded) {
					dlErr = WrapTGError(dlErr, "telegram download media")
				}
			}
			_ = pw.CloseWithError(dlErr)
			return
		}
		_ = pw.Close()
	}()

	size := mr.Size
	if size <= 0 {
		size = -1
	}
	return &FetchedMedia{
		Body:        pr,
		Filename:    mr.Filename,
		ContentType: mr.ContentType,
		Size:        size,
		RefreshedRef: func() string {
			v, _ := refreshedRef.Load().(string)
			return v
		},
	}, nil
}

// DownloadPeerPhoto 按对端与远端照片标识下载 Telegram 个人或群组头像字节；若确认无头像则 Empty 为真。
func (c *gotdLiveClient) DownloadPeerPhoto(ctx context.Context, peer Peer, groupPeer Peer, hintMsgID int, photoID int64, dcID int, big bool) (*DownloadedPhoto, error) {
	inputPeer, err := c.inputPeerForDownload(peer, groupPeer, hintMsgID)
	if err != nil {
		return nil, err
	}
	if photoID <= 0 {
		resolvedID, resolvedDC, known, rerr := c.resolveLatestPeerPhoto(ctx, peer, groupPeer, hintMsgID)
		if rerr != nil {
			return nil, WrapTGError(rerr, "telegram resolve peer photo")
		}
		if !known {
			return nil, ErrMediaUnavailable
		}
		if resolvedID <= 0 {
			return &DownloadedPhoto{Empty: true}, nil
		}
		photoID = resolvedID
		if resolvedDC > 0 {
			dcID = resolvedDC
		}
	}

	downloadLoc := func(pid int64, targetDC int) (tg.StorageFileTypeClass, []byte, error) {
		loc := &tg.InputPeerPhotoFileLocation{Peer: inputPeer, PhotoID: pid, Big: big}
		runOnce := func(dc int) (tg.StorageFileTypeClass, []byte, error) {
			var buf bytes.Buffer
			lw := &limitedWriter{w: &buf, maxBytes: c.effectiveAvatarMaxBytes()}
			if c.client != nil && dc > 0 {
				inv, dcErr := c.client.FileDC(ctx, dc)
				if dcErr != nil {
					return nil, nil, dcErr
				}
				ft, derr := c.client.DownloadVia(inv, loc).Stream(ctx, lw)
				return ft, buf.Bytes(), derr
			}
			if c.client != nil {
				ft, derr := c.client.Download(loc).Stream(ctx, lw)
				return ft, buf.Bytes(), derr
			}
			ft, derr := downloader.NewDownloader().Download(c.api, loc).Stream(ctx, lw)
			return ft, buf.Bytes(), derr
		}
		ft, data, derr := runOnce(targetDC)
		if derr != nil {
			if rpcErr, ok := tgerr.As(derr); ok && rpcErr.Type == "FILE_MIGRATE" && rpcErr.Argument > 0 && rpcErr.Argument != targetDC {
				ft, data, derr = runOnce(rpcErr.Argument)
				if derr == nil {
					dcID = rpcErr.Argument
				}
			}
		}
		return ft, data, derr
	}

	ft, data, err := downloadLoc(photoID, dcID)
	if err != nil && tgerr.Is(err, "LOCATION_INVALID", "FILE_ID_INVALID", "PHOTO_INVALID", "FILE_REFERENCE_EXPIRED", "FILE_PART_0_MISSING") {
		latestID, latestDC, known, rerr := c.resolveLatestPeerPhoto(ctx, peer, groupPeer, hintMsgID)
		if rerr == nil && known {
			if latestID <= 0 {
				return &DownloadedPhoto{Empty: true}, nil
			}
			if latestID != photoID {
				photoID = latestID
				if latestDC > 0 {
					dcID = latestDC
				}
				ft, data, err = downloadLoc(photoID, dcID)
			}
		}
	}
	if err != nil {
		if tgerr.Is(err, "LOCATION_INVALID", "FILE_ID_INVALID", "PHOTO_INVALID", "FILE_REFERENCE_EXPIRED", "FILE_PART_0_MISSING") {
			return nil, fmt.Errorf("%w: %w", ErrMediaUnavailable, err)
		}
		return nil, WrapTGError(err, "telegram download peer photo")
	}
	if len(data) == 0 {
		return nil, ErrMediaUnavailable
	}

	contentType := "image/jpeg"
	switch ft.(type) {
	case *tg.StorageFilePng:
		contentType = "image/png"
	case *tg.StorageFileWebp:
		contentType = "image/webp"
	}
	return &DownloadedPhoto{
		Data:        data,
		ContentType: contentType,
		PhotoID:     photoID,
		DCID:        dcID,
	}, nil
}

func (c *gotdLiveClient) inputPeerForDownload(peer Peer, groupPeer Peer, hintMsgID int) (tg.InputPeerClass, error) {
	if peer.PeerType == "user" && c.selfID > 0 && peer.PeerID == c.selfID {
		return &tg.InputPeerSelf{}, nil
	}
	if p, err := peer.ToInputPeer(); err == nil {
		return p, nil
	} else if peer.PeerType == "user" && peer.AccessHash == 0 && hintMsgID > 0 && groupPeer.PeerType != "" && groupPeer.PeerID > 0 {
		if gp, gerr := groupPeer.ToInputPeer(); gerr == nil {
			return &tg.InputPeerUserFromMessage{
				Peer:   gp,
				MsgID:  hintMsgID,
				UserID: peer.PeerID,
			}, nil
		}
		return nil, err
	} else {
		return nil, err
	}
}

func (c *gotdLiveClient) resolveLatestPeerPhoto(ctx context.Context, peer Peer, groupPeer Peer, hintMsgID int) (photoID int64, dcID int, known bool, err error) {
	parseID := func(s string) int64 {
		if s == "" {
			return 0
		}
		v, _ := strconv.ParseInt(s, 10, 64)
		return v
	}
	switch peer.PeerType {
	case "user":
		var iu tg.InputUserClass
		switch {
		case c.selfID > 0 && peer.PeerID == c.selfID:
			iu = &tg.InputUserSelf{}
		case peer.AccessHash != 0:
			iu = &tg.InputUser{UserID: peer.PeerID, AccessHash: int64(peer.AccessHash)}
		case hintMsgID > 0 && groupPeer.PeerType != "" && groupPeer.PeerID > 0:
			gp, gerr := groupPeer.ToInputPeer()
			if gerr != nil {
				return 0, 0, false, gerr
			}
			iu = &tg.InputUserFromMessage{Peer: gp, MsgID: hintMsgID, UserID: peer.PeerID}
		default:
			return 0, 0, false, ErrMediaUnavailable
		}
		users, uerr := c.api.UsersGetUsers(ctx, []tg.InputUserClass{iu})
		if uerr != nil {
			return 0, 0, false, uerr
		}
		u := usersMapFromSlice(users)[peer.PeerID]
		if u == nil || u.Deleted {
			return 0, 0, true, nil
		}
		pidStr, dc, k := extractUserPhoto(u)
		return parseID(pidStr), dc, k, nil
	case "chat":
		mc, cerr := c.api.MessagesGetChats(ctx, []int64{peer.PeerID})
		if cerr != nil {
			return 0, 0, false, cerr
		}
		chats, _ := chatsMapFromSlice(mc.GetChats())
		ch := chats[peer.PeerID]
		if ch == nil || ch.Deactivated {
			return 0, 0, true, nil
		}
		pidStr, dc, k := extractChatPhoto(ch.Photo, false)
		return parseID(pidStr), dc, k, nil
	case "channel":
		inputCh, chErr := peer.ToInputChannel()
		if chErr != nil {
			return 0, 0, false, chErr
		}
		mc, cerr := c.api.ChannelsGetChannels(ctx, []tg.InputChannelClass{inputCh})
		if cerr != nil {
			return 0, 0, false, cerr
		}
		_, channels := chatsMapFromSlice(mc.GetChats())
		ch := channels[peer.PeerID]
		if ch == nil {
			return 0, 0, true, nil
		}
		pidStr, dc, k := extractChatPhoto(ch.Photo, ch.Min)
		return parseID(pidStr), dc, k, nil
	default:
		return 0, 0, false, ErrMediaUnavailable
	}
}

func (c *gotdLiveClient) SendText(ctx context.Context, peer Peer, text string, replyToMsgID int, randomID int64, entities []OutgoingEntity) (int, error) {
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return 0, err
	}
	if randomID == 0 {
		randomID = randomInt64()
	}
	req := &tg.MessagesSendMessageRequest{
		Peer:     inputPeer,
		Message:  text,
		RandomID: randomID,
	}
	if replyToMsgID > 0 {
		req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyToMsgID})
	}
	if tgEnts := buildTGInputEntities(entities); len(tgEnts) > 0 {
		req.SetEntities(tgEnts)
	}
	upd, err := c.api.MessagesSendMessage(ctx, req)
	if err != nil {
		return 0, WrapTGError(err, "telegram send message")
	}
	return extractMessageID(upd), nil
}

// canSendAsTGPhoto 报告图片附件是否满足 Telegram InputMediaUploadedPhoto 的格式、体积与尺寸要求。
func canSendAsTGPhoto(att Attachment) bool {
	if att.Kind != "image" {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(att.ContentType))
	if ct != "" && ct != "image/jpeg" && ct != "image/jpg" && ct != "image/png" {
		return false
	}
	if att.Size > 10<<20 {
		return false
	}
	if att.Width > 0 && att.Height > 0 {
		if att.Width+att.Height > 10000 {
			return false
		}
		longSide, shortSide := att.Width, att.Height
		if longSide < shortSide {
			longSide, shortSide = shortSide, longSide
		}
		if longSide > shortSide*20 {
			return false
		}
	}
	return true
}

// buildTGUploadedDocument 构造以文档形式发送的 MTProto 媒体对象，图片类附件附带宽高属性以便客户端展示预览。
func buildTGUploadedDocument(uploaded tg.InputFileClass, att Attachment, filename string) *tg.InputMediaUploadedDocument {
	mimeType := strings.TrimSpace(att.ContentType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	attrs := []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: filename}}
	if att.Kind == "image" && att.Width > 0 && att.Height > 0 {
		attrs = append(attrs, &tg.DocumentAttributeImageSize{W: att.Width, H: att.Height})
	}
	return &tg.InputMediaUploadedDocument{
		File:       uploaded,
		MimeType:   mimeType,
		Attributes: attrs,
	}
}

func (c *gotdLiveClient) SendMedia(ctx context.Context, peer Peer, att Attachment, data io.Reader, caption string, replyToMsgID int, randomID int64, entities []OutgoingEntity) (int, error) {
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return 0, err
	}
	filename := att.Filename
	if filename == "" {
		filename = "attachment"
	}
	asPhoto := canSendAsTGPhoto(att)
	up := uploader.NewUploader(c.api)
	var uploaded tg.InputFileClass
	switch {
	case att.Size > 0:
		// 显式传入已知字节数，使 10 MiB 以内的文件走 upload.saveFilePart 返回 InputFile，满足 Telegram InputMediaUploadedPhoto 要求。
		uploaded, err = up.Upload(ctx, uploader.NewUpload(filename, data, att.Size))
	case asPhoto:
		raw, rerr := io.ReadAll(io.LimitReader(data, (10<<20)+1))
		if rerr != nil {
			return 0, fmt.Errorf("read telegram photo media: %w", rerr)
		}
		if len(raw) > 10<<20 {
			asPhoto = false
			uploaded, err = up.FromReader(ctx, filename, io.MultiReader(bytes.NewReader(raw), data))
		} else {
			uploaded, err = up.FromBytes(ctx, filename, raw)
		}
	default:
		uploaded, err = up.FromReader(ctx, filename, data)
	}
	if err != nil {
		return 0, WrapTGError(err, "telegram upload media")
	}
	var media tg.InputMediaClass
	if asPhoto {
		media = &tg.InputMediaUploadedPhoto{File: uploaded}
	} else {
		media = buildTGUploadedDocument(uploaded, att, filename)
	}
	if randomID == 0 {
		randomID = randomInt64()
	}
	req := &tg.MessagesSendMediaRequest{
		Peer:     inputPeer,
		Media:    media,
		Message:  caption,
		RandomID: randomID,
	}
	if replyToMsgID > 0 {
		req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyToMsgID})
	}
	if caption != "" {
		if tgEnts := buildTGInputEntities(entities); len(tgEnts) > 0 {
			req.SetEntities(tgEnts)
		}
	}
	upd, err := c.api.MessagesSendMedia(ctx, req)
	if err != nil && asPhoto && tgerr.Is(err, "PHOTO_SAVE_FILE_INVALID", "PHOTO_INVALID_DIMENSIONS", "PHOTO_EXT_INVALID", "IMAGE_PROCESS_FAILED") {
		slog.WarnContext(ctx, "telegram photo upload rejected, falling back to document",
			"filename", filename, "content_type", att.ContentType, "size", att.Size,
			"width", att.Width, "height", att.Height, "error", err)
		req.Media = buildTGUploadedDocument(uploaded, att, filename)
		upd, err = c.api.MessagesSendMedia(ctx, req)
	}
	if err != nil {
		return 0, WrapTGError(err, "telegram send media")
	}
	return extractMessageID(upd), nil
}

// EditMessage 调用 MTProto messages.editMessage 原地修改指定消息的正文或媒体说明，返回远端编辑时间。
func (c *gotdLiveClient) EditMessage(ctx context.Context, peer Peer, msgID int, text string, entities []OutgoingEntity) (time.Time, error) {
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return time.Time{}, err
	}
	req := &tg.MessagesEditMessageRequest{
		Peer: inputPeer,
		ID:   msgID,
	}
	req.SetMessage(text)
	if tgEnts := buildTGInputEntities(entities); len(tgEnts) > 0 {
		req.SetEntities(tgEnts)
	}
	upd, err := c.api.MessagesEditMessage(ctx, req)
	if err != nil {
		if tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
			return time.Now().UTC(), nil
		}
		if tgerr.Is(err, "MESSAGE_EDIT_TIME_EXPIRED") {
			return time.Time{}, fmt.Errorf("%w: %w", ErrEditExpired, err)
		}
		if tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED") || tgerr.Is(err, "CHAT_ADMIN_REQUIRED") || tgerr.Is(err, "MESSAGE_ID_INVALID") {
			return time.Time{}, fmt.Errorf("%w: %w", ErrEditForbidden, err)
		}
		return time.Time{}, WrapTGError(err, "telegram edit message")
	}
	return extractEditDate(upd), nil
}

// SendReaction 调用 MTProto messages.sendReaction 为消息设置或清除当前账号的表情回应，返回权威表情快照。
func (c *gotdLiveClient) SendReaction(ctx context.Context, peer Peer, msgID int, emojis []string) ([]ReactionSnapshot, error) {
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return nil, err
	}
	req := &tg.MessagesSendReactionRequest{
		Peer:        inputPeer,
		MsgID:       msgID,
		AddToRecent: true,
	}
	if len(emojis) > 0 {
		list := make([]tg.ReactionClass, 0, len(emojis))
		for _, raw := range emojis {
			e := strings.TrimSpace(raw)
			if e == "" || e == ReactionPaidKey {
				continue
			}
			if strings.HasPrefix(e, ReactionCustomPrefix) {
				docID, perr := strconv.ParseInt(strings.TrimPrefix(e, ReactionCustomPrefix), 10, 64)
				if perr == nil && docID != 0 {
					list = append(list, &tg.ReactionCustomEmoji{DocumentID: docID})
				}
				continue
			}
			list = append(list, &tg.ReactionEmoji{Emoticon: CanonicalReactionEmoji(e)})
		}
		if len(list) > 0 {
			req.SetReaction(list)
		}
	}
	upd, err := c.api.MessagesSendReaction(ctx, req)
	if err != nil {
		return nil, mapTGReactionError(err, "telegram send reaction")
	}
	snaps, isMin, found := extractReactionsFromUpdates(upd, msgID, c.selfID)
	if !found || isMin {
		return c.GetMessageReactions(ctx, peer, msgID)
	}
	return c.enrichReactionDisplays(ctx, snaps), nil
}

// GetMessageReactions 调用 MTProto messages.getMessagesReactions 拉取单条消息的完整表情回应列表与当前账号选中状态。
func (c *gotdLiveClient) GetMessageReactions(ctx context.Context, peer Peer, msgID int) ([]ReactionSnapshot, error) {
	byID, err := c.GetMessagesReactions(ctx, peer, []int{msgID})
	if err != nil {
		return nil, err
	}
	return byID[msgID], nil
}

// GetMessagesReactions 分批调用 MTProto messages.getMessagesReactions 拉取一批消息的最新表情回应快照。
func (c *gotdLiveClient) GetMessagesReactions(ctx context.Context, peer Peer, msgIDs []int) (map[int][]ReactionSnapshot, error) {
	out := make(map[int][]ReactionSnapshot, len(msgIDs))
	if len(msgIDs) == 0 {
		return out, nil
	}
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return nil, err
	}
	const batchSize = 100
	for start := 0; start < len(msgIDs); start += batchSize {
		end := min(start+batchSize, len(msgIDs))
		chunk := msgIDs[start:end]
		upd, err := c.api.MessagesGetMessagesReactions(ctx, &tg.MessagesGetMessagesReactionsRequest{
			Peer: inputPeer,
			ID:   chunk,
		})
		if err != nil {
			return nil, mapTGReactionError(err, "telegram get messages reactions")
		}
		parsed := extractAllReactionsFromUpdates(upd, c.selfID)
		for _, id := range chunk {
			if id <= 0 {
				continue
			}
			snaps := parsed[id]
			if len(snaps) > 0 {
				snaps = c.enrichReactionDisplays(ctx, snaps)
			}
			out[id] = snaps
		}
	}
	return out, nil
}

// GetUnreadReactions 调用 MTProto messages.getUnreadReactions 拉取当前对话中含未读回应的消息快照。
func (c *gotdLiveClient) GetUnreadReactions(ctx context.Context, peer Peer, limit int) ([]IncomingMessage, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return nil, err
	}
	res, err := c.api.MessagesGetUnreadReactions(ctx, &tg.MessagesGetUnreadReactionsRequest{
		Peer:  inputPeer,
		Limit: limit,
	})
	if err != nil {
		return nil, mapTGReactionError(err, "telegram get unread reactions")
	}
	msgs, users, chats := unpackMessagesResponse(res)
	entities := c.buildHistoryEntities(ctx, users, chats)
	out := make([]IncomingMessage, 0, len(msgs))
	for _, mc := range msgs {
		parsed, ok := parseTGMessage(mc, entities, c.selfID, false, nil)
		if !ok {
			continue
		}
		parsed.ExternalChatID = peer.ExternalChatID
		parsed.Peer = peer
		if len(parsed.Reactions) > 0 {
			parsed.Reactions = c.enrichReactionDisplays(ctx, parsed.Reactions)
		}
		out = append(out, parsed)
	}
	return out, nil
}

// GetAvailableReactions 调用 MTProto messages.getAvailableReactions 获取当前账号可用的标准表情清单。
func (c *gotdLiveClient) GetAvailableReactions(ctx context.Context) ([]string, error) {
	res, err := c.api.MessagesGetAvailableReactions(ctx, 0)
	if err != nil {
		return nil, WrapTGError(err, "telegram get available reactions")
	}
	ar, ok := res.(*tg.MessagesAvailableReactions)
	if !ok || ar == nil {
		return nil, nil
	}
	seen := make(map[string]bool, len(ar.Reactions))
	out := make([]string, 0, len(ar.Reactions))
	for _, r := range ar.Reactions {
		if r.Inactive {
			continue
		}
		emoji := CanonicalReactionEmoji(r.Reaction)
		if emoji == "" || seen[emoji] {
			continue
		}
		seen[emoji] = true
		out = append(out, emoji)
	}
	return out, nil
}

// enrichReactionDisplays 为 snapshots 中的自定义表情补充来自 MTProto 的 Unicode 备选显示字符（Alt）并缓存结果。
func (c *gotdLiveClient) enrichReactionDisplays(ctx context.Context, snaps []ReactionSnapshot) []ReactionSnapshot {
	if c == nil || c.api == nil || len(snaps) == 0 {
		return snaps
	}
	var missingDocIDs []int64
	seenDoc := map[int64]bool{}
	c.customEmojiMu.RLock()
	for _, s := range snaps {
		if !strings.HasPrefix(s.Emoji, ReactionCustomPrefix) {
			continue
		}
		docID, err := strconv.ParseInt(strings.TrimPrefix(s.Emoji, ReactionCustomPrefix), 10, 64)
		if err != nil || docID == 0 {
			continue
		}
		if _, cached := c.customEmojiAlt[docID]; !cached && !seenDoc[docID] {
			seenDoc[docID] = true
			missingDocIDs = append(missingDocIDs, docID)
		}
	}
	c.customEmojiMu.RUnlock()

	if len(missingDocIDs) > 0 {
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		docs, err := c.api.MessagesGetCustomEmojiDocuments(dctx, missingDocIDs)
		cancel()
		c.customEmojiMu.Lock()
		if c.customEmojiAlt == nil {
			c.customEmojiAlt = map[int64]string{}
		}
		if err == nil {
			for _, dc := range docs {
				doc, ok := dc.(*tg.Document)
				if !ok || doc == nil {
					continue
				}
				alt := ""
				for _, attr := range doc.Attributes {
					if ce, ok := attr.(*tg.DocumentAttributeCustomEmoji); ok && ce != nil {
						alt = strings.TrimSpace(ce.Alt)
						break
					}
				}
				if alt == "" {
					alt = "✨"
				}
				c.customEmojiAlt[doc.ID] = alt
			}
		} else {
			slog.WarnContext(ctx, "load telegram custom emoji documents failed", "count", len(missingDocIDs), "error", err)
		}
		for _, id := range missingDocIDs {
			if _, ok := c.customEmojiAlt[id]; !ok {
				c.customEmojiAlt[id] = "✨"
			}
		}
		c.customEmojiMu.Unlock()
	}

	c.customEmojiMu.RLock()
	defer c.customEmojiMu.RUnlock()
	for i := range snaps {
		if !strings.HasPrefix(snaps[i].Emoji, ReactionCustomPrefix) {
			continue
		}
		docID, err := strconv.ParseInt(strings.TrimPrefix(snaps[i].Emoji, ReactionCustomPrefix), 10, 64)
		if err != nil || docID == 0 {
			continue
		}
		if alt := c.customEmojiAlt[docID]; alt != "" {
			snaps[i].Display = alt
		}
	}
	return snaps
}

// SearchGroupParticipants 查询普通群或超级群成员列表，并同步提取群内允许的表情回应设置。
func (c *gotdLiveClient) SearchGroupParticipants(ctx context.Context, peer Peer, query string, limit int) ([]GroupParticipant, *GroupReactionsMeta, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	qLower := strings.ToLower(strings.TrimSpace(query))
	switch peer.PeerType {
	case "chat":
		full, err := c.api.MessagesGetFullChat(ctx, peer.PeerID)
		if err != nil {
			if tgerr.Is(err, "CHAT_ADMIN_REQUIRED", "CHANNEL_PRIVATE", "PEER_ID_INVALID") {
				slog.WarnContext(ctx, "search telegram basic chat participants denied", "peer", peer.ExternalChatID, "error", err)
				return nil, nil, nil
			}
			return nil, nil, WrapTGError(err, "telegram get full chat for participants")
		}
		usersByID := usersMapFromSlice(full.Users)
		cf, ok := full.FullChat.(*tg.ChatFull)
		if !ok || cf == nil {
			return nil, nil, nil
		}
		meta := parseChatAvailableReactions(cf.AvailableReactions)
		var out []GroupParticipant
		if parts, ok := cf.Participants.(*tg.ChatParticipants); ok && parts != nil {
			for _, p := range parts.Participants {
				u := usersByID[p.GetUserID()]
				if u == nil || u.Deleted || u.Self || (c.selfID > 0 && u.ID == c.selfID) {
					continue
				}
				name := formatUserName(u)
				uname := strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
				if qLower != "" && !strings.Contains(strings.ToLower(name), qLower) && !strings.Contains(strings.ToLower(uname), qLower) {
					continue
				}
				pid, pdc, pknown := extractUserPhoto(u)
				out = append(out, GroupParticipant{
					ExternalID: FormatPeerKey("user", u.ID),
					Username:   uname,
					Name:       name,
					AccessHash: u.AccessHash,
					PhotoID:    pid,
					PhotoDC:    pdc,
					PhotoKnown: pknown,
				})
				if len(out) >= limit {
					break
				}
			}
		}
		return out, meta, nil
	case "channel":
		inputCh, chErr := peer.ToInputChannel()
		if chErr != nil {
			return nil, nil, chErr
		}
		var meta *GroupReactionsMeta
		if full, ferr := c.api.ChannelsGetFullChannel(ctx, inputCh); ferr == nil && full != nil {
			if cf, ok := full.FullChat.(*tg.ChannelFull); ok && cf != nil {
				meta = parseChatAvailableReactions(cf.AvailableReactions)
			}
		} else if ferr != nil {
			slog.WarnContext(ctx, "load telegram full channel for reactions meta failed", "peer", peer.ExternalChatID, "error", ferr)
		}
		var filter tg.ChannelParticipantsFilterClass = &tg.ChannelParticipantsRecent{}
		if strings.TrimSpace(query) != "" {
			filter = &tg.ChannelParticipantsSearch{Q: strings.TrimSpace(query)}
		}
		res, err := c.api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: inputCh,
			Filter:  filter,
			Limit:   limit,
		})
		if err != nil {
			if tgerr.Is(err, "CHAT_ADMIN_REQUIRED", "CHANNEL_PRIVATE", "CHAT_WRITE_FORBIDDEN") {
				slog.WarnContext(ctx, "search telegram supergroup participants denied", "peer", peer.ExternalChatID, "error", err)
				return nil, meta, nil
			}
			return nil, meta, WrapTGError(err, "telegram get channel participants")
		}
		cp, ok := res.(*tg.ChannelsChannelParticipants)
		if !ok || cp == nil {
			return nil, meta, nil
		}
		usersByID := usersMapFromSlice(cp.Users)
		var out []GroupParticipant
		for _, p := range cp.Participants {
			uid, hasUID := channelParticipantUserID(p)
			if !hasUID {
				continue
			}
			u := usersByID[uid]
			if u == nil || u.Deleted || u.Self || (c.selfID > 0 && u.ID == c.selfID) {
				continue
			}
			name := formatUserName(u)
			uname := strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
			pid, pdc, pknown := extractUserPhoto(u)
			out = append(out, GroupParticipant{
				ExternalID: FormatPeerKey("user", u.ID),
				Username:   uname,
				Name:       name,
				AccessHash: u.AccessHash,
				PhotoID:    pid,
				PhotoDC:    pdc,
				PhotoKnown: pknown,
			})
			if len(out) >= limit {
				break
			}
		}
		return out, meta, nil
	default:
		return nil, nil, nil
	}
}

// ListExternalGroupMembers 查询普通群或超级群成员列表（包含自己与机器人），同时返回总人数、隐藏状态与群表情策略。
func (c *gotdLiveClient) ListExternalGroupMembers(ctx context.Context, peer Peer, query string, limit int) (*ExternalMemberListResult, *GroupReactionsMeta, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	qLower := strings.ToLower(strings.TrimSpace(query))
	switch peer.PeerType {
	case "chat":
		full, err := c.api.MessagesGetFullChat(ctx, peer.PeerID)
		if err != nil {
			if tgerr.Is(err, "CHAT_ADMIN_REQUIRED", "CHANNEL_PRIVATE", "PEER_ID_INVALID") {
				slog.WarnContext(ctx, "list telegram basic chat members denied", "peer", peer.ExternalChatID, "error", err)
				return &ExternalMemberListResult{ParticipantsHidden: true}, nil, nil
			}
			return nil, nil, WrapTGError(err, "telegram get full chat for members")
		}
		usersByID := usersMapFromSlice(full.Users)
		cf, ok := full.FullChat.(*tg.ChatFull)
		if !ok || cf == nil {
			return &ExternalMemberListResult{}, nil, nil
		}
		meta := parseChatAvailableReactions(cf.AvailableReactions)
		var all []ExternalMemberSummary
		totalCount := 0
		if parts, ok := cf.Participants.(*tg.ChatParticipants); ok && parts != nil {
			for _, p := range parts.Participants {
				uid, role, rank, ok := chatParticipantInfo(p)
				if !ok {
					continue
				}
				u := usersByID[uid]
				if u == nil || u.Deleted {
					continue
				}
				totalCount++
				name := formatUserName(u)
				uname := primaryUsernameOf(u)
				if qLower != "" && !strings.Contains(strings.ToLower(name), qLower) && !strings.Contains(strings.ToLower(uname), qLower) {
					continue
				}
				pid, pdc, pknown := extractUserPhoto(u)
				all = append(all, ExternalMemberSummary{
					ExternalID: FormatPeerKey("user", u.ID),
					Name:       name,
					Username:   uname,
					Role:       role,
					Rank:       strings.TrimSpace(rank),
					AccessHash: u.AccessHash,
					IsBot:      u.Bot,
					IsSelf:     u.Self || (c.selfID > 0 && u.ID == c.selfID),
					Verified:   u.Verified,
					Scam:       u.Scam,
					Fake:       u.Fake,
					Premium:    u.Premium,
					PhotoID:    pid,
					PhotoDC:    pdc,
					PhotoKnown: pknown,
				})
			}
		}
		sortExternalMembers(all)
		if len(all) > limit {
			all = all[:limit]
		}
		return &ExternalMemberListResult{
			Members:    all,
			TotalCount: totalCount,
		}, meta, nil

	case "channel":
		inputCh, chErr := peer.ToInputChannel()
		if chErr != nil {
			return nil, nil, chErr
		}
		var meta *GroupReactionsMeta
		totalCount := 0
		hidden := false
		if full, ferr := c.api.ChannelsGetFullChannel(ctx, inputCh); ferr == nil && full != nil {
			if cf, ok := full.FullChat.(*tg.ChannelFull); ok && cf != nil {
				meta = parseChatAvailableReactions(cf.AvailableReactions)
				totalCount, _ = cf.GetParticipantsCount()
				hidden = cf.ParticipantsHidden
			}
		} else if ferr != nil {
			slog.WarnContext(ctx, "load telegram full channel for members failed", "peer", peer.ExternalChatID, "error", ferr)
		}
		var filter tg.ChannelParticipantsFilterClass = &tg.ChannelParticipantsRecent{}
		if strings.TrimSpace(query) != "" {
			filter = &tg.ChannelParticipantsSearch{Q: strings.TrimSpace(query)}
		}
		res, err := c.api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: inputCh,
			Filter:  filter,
			Limit:   limit,
		})
		if err != nil {
			if tgerr.Is(err, "CHAT_ADMIN_REQUIRED", "CHANNEL_PRIVATE", "CHAT_WRITE_FORBIDDEN") {
				slog.WarnContext(ctx, "list telegram supergroup members denied", "peer", peer.ExternalChatID, "error", err)
				return &ExternalMemberListResult{
					TotalCount:         totalCount,
					ParticipantsHidden: true,
				}, meta, nil
			}
			return nil, meta, WrapTGError(err, "telegram get channel members")
		}
		cp, ok := res.(*tg.ChannelsChannelParticipants)
		if !ok || cp == nil {
			return &ExternalMemberListResult{
				TotalCount:         totalCount,
				ParticipantsHidden: hidden,
			}, meta, nil
		}
		if totalCount == 0 && cp.Count > 0 {
			totalCount = cp.Count
		}
		usersByID := usersMapFromSlice(cp.Users)
		all := make([]ExternalMemberSummary, 0, len(cp.Participants))
		for _, p := range cp.Participants {
			uid, role, rank, ok := channelParticipantInfo(p)
			if !ok {
				continue
			}
			u := usersByID[uid]
			if u == nil || u.Deleted {
				continue
			}
			pid, pdc, pknown := extractUserPhoto(u)
			all = append(all, ExternalMemberSummary{
				ExternalID: FormatPeerKey("user", u.ID),
				Name:       formatUserName(u),
				Username:   primaryUsernameOf(u),
				Role:       role,
				Rank:       strings.TrimSpace(rank),
				AccessHash: u.AccessHash,
				IsBot:      u.Bot,
				IsSelf:     u.Self || (c.selfID > 0 && u.ID == c.selfID),
				Verified:   u.Verified,
				Scam:       u.Scam,
				Fake:       u.Fake,
				Premium:    u.Premium,
				PhotoID:    pid,
				PhotoDC:    pdc,
				PhotoKnown: pknown,
			})
		}
		sortExternalMembers(all)
		if len(all) > limit {
			all = all[:limit]
		}
		return &ExternalMemberListResult{
			Members:            all,
			TotalCount:         totalCount,
			ParticipantsHidden: hidden,
		}, meta, nil

	default:
		return &ExternalMemberListResult{}, nil, nil
	}
}

// GetExternalMemberProfile 拉取外部群成员完整资料与群内角色；支持 access_hash、群消息回退、普通群与 @username 解析。
func (c *gotdLiveClient) GetExternalMemberProfile(ctx context.Context, groupPeer Peer, userID int64, accessHash int64, username string, hintMsgID int) (*ExternalMemberProfile, error) {
	cleanUname := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if userID == 0 && cleanUname != "" {
		res, err := c.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: cleanUname})
		if err != nil {
			if tgerr.Is(err, "USERNAME_INVALID", "USERNAME_NOT_OCCUPIED") {
				return nil, fmt.Errorf("%w: %w", ErrExternalMemberNotFound, err)
			}
			return nil, WrapTGError(err, "telegram resolve member username")
		}
		pu, ok := res.Peer.(*tg.PeerUser)
		if !ok || pu == nil {
			return nil, ErrExternalMemberNotFound
		}
		u := usersMapFromSlice(res.Users)[pu.UserID]
		if u == nil {
			return nil, ErrExternalMemberNotFound
		}
		userID = u.ID
		accessHash = u.AccessHash
	}
	if userID <= 0 {
		return nil, ErrExternalMemberNotFound
	}

	var uf *tg.UsersUserFull
	var lastErr error
	var role GroupMemberRole
	var rank string
	checkedBasicChat := false

	isSelfTarget := c.selfID > 0 && userID == c.selfID
	if isSelfTarget {
		uf, lastErr = c.api.UsersGetFullUser(ctx, &tg.InputUserSelf{})
	} else {
		if accessHash != 0 {
			uf, lastErr = c.api.UsersGetFullUser(ctx, &tg.InputUser{UserID: userID, AccessHash: accessHash})
		}
		if uf == nil && hintMsgID > 0 && groupPeer.PeerType != "" && groupPeer.PeerID > 0 {
			if groupInputPeer, perr := groupPeer.ToInputPeer(); perr == nil {
				uf, lastErr = c.api.UsersGetFullUser(ctx, &tg.InputUserFromMessage{
					Peer:   groupInputPeer,
					MsgID:  hintMsgID,
					UserID: userID,
				})
			}
		}
		if uf == nil && groupPeer.PeerType == "chat" && groupPeer.PeerID > 0 {
			checkedBasicChat = true
			if full, ferr := c.api.MessagesGetFullChat(ctx, groupPeer.PeerID); ferr == nil && full != nil {
				if cf, ok := full.FullChat.(*tg.ChatFull); ok && cf != nil {
					if parts, ok := cf.Participants.(*tg.ChatParticipants); ok && parts != nil {
						for _, p := range parts.Participants {
							if pid, pRole, pRank, pok := chatParticipantInfo(p); pok && pid == userID {
								role, rank = pRole, strings.TrimSpace(pRank)
								break
							}
						}
					}
				}
				if u := usersMapFromSlice(full.Users)[userID]; u != nil && u.AccessHash != 0 {
					uf, lastErr = c.api.UsersGetFullUser(ctx, &tg.InputUser{UserID: u.ID, AccessHash: u.AccessHash})
				}
			} else if ferr != nil {
				slog.WarnContext(ctx, "lookup telegram basic chat member access_hash failed",
					"peer", groupPeer.ExternalChatID, "user_id", userID, "error", ferr)
			}
		}
		if uf == nil && cleanUname != "" {
			if res, rerr := c.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: cleanUname}); rerr == nil {
				if pu, ok := res.Peer.(*tg.PeerUser); ok && pu != nil {
					if u := usersMapFromSlice(res.Users)[pu.UserID]; u != nil && (userID == 0 || u.ID == userID) {
						uf, lastErr = c.api.UsersGetFullUser(ctx, &tg.InputUser{UserID: u.ID, AccessHash: u.AccessHash})
					}
				}
			} else {
				lastErr = rerr
			}
		}
	}

	if uf == nil {
		if lastErr == nil {
			return nil, ErrExternalMemberNotFound
		}
		if tgerr.Is(lastErr, "USER_ID_INVALID", "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID") {
			return nil, fmt.Errorf("%w: %w", ErrExternalMemberNotFound, lastErr)
		}
		return nil, WrapTGError(lastErr, "telegram get full user")
	}

	usersByID := usersMapFromSlice(uf.Users)
	u := usersByID[uf.FullUser.ID]
	if u == nil {
		u = usersByID[userID]
	}
	if u == nil {
		return nil, ErrExternalMemberNotFound
	}

	if role == "" && groupPeer.PeerType == "channel" && groupPeer.PeerID > 0 && u.AccessHash != 0 {
		if inputCh, cerr := groupPeer.ToInputChannel(); cerr == nil {
			if cp, perr := c.api.ChannelsGetParticipant(ctx, &tg.ChannelsGetParticipantRequest{
				Channel:     inputCh,
				Participant: &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash},
			}); perr == nil && cp != nil {
				if pid, pRole, pRank, ok := channelParticipantInfo(cp.Participant); ok && pid == u.ID {
					role, rank = pRole, strings.TrimSpace(pRank)
				}
			} else if perr != nil {
				slog.WarnContext(ctx, "fetch telegram channel participant role failed",
					"peer", groupPeer.ExternalChatID, "user_id", u.ID, "error", perr)
			}
		}
	} else if role == "" && !checkedBasicChat && groupPeer.PeerType == "chat" && groupPeer.PeerID > 0 {
		if full, ferr := c.api.MessagesGetFullChat(ctx, groupPeer.PeerID); ferr == nil && full != nil {
			if cf, ok := full.FullChat.(*tg.ChatFull); ok && cf != nil {
				if parts, ok := cf.Participants.(*tg.ChatParticipants); ok && parts != nil {
					for _, p := range parts.Participants {
						if pid, pRole, pRank, pok := chatParticipantInfo(p); pok && pid == u.ID {
							role, rank = pRole, strings.TrimSpace(pRank)
							break
						}
					}
				}
			}
		} else if ferr != nil {
			slog.WarnContext(ctx, "fetch telegram basic chat participant role failed",
				"peer", groupPeer.ExternalChatID, "user_id", u.ID, "error", ferr)
		}
	}

	about, _ := uf.FullUser.GetAbout()
	firstName, _ := u.GetFirstName()
	lastName, _ := u.GetLastName()
	phone, _ := u.GetPhone()
	pid, pdc, pknown := extractUserPhoto(u)

	return &ExternalMemberProfile{
		ExternalID:            FormatPeerKey("user", u.ID),
		Name:                  formatUserName(u),
		FirstName:             strings.TrimSpace(firstName),
		LastName:              strings.TrimSpace(lastName),
		Username:              primaryUsernameOf(u),
		Phone:                 strings.TrimSpace(phone),
		About:                 strings.TrimSpace(about),
		Role:                  role,
		Rank:                  rank,
		AccessHash:            u.AccessHash,
		IsBot:                 u.Bot,
		IsSelf:                u.Self || (c.selfID > 0 && u.ID == c.selfID),
		Deleted:               u.Deleted,
		Verified:              u.Verified,
		Scam:                  u.Scam,
		Fake:                  u.Fake,
		Premium:               u.Premium,
		Blocked:               uf.FullUser.Blocked,
		ContactRequirePremium: uf.FullUser.ContactRequirePremium || u.ContactRequirePremium,
		CommonChatsCount:      uf.FullUser.CommonChatsCount,
		PhotoID:               pid,
		PhotoDC:               pdc,
		PhotoKnown:            pknown,
	}, nil
}

// DeleteMessages 调用 MTProto 删除指定消息列表：超级群/频道调用 channels.deleteMessages（全局删除），单聊/普通群调用 messages.deleteMessages（按 revoke 控制是否双向删除）。
func (c *gotdLiveClient) DeleteMessages(ctx context.Context, peer Peer, msgIDs []int, revoke bool) error {
	if len(msgIDs) == 0 {
		return nil
	}
	var err error
	if peer.PeerType == "channel" {
		inputCh, chErr := peer.ToInputChannel()
		if chErr != nil {
			return chErr
		}
		_, err = c.api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: inputCh,
			ID:      msgIDs,
		})
	} else {
		_, err = c.api.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
			Revoke: revoke,
			ID:     msgIDs,
		})
	}
	if err != nil {
		if tgerr.Is(err, "MESSAGE_ID_INVALID") {
			return nil
		}
		if tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN") || tgerr.Is(err, "CHAT_ADMIN_REQUIRED") || tgerr.Is(err, "CHANNEL_PRIVATE") {
			return fmt.Errorf("%w: %w", ErrDeleteForbidden, err)
		}
		return WrapTGError(err, "telegram delete messages")
	}
	return nil
}

// ForwardMessages 调用 MTProto messages.forwardMessages 将 fromPeer 中的指定消息按顺序转发到 toPeer。
func (c *gotdLiveClient) ForwardMessages(ctx context.Context, fromPeer, toPeer Peer, msgIDs []int, randomIDs []int64, dropAuthor bool) ([]ForwardedMessageInfo, error) {
	if len(msgIDs) == 0 {
		return nil, nil
	}
	inputFrom, err := fromPeer.ToInputPeer()
	if err != nil {
		return nil, err
	}
	inputTo, err := toPeer.ToInputPeer()
	if err != nil {
		return nil, err
	}
	rands := make([]int64, len(msgIDs))
	for i := range msgIDs {
		if i < len(randomIDs) && randomIDs[i] != 0 {
			rands[i] = randomIDs[i]
		} else {
			rands[i] = randomInt64()
		}
	}
	req := &tg.MessagesForwardMessagesRequest{
		FromPeer:   inputFrom,
		ToPeer:     inputTo,
		ID:         msgIDs,
		RandomID:   rands,
		DropAuthor: dropAuthor,
	}
	upd, err := c.api.MessagesForwardMessages(ctx, req)
	if err != nil {
		switch {
		case tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED", "CHAT_WRITE_FORBIDDEN", "CHAT_SEND_MEDIA_FORBIDDEN", "CHAT_SEND_PLAIN_FORBIDDEN", "CHANNEL_PRIVATE", "USER_IS_BLOCKED", "USER_BANNED_IN_CHANNEL", "PEER_FLOOD"):
			return nil, fmt.Errorf("%w: %w", ErrForwardForbidden, err)
		case tgerr.Is(err, "MESSAGE_ID_INVALID", "MESSAGE_IDS_EMPTY"):
			return nil, fmt.Errorf("%w: %w", ErrForwardMessageNotFound, err)
		default:
			return nil, WrapTGError(err, "telegram forward messages")
		}
	}
	return extractForwardedMessages(upd, msgIDs, rands, dropAuthor, 0), nil
}

// GetNotifyDefaults 拉取账号在 Telegram 官方客户端中的全局私聊、群聊与广播频道默认通知静音设置。
func (c *gotdLiveClient) GetNotifyDefaults(ctx context.Context) (NotifyDefaults, error) {
	now := time.Now().UTC()
	users, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyUsers{})
	if err != nil {
		return NotifyDefaults{}, WrapTGError(err, "telegram get users notify settings")
	}
	chats, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyChats{})
	if err != nil {
		return NotifyDefaults{}, WrapTGError(err, "telegram get chats notify settings")
	}
	broadcasts, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyBroadcasts{})
	if err != nil {
		return NotifyDefaults{}, WrapTGError(err, "telegram get broadcasts notify settings")
	}
	return NotifyDefaults{
		UsersMuted:      parseMuteState(*users, now) == MuteMuted,
		ChatsMuted:      parseMuteState(*chats, now) == MuteMuted,
		BroadcastsMuted: parseMuteState(*broadcasts, now) == MuteMuted,
	}, nil
}

// GetPeerMuteState 拉取指定单聊或群聊对端在 Telegram 中的三态静音覆写设置。
func (c *gotdLiveClient) GetPeerMuteState(ctx context.Context, peer Peer) (MuteState, error) {
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return MuteDefault, err
	}
	ns, err := c.api.AccountGetNotifySettings(ctx, &tg.InputNotifyPeer{Peer: inputPeer})
	if err != nil {
		return MuteDefault, WrapTGError(err, "telegram get peer notify settings")
	}
	return parseMuteState(*ns, time.Now().UTC()), nil
}

// SetPeerMuted 将指定单聊或群聊对端的静音状态写回 Telegram 官方客户端（静音时设为永久静音，取消静音时显式开启提醒）。
func (c *gotdLiveClient) SetPeerMuted(ctx context.Context, peer Peer, muted bool) error {
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return err
	}
	var settings tg.InputPeerNotifySettings
	if muted {
		settings.SetSilent(true)
		settings.SetMuteUntil(math.MaxInt32)
	} else {
		settings.SetSilent(false)
		settings.SetMuteUntil(0)
	}
	_, err = c.api.AccountUpdateNotifySettings(ctx, &tg.AccountUpdateNotifySettingsRequest{
		Peer:     &tg.InputNotifyPeer{Peer: inputPeer},
		Settings: settings,
	})
	if err != nil {
		return WrapTGError(err, "telegram update notify settings")
	}
	return nil
}

// MarkReadHistory 将 Telegram 单聊、普通群或超级群的入站已读水位推进到 maxID。
func (c *gotdLiveClient) MarkReadHistory(ctx context.Context, peer Peer, maxID int) error {
	if maxID <= 0 {
		return nil
	}
	if peer.PeerType == "channel" {
		inputCh, err := peer.ToInputChannel()
		if err != nil {
			return err
		}
		if _, err := c.api.ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{
			Channel: inputCh,
			MaxID:   maxID,
		}); err != nil {
			return WrapTGError(err, "telegram mark channel history read")
		}
		return nil
	}
	inputPeer, err := peer.ToInputPeer()
	if err != nil {
		return err
	}
	if _, err := c.api.MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{
		Peer:  inputPeer,
		MaxID: maxID,
	}); err != nil {
		return WrapTGError(err, "telegram mark history read")
	}
	return nil
}

// CheckChatInvite 查询私有邀请链接对应的群组或频道元数据，不触发入群动作。
func (c *gotdLiveClient) CheckChatInvite(ctx context.Context, hash string) (CheckedChatInvite, error) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return CheckedChatInvite{}, ErrExternalLinkExpired
	}
	res, err := c.api.MessagesCheckChatInvite(ctx, hash)
	if err != nil {
		return CheckedChatInvite{}, mapTGExternalLinkError(err, "telegram check chat invite")
	}
	switch v := res.(type) {
	case *tg.ChatInviteAlready:
		return checkedInviteFromChat(v.Chat, true, 0), nil
	case *tg.ChatInvitePeek:
		return checkedInviteFromChat(v.Chat, false, v.Expires), nil
	case *tg.ChatInvite:
		kind := LinkTargetGroup
		isBroadcast := v.Broadcast && !v.Megagroup
		if isBroadcast {
			kind = LinkTargetBroadcast
		}
		about, _ := v.GetAbout()
		_, hasSub := v.GetSubscriptionPricing()
		requiresPayment := hasSub || v.SubscriptionFormID != 0
		return CheckedChatInvite{
			AlreadyJoined:   false,
			IsBroadcast:     isBroadcast,
			RequiresPayment: requiresPayment,
			Target: ExternalLinkTarget{
				Kind:             kind,
				Title:            strings.TrimSpace(v.Title),
				About:            strings.TrimSpace(about),
				ParticipantCount: v.ParticipantsCount,
				Verified:         v.Verified,
				Scam:             v.Scam,
				Fake:             v.Fake,
				RequestNeeded:    v.RequestNeeded,
				AlreadyJoined:    false,
			},
		}, nil
	default:
		return CheckedChatInvite{}, ErrExternalLinkUnsupported
	}
}

// ImportChatInvite 使用私有邀请 hash 加入群聊，并同步登记频道 access_hash 与更新序列。
func (c *gotdLiveClient) ImportChatInvite(ctx context.Context, hash string) (JoinedChatResult, error) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return JoinedChatResult{}, ErrExternalLinkExpired
	}
	res, err := c.api.MessagesImportChatInvite(ctx, hash)
	if err != nil {
		if tgerr.Is(err, "INVITE_REQUEST_SENT") {
			return JoinedChatResult{PendingApproval: true}, nil
		}
		if tgerr.Is(err, "STARS_PAYMENT_REQUIRED") {
			return JoinedChatResult{PaymentRequired: true}, nil
		}
		if tgerr.Is(err, "USER_ALREADY_PARTICIPANT") {
			checked, cerr := c.CheckChatInvite(ctx, hash)
			if cerr != nil {
				return JoinedChatResult{}, cerr
			}
			return JoinedChatResult{Peer: checked.Peer, IsBroadcast: checked.IsBroadcast}, nil
		}
		return JoinedChatResult{}, mapTGExternalLinkError(err, "telegram import chat invite")
	}
	return c.handleJoinResult(ctx, res, nil)
}

// ResolveUsername 解析公开 @username 对应的用户、机器人、群聊或单向广播频道。
func (c *gotdLiveClient) ResolveUsername(ctx context.Context, username string) (ResolvedUsername, error) {
	uname := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if uname == "" {
		return ResolvedUsername{}, ErrExternalLinkExpired
	}
	res, err := c.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: uname})
	if err != nil {
		return ResolvedUsername{}, mapTGExternalLinkError(err, "telegram resolve username")
	}
	usersByID := usersMapFromSlice(res.Users)
	chatsByID, channelsByID := chatsMapFromSlice(res.Chats)
	switch p := res.Peer.(type) {
	case *tg.PeerUser:
		u := usersByID[p.UserID]
		if u == nil || u.Deleted || u.Self || u.ID == TelegramServiceUserID || (c.selfID > 0 && u.ID == c.selfID) {
			return ResolvedUsername{Unsupported: true}, nil
		}
		cleanUname := strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
		if u.Bot {
			return ResolvedUsername{
				IsBot: true,
				Target: ExternalLinkTarget{
					Kind:     LinkTargetBot,
					Title:    formatUserName(u),
					Username: cleanUname,
					Verified: u.Verified,
					Scam:     u.Scam,
					Fake:     u.Fake,
				},
			}, nil
		}
		pid, pdc, pknown := extractUserPhoto(u)
		peer := Peer{
			ExternalChatID: FormatPeerKey("user", u.ID),
			PeerType:       "user",
			PeerID:         u.ID,
			AccessHash:     AccessHash(u.AccessHash),
			Title:          formatUserName(u),
			Username:       cleanUname,
			IsGroup:        false,
			PhotoID:        pid,
			PhotoDC:        pdc,
			PhotoKnown:     pknown,
		}
		return ResolvedUsername{
			Peer: &peer,
			Target: ExternalLinkTarget{
				Kind:     LinkTargetUser,
				Title:    peer.Title,
				Username: cleanUname,
				Verified: u.Verified,
				Scam:     u.Scam,
				Fake:     u.Fake,
			},
		}, nil
	case *tg.PeerChannel:
		ch := channelsByID[p.ChannelID]
		if ch == nil {
			return ResolvedUsername{Unsupported: true}, nil
		}
		if c.accessHasher != nil && ch.AccessHash != 0 && c.selfID > 0 {
			_ = c.accessHasher.SetChannelAccessHash(ctx, c.selfID, ch.ID, ch.AccessHash)
		}
		cleanUname := strings.TrimPrefix(strings.TrimSpace(ch.Username), "@")
		count, _ := ch.GetParticipantsCount()
		if !ch.Megagroup && !ch.Broadcast {
			return ResolvedUsername{Unsupported: true}, nil
		}
		isBroadcast := ch.Broadcast && !ch.Megagroup
		kind := LinkTargetGroup
		if isBroadcast {
			kind = LinkTargetBroadcast
		}
		pid, pdc, pknown := extractChatPhoto(ch.Photo, ch.Min)
		peer := Peer{
			ExternalChatID:   FormatPeerKey("channel", ch.ID),
			PeerType:         "channel",
			PeerID:           ch.ID,
			AccessHash:       AccessHash(ch.AccessHash),
			Title:            strings.TrimSpace(ch.Title),
			Username:         cleanUname,
			IsGroup:          true,
			IsBroadcast:      isBroadcast,
			CanPost:          channelCanPost(ch),
			ParticipantCount: count,
			PhotoID:          pid,
			PhotoDC:          pdc,
			PhotoKnown:       pknown,
		}
		joined := !ch.Left
		return ResolvedUsername{
			AlreadyJoined: joined,
			IsBroadcast:   isBroadcast,
			RequestNeeded: ch.JoinRequest,
			Peer:          &peer,
			Target: ExternalLinkTarget{
				Kind:             kind,
				Title:            peer.Title,
				Username:         cleanUname,
				ParticipantCount: count,
				Verified:         ch.Verified,
				Scam:             ch.Scam,
				Fake:             ch.Fake,
				RequestNeeded:    ch.JoinRequest,
				AlreadyJoined:    joined,
			},
		}, nil
	case *tg.PeerChat:
		ch := chatsByID[p.ChatID]
		if ch == nil || ch.Deactivated {
			return ResolvedUsername{Unsupported: true}, nil
		}
		pid, pdc, pknown := extractChatPhoto(ch.Photo, false)
		peer := Peer{
			ExternalChatID: FormatPeerKey("chat", ch.ID),
			PeerType:       "chat",
			PeerID:         ch.ID,
			Title:          strings.TrimSpace(ch.Title),
			IsGroup:        true,
			PhotoID:        pid,
			PhotoDC:        pdc,
			PhotoKnown:     pknown,
		}
		joined := !ch.Left
		return ResolvedUsername{
			AlreadyJoined: joined,
			Peer:          &peer,
			Target: ExternalLinkTarget{
				Kind:             LinkTargetGroup,
				Title:            peer.Title,
				ParticipantCount: ch.ParticipantsCount,
				AlreadyJoined:    joined,
			},
		}, nil
	default:
		return ResolvedUsername{Unsupported: true}, nil
	}
}

// JoinChannel 加入公开超级群，并同步登记频道 access_hash 与更新序列。
func (c *gotdLiveClient) JoinChannel(ctx context.Context, peer Peer) (JoinedChatResult, error) {
	inputCh, err := peer.ToInputChannel()
	if err != nil {
		return JoinedChatResult{}, err
	}
	res, err := c.api.ChannelsJoinChannel(ctx, inputCh)
	if err != nil {
		if tgerr.Is(err, "INVITE_REQUEST_SENT") {
			return JoinedChatResult{PendingApproval: true}, nil
		}
		if tgerr.Is(err, "STARS_PAYMENT_REQUIRED") {
			return JoinedChatResult{PaymentRequired: true}, nil
		}
		if tgerr.Is(err, "USER_ALREADY_PARTICIPANT") {
			peerCopy := peer
			return JoinedChatResult{Peer: &peerCopy}, nil
		}
		return JoinedChatResult{}, mapTGExternalLinkError(err, "telegram join channel")
	}
	return c.handleJoinResult(ctx, res, &peer)
}

func (c *gotdLiveClient) handleJoinResult(ctx context.Context, res tg.MessagesChatInviteJoinResultClass, fallbackPeer *Peer) (JoinedChatResult, error) {
	switch v := res.(type) {
	case *tg.MessagesChatInviteJoinResultWebView:
		return JoinedChatResult{WebViewRequired: true}, nil
	case *tg.MessagesChatInviteJoinResultOk:
		peer, isBroadcast := c.extractJoinedPeer(ctx, v.Updates, fallbackPeer)
		if c.gaps != nil && v.Updates != nil {
			if err := c.gaps.Handle(ctx, v.Updates); err != nil {
				slog.WarnContext(ctx, "handle telegram join updates failed", "error", err)
			}
		}
		return JoinedChatResult{Peer: peer, IsBroadcast: isBroadcast}, nil
	default:
		if fallbackPeer != nil {
			peerCopy := *fallbackPeer
			return JoinedChatResult{Peer: &peerCopy}, nil
		}
		return JoinedChatResult{}, ErrExternalLinkUnsupported
	}
}

func (c *gotdLiveClient) extractJoinedPeer(ctx context.Context, upd tg.UpdatesClass, fallback *Peer) (*Peer, bool) {
	var chats []tg.ChatClass
	switch v := upd.(type) {
	case *tg.Updates:
		chats = v.Chats
	case *tg.UpdatesCombined:
		chats = v.Chats
	}
	var picked *Peer
	var isBroadcast bool
	for _, cc := range chats {
		switch ch := cc.(type) {
		case *tg.Channel:
			if c.accessHasher != nil && ch.AccessHash != 0 && c.selfID > 0 {
				_ = c.accessHasher.SetChannelAccessHash(ctx, c.selfID, ch.ID, ch.AccessHash)
			}
			if ch.Megagroup || ch.Broadcast {
				chIsBroadcast := ch.Broadcast && !ch.Megagroup
				count, _ := ch.GetParticipantsCount()
				pid, pdc, pknown := extractChatPhoto(ch.Photo, ch.Min)
				p := Peer{
					ExternalChatID:   FormatPeerKey("channel", ch.ID),
					PeerType:         "channel",
					PeerID:           ch.ID,
					AccessHash:       AccessHash(ch.AccessHash),
					Title:            strings.TrimSpace(ch.Title),
					Username:         strings.TrimPrefix(strings.TrimSpace(ch.Username), "@"),
					IsGroup:          true,
					IsBroadcast:      chIsBroadcast,
					CanPost:          channelCanPost(ch),
					ParticipantCount: count,
					PhotoID:          pid,
					PhotoDC:          pdc,
					PhotoKnown:       pknown,
				}
				picked = &p
				isBroadcast = chIsBroadcast
			}
		case *tg.Chat:
			if picked == nil && !ch.Deactivated {
				pid, pdc, pknown := extractChatPhoto(ch.Photo, false)
				p := Peer{
					ExternalChatID: FormatPeerKey("chat", ch.ID),
					PeerType:       "chat",
					PeerID:         ch.ID,
					Title:          strings.TrimSpace(ch.Title),
					IsGroup:        true,
					PhotoID:        pid,
					PhotoDC:        pdc,
					PhotoKnown:     pknown,
				}
				picked = &p
			}
		}
	}
	if picked == nil && fallback != nil {
		cp := *fallback
		return &cp, false
	}
	return picked, isBroadcast
}

func checkedInviteFromChat(cc tg.ChatClass, alreadyJoined bool, _ int) CheckedChatInvite {
	switch ch := cc.(type) {
	case *tg.Channel:
		isBroadcast := ch.Broadcast && !ch.Megagroup
		kind := LinkTargetGroup
		if isBroadcast {
			kind = LinkTargetBroadcast
		}
		cleanUname := strings.TrimPrefix(strings.TrimSpace(ch.Username), "@")
		count, _ := ch.GetParticipantsCount()
		pid, pdc, pknown := extractChatPhoto(ch.Photo, ch.Min)
		peer := Peer{
			ExternalChatID:   FormatPeerKey("channel", ch.ID),
			PeerType:         "channel",
			PeerID:           ch.ID,
			AccessHash:       AccessHash(ch.AccessHash),
			Title:            strings.TrimSpace(ch.Title),
			Username:         cleanUname,
			IsGroup:          true,
			IsBroadcast:      isBroadcast,
			CanPost:          channelCanPost(ch),
			ParticipantCount: count,
			PhotoID:          pid,
			PhotoDC:          pdc,
			PhotoKnown:       pknown,
		}
		return CheckedChatInvite{
			AlreadyJoined: alreadyJoined,
			IsBroadcast:   isBroadcast,
			Peer:          &peer,
			Target: ExternalLinkTarget{
				Kind:             kind,
				Title:            peer.Title,
				Username:         cleanUname,
				ParticipantCount: count,
				Verified:         ch.Verified,
				Scam:             ch.Scam,
				Fake:             ch.Fake,
				RequestNeeded:    ch.JoinRequest,
				AlreadyJoined:    alreadyJoined,
			},
		}
	case *tg.Chat:
		pid, pdc, pknown := extractChatPhoto(ch.Photo, false)
		peer := Peer{
			ExternalChatID: FormatPeerKey("chat", ch.ID),
			PeerType:       "chat",
			PeerID:         ch.ID,
			Title:          strings.TrimSpace(ch.Title),
			IsGroup:        true,
			PhotoID:        pid,
			PhotoDC:        pdc,
			PhotoKnown:     pknown,
		}
		return CheckedChatInvite{
			AlreadyJoined: alreadyJoined,
			Peer:          &peer,
			Target: ExternalLinkTarget{
				Kind:             LinkTargetGroup,
				Title:            peer.Title,
				ParticipantCount: ch.ParticipantsCount,
				AlreadyJoined:    alreadyJoined,
			},
		}
	default:
		return CheckedChatInvite{AlreadyJoined: alreadyJoined}
	}
}

func chatsMapFromSlice(chats []tg.ChatClass) (map[int64]*tg.Chat, map[int64]*tg.Channel) {
	basic := make(map[int64]*tg.Chat, len(chats))
	chans := make(map[int64]*tg.Channel, len(chats))
	for _, cc := range chats {
		switch ch := cc.(type) {
		case *tg.Chat:
			if ch != nil {
				basic[ch.ID] = ch
			}
		case *tg.Channel:
			if ch != nil {
				chans[ch.ID] = ch
			}
		}
	}
	return basic, chans
}

func mapTGExternalLinkError(err error, msg string) error {
	if err == nil {
		return nil
	}
	if tgerr.Is(err,
		"INVITE_HASH_EXPIRED",
		"INVITE_HASH_INVALID",
		"INVITE_HASH_EMPTY",
		"USERNAME_INVALID",
		"USERNAME_NOT_OCCUPIED",
		"CHAT_INVALID",
		"CHANNEL_INVALID",
	) {
		return fmt.Errorf("%w: %w", ErrExternalLinkExpired, err)
	}
	if tgerr.Is(err, "CHANNELS_TOO_MUCH", "USERS_TOO_MUCH", "USER_CHANNELS_TOO_MUCH") {
		return fmt.Errorf("%w: %w", ErrExternalLinkLimitReached, err)
	}
	if tgerr.Is(err, "USER_BANNED_IN_CHANNEL", "CHANNEL_PRIVATE") {
		return fmt.Errorf("%w: %w", ErrExternalLinkForbidden, err)
	}
	return WrapTGError(err, msg)
}

// parseReadHistoryInboxUpdate 将 MTProto UpdateReadHistoryInbox 解析为单聊或普通群的入站已读事件。
func parseReadHistoryInboxUpdate(u *tg.UpdateReadHistoryInbox) (ReadInboxUpdate, bool) {
	if u == nil || u.Peer == nil || u.MaxID <= 0 {
		return ReadInboxUpdate{}, false
	}
	extChatID, peerType, peerID, ok := PeerKeyFromTG(u.Peer)
	if !ok {
		return ReadInboxUpdate{}, false
	}
	scopeKey := "account"
	if peerType == "channel" {
		scopeKey = ChannelScopeKey(peerID)
	}
	return ReadInboxUpdate{
		ExternalChatID: extChatID,
		ScopeKey:       scopeKey,
		MaxID:          u.MaxID,
	}, true
}

// parseReadChannelInboxUpdate 将 MTProto UpdateReadChannelInbox 解析为超级群的入站已读事件。
func parseReadChannelInboxUpdate(u *tg.UpdateReadChannelInbox) (ReadInboxUpdate, bool) {
	if u == nil || u.ChannelID <= 0 || u.MaxID <= 0 {
		return ReadInboxUpdate{}, false
	}
	return ReadInboxUpdate{
		ExternalChatID: FormatPeerKey("channel", u.ChannelID),
		ScopeKey:       ChannelScopeKey(u.ChannelID),
		MaxID:          u.MaxID,
	}, true
}

// parseMuteState 将 MTProto PeerNotifySettings 解析为三态静音覆写值：
// 显式静音或处于有效 mute_until 期内返回 MuteMuted，显式关闭或已取消返回 MuteUnmuted，未覆写时返回 MuteDefault。
func parseMuteState(ns tg.PeerNotifySettings, now time.Time) MuteState {
	if silent, ok := ns.GetSilent(); ok {
		if silent {
			return MuteMuted
		}
		if until, ok := ns.GetMuteUntil(); ok && int64(until) > now.Unix() {
			return MuteMuted
		}
		return MuteUnmuted
	}
	if until, ok := ns.GetMuteUntil(); ok {
		if int64(until) > now.Unix() {
			return MuteMuted
		}
		return MuteUnmuted
	}
	return MuteDefault
}

// parseNotifyUpdate 将 MTProto UpdateNotifySettings 解析为单对话或全局默认静音变更事件。
func parseNotifyUpdate(u *tg.UpdateNotifySettings, now time.Time) (NotifyUpdate, bool) {
	if u == nil || u.Peer == nil {
		return NotifyUpdate{}, false
	}
	state := parseMuteState(u.NotifySettings, now)
	switch p := u.Peer.(type) {
	case *tg.NotifyPeer:
		key, peerType, _, ok := PeerKeyFromTG(p.Peer)
		if !ok {
			return NotifyUpdate{}, false
		}
		return NotifyUpdate{
			Scope:          NotifyScopePeer,
			ExternalChatID: key,
			IsGroup:        peerType == "chat" || peerType == "channel",
			State:          state,
		}, true
	case *tg.NotifyUsers:
		return NotifyUpdate{Scope: NotifyScopeUsers, State: state}, true
	case *tg.NotifyChats:
		return NotifyUpdate{Scope: NotifyScopeChats, State: state}, true
	case *tg.NotifyBroadcasts:
		return NotifyUpdate{Scope: NotifyScopeBroadcasts, State: state}, true
	default:
		return NotifyUpdate{}, false
	}
}

// channelCanPost 判断当前账号在指定超级群或广播频道中是否拥有发帖权限。
func channelCanPost(ch *tg.Channel) bool {
	if ch == nil || ch.Left {
		return false
	}
	rights, hasAdmin := ch.GetAdminRights()
	if ch.Megagroup {
		if banned, ok := ch.GetDefaultBannedRights(); ok && banned.SendMessages {
			return ch.Creator || (hasAdmin && rights.PostMessages)
		}
		return true
	}
	return ch.Creator || (hasAdmin && rights.PostMessages)
}

// extractMessageID 从 MTProto 发送消息返回的 Updates 中提取真实消息编号。
func extractMessageID(u tg.UpdatesClass) int {
	switch v := u.(type) {
	case *tg.UpdateShortSentMessage:
		return v.ID
	case *tg.Updates:
		for _, upd := range v.Updates {
			if id := extractFromUpdate(upd); id > 0 {
				return id
			}
		}
	case *tg.UpdatesCombined:
		for _, upd := range v.Updates {
			if id := extractFromUpdate(upd); id > 0 {
				return id
			}
		}
	}
	return 0
}

// extractFromUpdate 从单条 MTProto Update 中提取消息编号。
func extractFromUpdate(upd tg.UpdateClass) int {
	switch u := upd.(type) {
	case *tg.UpdateMessageID:
		return u.ID
	case *tg.UpdateNewMessage:
		if m, ok := u.Message.(*tg.Message); ok {
			return m.ID
		}
	case *tg.UpdateNewChannelMessage:
		if m, ok := u.Message.(*tg.Message); ok {
			return m.ID
		}
	}
	return 0
}

// extractForwardedMessages 从 MTProto messages.forwardMessages 返回的 Updates 中按源消息顺序提取新消息编号与转发来源元数据。
func extractForwardedMessages(u tg.UpdatesClass, msgIDs []int, randomIDs []int64, dropAuthor bool, selfID int64) []ForwardedMessageInfo {
	var rawUpdates []tg.UpdateClass
	var rawUsers []tg.UserClass
	var rawChats []tg.ChatClass
	switch v := u.(type) {
	case *tg.Updates:
		rawUpdates = v.Updates
		rawUsers = v.Users
		rawChats = v.Chats
	case *tg.UpdatesCombined:
		rawUpdates = v.Updates
		rawUsers = v.Users
		rawChats = v.Chats
	}
	chatsMap, channelsMap := chatsMapFromSlice(rawChats)
	entities := tg.Entities{
		Users:    usersMapFromSlice(rawUsers),
		Chats:    chatsMap,
		Channels: channelsMap,
	}
	idByRand := make(map[int64]int, len(rawUpdates))
	seenNewID := make(map[int]bool, len(rawUpdates))
	var orderedNewIDs []int
	appendNewID := func(id int) {
		if id > 0 && !seenNewID[id] {
			seenNewID[id] = true
			orderedNewIDs = append(orderedNewIDs, id)
		}
	}
	parsedByMsgID := make(map[int]IncomingMessage, len(rawUpdates))
	for _, upd := range rawUpdates {
		switch item := upd.(type) {
		case *tg.UpdateMessageID:
			if item.ID > 0 {
				idByRand[item.RandomID] = item.ID
				appendNewID(item.ID)
			}
		case *tg.UpdateNewMessage:
			if m, ok := item.Message.(*tg.Message); ok && m.ID > 0 {
				appendNewID(m.ID)
				if parsed, ok := parseTGMessage(m, entities, selfID, false, nil); ok {
					parsedByMsgID[m.ID] = parsed
				}
			}
		case *tg.UpdateNewChannelMessage:
			if m, ok := item.Message.(*tg.Message); ok && m.ID > 0 {
				appendNewID(m.ID)
				if parsed, ok := parseTGMessage(m, entities, selfID, false, nil); ok {
					parsedByMsgID[m.ID] = parsed
				}
			}
		}
	}
	out := make([]ForwardedMessageInfo, 0, len(msgIDs))
	now := time.Now().UTC()
	for i, srcID := range msgIDs {
		newID := 0
		if i < len(randomIDs) {
			newID = idByRand[randomIDs[i]]
		}
		if newID == 0 && i < len(orderedNewIDs) {
			newID = orderedNewIDs[i]
		}
		info := ForwardedMessageInfo{
			SourceMessageID: srcID,
			MessageID:       newID,
			CreatedAt:       now,
		}
		if parsed, ok := parsedByMsgID[newID]; ok {
			if !dropAuthor {
				info.ForwardedFrom = parsed.ForwardedFrom
			}
			if !parsed.CreatedAt.IsZero() {
				info.CreatedAt = parsed.CreatedAt
			}
		}
		out = append(out, info)
	}
	return out
}

// extractEditDate 从 MTProto messages.editMessage 返回的 Updates 中提取编辑时间，缺省时回退为当前 UTC 时间。
func extractEditDate(u tg.UpdatesClass) time.Time {
	pick := func(upds []tg.UpdateClass) time.Time {
		for _, upd := range upds {
			switch v := upd.(type) {
			case *tg.UpdateEditMessage:
				if m, ok := v.Message.(*tg.Message); ok && m.EditDate > 0 {
					return time.Unix(int64(m.EditDate), 0).UTC()
				}
			case *tg.UpdateEditChannelMessage:
				if m, ok := v.Message.(*tg.Message); ok && m.EditDate > 0 {
					return time.Unix(int64(m.EditDate), 0).UTC()
				}
			}
		}
		return time.Time{}
	}
	var ts time.Time
	switch v := u.(type) {
	case *tg.Updates:
		ts = pick(v.Updates)
	case *tg.UpdatesCombined:
		ts = pick(v.Updates)
	}
	if ts.IsZero() {
		return time.Now().UTC()
	}
	return ts
}

// parseTGEditEvent 将 MTProto UpdateEditMessage / UpdateEditChannelMessage 中的消息解析为编辑同步事件。
func parseTGEditEvent(mc tg.MessageClass, e tg.Entities) (MessageEditEvent, bool) {
	m, ok := mc.(*tg.Message)
	if !ok || m.ID <= 0 || m.PeerID == nil {
		return MessageEditEvent{}, false
	}
	scopeKey := "account"
	if ch, ok := m.PeerID.(*tg.PeerChannel); ok {
		scopeKey = ChannelScopeKey(ch.ChannelID)
	}
	_, peerType, _, peerOK := PeerKeyFromTG(m.PeerID)
	isGroup := peerOK && (peerType == "chat" || peerType == "channel")
	editedAt := time.Now().UTC()
	if m.EditDate > 0 {
		editedAt = time.Unix(int64(m.EditDate), 0).UTC()
	}
	trimmed := strings.TrimSpace(m.Message)
	mentions := parseTGMessageMentions(m.Message, trimmed, m.Entities, e.Users)
	links := parseTGMessageLinks(m.Message, trimmed, m.Entities)
	return MessageEditEvent{
		ScopeKey:  scopeKey,
		MessageID: m.ID,
		IsGroup:   isGroup,
		Mentioned: isGroup && m.Mentioned && !m.Out,
		Text:      trimmed,
		Mentions:  mentions,
		Links:     links,
		EditedAt:  editedAt,
	}, true
}

// parseTGMessage 将 MTProto 消息对象解析为统一的 IncomingMessage，同时提取对端访问元数据、引用消息、@ 提及、表情回应与媒体信息。
// filterNonChat 为 true 时自动忽略 Bot、Saved Messages、已注销账号与 Telegram 官方系统号（777000）。
// 频道实体缺失时，若传入 resolveChannel 回调则通过已知频道元信息还原广播频道/超级群标记与 access_hash。
func parseTGMessage(
	mc tg.MessageClass,
	e tg.Entities,
	selfID int64,
	filterNonChat bool,
	resolveChannel func(channelID int64) (accessHash int64, isMegagroup bool, known bool),
) (IncomingMessage, bool) {
	m, ok := mc.(*tg.Message)
	if !ok {
		return IncomingMessage{}, false
	}
	text := strings.TrimSpace(m.Message)
	extChatID, peerType, peerID, ok := PeerKeyFromTG(m.PeerID)
	if !ok {
		return IncomingMessage{}, false
	}
	peer := Peer{
		ExternalChatID: extChatID,
		PeerType:       peerType,
		PeerID:         peerID,
		IsGroup:        peerType == "chat" || peerType == "channel",
	}
	noForwards := m.Noforwards
	switch peerType {
	case "user":
		if filterNonChat && (peerID == TelegramServiceUserID || (selfID > 0 && peerID == selfID)) {
			return IncomingMessage{}, false
		}
		if u, ok := e.Users[peerID]; ok && u != nil {
			if filterNonChat && (u.Self || u.Bot || u.Deleted) {
				return IncomingMessage{}, false
			}
			peer.AccessHash = AccessHash(u.AccessHash)
			peer.Title = formatUserName(u)
			peer.Username = u.Username
			peer.PhotoID, peer.PhotoDC, peer.PhotoKnown = extractUserPhoto(u)
		}
	case "chat":
		if ch, ok := e.Chats[peerID]; ok && ch != nil {
			if filterNonChat && (ch.Deactivated || ch.Left) {
				return IncomingMessage{}, false
			}
			if ch.Noforwards {
				noForwards = true
			}
			peer.Title = ch.Title
			peer.PhotoID, peer.PhotoDC, peer.PhotoKnown = extractChatPhoto(ch.Photo, false)
		}
	case "channel":
		if ch, ok := e.Channels[peerID]; ok && ch != nil {
			if filterNonChat && (ch.Left || (!ch.Megagroup && !ch.Broadcast)) {
				return IncomingMessage{}, false
			}
			if ch.Noforwards {
				noForwards = true
			}
			peer.AccessHash = AccessHash(ch.AccessHash)
			peer.Title = ch.Title
			peer.Username = ch.Username
			peer.IsBroadcast = ch.Broadcast && !ch.Megagroup
			peer.CanPost = channelCanPost(ch)
			peer.PhotoID, peer.PhotoDC, peer.PhotoKnown = extractChatPhoto(ch.Photo, ch.Min)
		} else if filterNonChat {
			if resolveChannel != nil {
				if hash, isMega, known := resolveChannel(peerID); known {
					if hash != 0 {
						peer.AccessHash = AccessHash(hash)
					}
					peer.IsBroadcast = !isMega
					break
				}
			}
			// 缺少 Channel 实体且状态表未知时跳过。
			return IncomingMessage{}, false
		}
	}
	media := extractTGMedia(m.Media, peer, m.ID)
	if text == "" && len(media) == 0 {
		return IncomingMessage{}, false
	}
	var senderID, senderName, senderUsername, senderPhotoID string
	var senderAccessHash int64
	var senderPhotoDC int
	var senderPhotoKnown bool
	if m.FromID != nil {
		if k, st, sid, ok := PeerKeyFromTG(m.FromID); ok {
			senderID = k
			senderName = resolveEntityName(st, sid, e)
			switch st {
			case "user":
				if u := e.Users[sid]; u != nil {
					senderUsername = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
					senderAccessHash = u.AccessHash
					senderPhotoID, senderPhotoDC, senderPhotoKnown = extractUserPhoto(u)
				}
			case "chat":
				if ch := e.Chats[sid]; ch != nil {
					senderPhotoID, senderPhotoDC, senderPhotoKnown = extractChatPhoto(ch.Photo, false)
				}
			case "channel":
				if ch := e.Channels[sid]; ch != nil {
					senderPhotoID, senderPhotoDC, senderPhotoKnown = extractChatPhoto(ch.Photo, ch.Min)
				}
			}
		}
	}
	if senderID == "" && peerType == "user" {
		sid := peerID
		if m.Out && selfID > 0 {
			sid = selfID
		}
		senderID = FormatPeerKey("user", sid)
		senderName = resolveEntityName("user", sid, e)
		if u := e.Users[sid]; u != nil {
			senderUsername = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
			senderAccessHash = u.AccessHash
			senderPhotoID, senderPhotoDC, senderPhotoKnown = extractUserPhoto(u)
		}
	}
	if senderID == "" && peerType == "channel" {
		senderID = FormatPeerKey("channel", peerID)
		senderName = peer.Title
		if senderName == "" {
			senderName = resolveEntityName("channel", peerID, e)
		}
		if author, ok := m.GetPostAuthor(); ok && strings.TrimSpace(author) != "" {
			cleanAuthor := strings.TrimSpace(author)
			senderID = senderID + ":author:" + strings.ToLower(cleanAuthor)
			if senderName != "" {
				senderName = senderName + " · " + cleanAuthor
			} else {
				senderName = cleanAuthor
			}
		}
		if ch := e.Channels[peerID]; ch != nil {
			senderPhotoID, senderPhotoDC, senderPhotoKnown = extractChatPhoto(ch.Photo, ch.Min)
		}
	}
	replyToMsgID := 0
	if rh, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && rh != nil {
		// 仅保留同对话内的引用消息；跨频道转发回复（ReplyToPeerID 非空）跳过
		if _, crossChat := rh.GetReplyToPeerID(); !crossChat {
			if rid, hasID := rh.GetReplyToMsgID(); hasID && rid > 0 {
				replyToMsgID = rid
			}
		}
	}
	mentions := parseTGMessageMentions(m.Message, text, m.Entities, e.Users)
	links := parseTGMessageLinks(m.Message, text, m.Entities)
	var reactions []ReactionSnapshot
	if mr, hasReactions := m.GetReactions(); hasReactions {
		reactions = parseTGReactions(mr, e.Users, selfID)
	}
	var editedAt *time.Time
	if m.EditDate > 0 {
		t := time.Unix(int64(m.EditDate), 0).UTC()
		editedAt = &t
	}
	var forwardedFrom *ForwardOrigin
	if fwd, hasFwd := m.GetFwdFrom(); hasFwd {
		forwardedFrom = parseTGForwardOrigin(fwd, e)
	}
	return IncomingMessage{
		ExternalChatID:   extChatID,
		Peer:             peer,
		MessageID:        m.ID,
		SenderID:         senderID,
		SenderName:       senderName,
		SenderUsername:   senderUsername,
		SenderAccessHash: senderAccessHash,
		SenderPhotoID:    senderPhotoID,
		SenderPhotoDC:    senderPhotoDC,
		SenderPhotoKnown: senderPhotoKnown,
		ReplyToMsgID:     replyToMsgID,
		Text:             text,
		Mentions:         mentions,
		Links:            links,
		Reactions:        reactions,
		FromOwner:        m.Out,
		Mentioned:        m.Mentioned,
		ForwardedFrom:    forwardedFrom,
		NoForwards:       noForwards,
		Media:            media,
		CreatedAt:        time.Unix(int64(m.Date), 0).UTC(),
		EditedAt:         editedAt,
	}, true
}

// parseTGForwardOrigin 将 MTProto MessageFwdHeader 解析为统一的转发来源元数据。
func parseTGForwardOrigin(fwd tg.MessageFwdHeader, e tg.Entities) *ForwardOrigin {
	origin := &ForwardOrigin{}
	if fromPeer, ok := fwd.GetFromID(); ok && fromPeer != nil {
		if extID, pt, pid, ok := PeerKeyFromTG(fromPeer); ok {
			origin.FromExternalID = extID
			origin.FromKind = pt
			origin.FromName = resolveEntityName(pt, pid, e)
			switch pt {
			case "user":
				if u := e.Users[pid]; u != nil {
					origin.FromUsername = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
				}
			case "channel":
				if ch := e.Channels[pid]; ch != nil {
					origin.FromUsername = strings.TrimPrefix(strings.TrimSpace(ch.Username), "@")
				}
			}
		}
	} else if fromName, ok := fwd.GetFromName(); ok && strings.TrimSpace(fromName) != "" {
		origin.FromName = strings.TrimSpace(fromName)
		origin.FromKind = "hidden_user"
	}
	if postID, ok := fwd.GetChannelPost(); ok && postID > 0 {
		origin.ChannelPostID = postID
	}
	if author, ok := fwd.GetPostAuthor(); ok && strings.TrimSpace(author) != "" {
		origin.PostAuthor = strings.TrimSpace(author)
	}
	if fwd.Date > 0 {
		t := time.Unix(int64(fwd.Date), 0).UTC()
		origin.OriginalDate = &t
	}
	if origin.FromName == "" {
		switch {
		case origin.FromUsername != "":
			origin.FromName = "@" + origin.FromUsername
		case origin.PostAuthor != "":
			origin.FromName = origin.PostAuthor
		case origin.FromExternalID != "":
			origin.FromName = origin.FromExternalID
		default:
			return nil
		}
	}
	return origin
}

func buildTGInputEntities(entities []OutgoingEntity) []tg.MessageEntityClass {
	if len(entities) == 0 {
		return nil
	}
	var out []tg.MessageEntityClass
	for _, ent := range entities {
		if ent.Length <= 0 || ent.Offset < 0 {
			continue
		}
		if ent.Type == "mention_name" && ent.UserID > 0 && ent.AccessHash != 0 {
			out = append(out, &tg.InputMessageEntityMentionName{
				Offset: ent.Offset,
				Length: ent.Length,
				UserID: &tg.InputUser{
					UserID:     ent.UserID,
					AccessHash: ent.AccessHash,
				},
			})
		}
	}
	return out
}

func parseTGMessageMentions(raw, trimmed string, entities []tg.MessageEntityClass, users map[int64]*tg.User) []Mention {
	if len(entities) == 0 || trimmed == "" {
		return nil
	}
	trimmedLen := utf16Len(trimmed)
	leadTrim := len(raw) - len(strings.TrimLeftFunc(raw, unicode.IsSpace))
	leadU16 := utf16Len(raw[:leadTrim])
	byUsername := map[string]*tg.User{}
	for _, u := range users {
		if u != nil && u.Username != "" {
			byUsername[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(u.Username), "@"))] = u
		}
	}
	var out []Mention
	for _, ent := range entities {
		switch v := ent.(type) {
		case *tg.MessageEntityMention:
			adjOff := v.Offset - leadU16
			if adjOff < 0 || v.Length <= 0 || adjOff+v.Length > trimmedLen {
				continue
			}
			frag := utf16Slice(trimmed, adjOff, v.Length)
			uname := strings.TrimPrefix(strings.TrimSpace(frag), "@")
			if uname == "" {
				continue
			}
			m := Mention{
				ActorType: "external_user",
				Username:  uname,
				Name:      uname,
				Offset:    adjOff,
				Length:    v.Length,
			}
			if u := byUsername[strings.ToLower(uname)]; u != nil {
				m.ExternalID = FormatPeerKey("user", u.ID)
				m.Name = formatUserName(u)
			}
			out = append(out, m)
		case *tg.MessageEntityMentionName:
			adjOff := v.Offset - leadU16
			if adjOff < 0 || v.Length <= 0 || adjOff+v.Length > trimmedLen {
				continue
			}
			frag := strings.TrimPrefix(strings.TrimSpace(utf16Slice(trimmed, adjOff, v.Length)), "@")
			m := Mention{
				ActorType:  "external_user",
				ExternalID: FormatPeerKey("user", v.UserID),
				Name:       frag,
				Offset:     adjOff,
				Length:     v.Length,
			}
			if u := users[v.UserID]; u != nil {
				m.Username = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
				if n := formatUserName(u); n != "" {
					m.Name = n
				}
			}
			out = append(out, m)
		}
	}
	return out
}

func parseTGMessageLinks(raw, trimmed string, entities []tg.MessageEntityClass) []Link {
	if len(entities) == 0 || trimmed == "" {
		return nil
	}
	trimmedLen := utf16Len(trimmed)
	leadTrim := len(raw) - len(strings.TrimLeftFunc(raw, unicode.IsSpace))
	leadU16 := utf16Len(raw[:leadTrim])

	type span struct{ start, end int }
	var occupied []span
	overlaps := func(s, e int) bool {
		for _, r := range occupied {
			if s < r.end && e > r.start {
				return true
			}
		}
		return false
	}

	var out []Link
	for _, ent := range entities {
		var off, length int
		var rawURL string
		switch v := ent.(type) {
		case *tg.MessageEntityURL:
			off, length = v.Offset, v.Length
		case *tg.MessageEntityTextURL:
			off, length, rawURL = v.Offset, v.Length, v.URL
		default:
			continue
		}
		adjOff := off - leadU16
		if adjOff < 0 || length <= 0 || adjOff+length > trimmedLen || overlaps(adjOff, adjOff+length) {
			continue
		}
		if rawURL == "" {
			rawURL = utf16Slice(trimmed, adjOff, length)
		}
		normalized, ok := normalizeAllowedLinkURL(rawURL)
		if !ok {
			continue
		}
		occupied = append(occupied, span{adjOff, adjOff + length})
		out = append(out, Link{
			URL:    normalized,
			Offset: adjOff,
			Length: length,
		})
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b Link) int {
		return a.Offset - b.Offset
	})
	return out
}

func normalizeAllowedLinkURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	if !strings.Contains(s, "://") {
		if colon := strings.IndexByte(s, ':'); colon >= 0 {
			slash := strings.IndexByte(s, '/')
			if slash < 0 || colon < slash {
				return "", false
			}
		}
		s = "https://" + s
		lower = "https://" + lower
	}
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "tg://") {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" {
		return "", false
	}
	return s, true
}

func parseTGReactions(mr tg.MessageReactions, users map[int64]*tg.User, selfID int64) []ReactionSnapshot {
	if len(mr.Results) == 0 {
		return nil
	}
	recentByEmoji := map[string][]ReactionActor{}
	for _, rr := range mr.RecentReactions {
		emoji, _, ok := extractTGEmoji(rr.Reaction)
		if !ok {
			continue
		}
		extID, pt, pid, ok := PeerKeyFromTG(rr.PeerID)
		if !ok {
			continue
		}
		actor := ReactionActor{
			ExternalID: extID,
			IsSelf:     rr.My || (pt == "user" && selfID > 0 && pid == selfID),
		}
		if pt == "user" && users != nil {
			if u := users[pid]; u != nil {
				actor.Name = formatUserName(u)
				actor.Username = strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
				actor.AccessHash = u.AccessHash
				actor.PhotoID, actor.PhotoDC, actor.PhotoKnown = extractUserPhoto(u)
			}
		}
		recentByEmoji[emoji] = append(recentByEmoji[emoji], actor)
	}
	out := make([]ReactionSnapshot, 0, len(mr.Results))
	for _, rc := range mr.Results {
		emoji, display, ok := extractTGEmoji(rc.Reaction)
		if !ok || rc.Count <= 0 {
			continue
		}
		order, chosen := rc.GetChosenOrder()
		var chosenOrder *int
		if chosen {
			o := order
			chosenOrder = &o
		}
		out = append(out, ReactionSnapshot{
			Emoji:            emoji,
			Display:          display,
			Count:            rc.Count,
			ReactedByChannel: chosen,
			ChosenOrder:      chosenOrder,
			RecentActors:     recentByEmoji[emoji],
		})
	}
	return out
}

func extractTGEmoji(rc tg.ReactionClass) (string, string, bool) {
	switch r := rc.(type) {
	case *tg.ReactionEmoji:
		if r != nil {
			if c := CanonicalReactionEmoji(r.Emoticon); c != "" {
				return c, "", true
			}
		}
	case *tg.ReactionCustomEmoji:
		if r != nil && r.DocumentID != 0 {
			return ReactionCustomPrefix + strconv.FormatInt(r.DocumentID, 10), "✨", true
		}
	case *tg.ReactionPaid:
		if r != nil {
			return ReactionPaidKey, "⭐", true
		}
	}
	return "", "", false
}

func extractReactionsFromUpdates(upd tg.UpdatesClass, msgID int, selfID int64) ([]ReactionSnapshot, bool, bool) {
	var upds []tg.UpdateClass
	var users []tg.UserClass
	switch v := upd.(type) {
	case *tg.Updates:
		upds = v.Updates
		users = v.Users
	case *tg.UpdatesCombined:
		upds = v.Updates
		users = v.Users
	default:
		return nil, false, false
	}
	usersByID := usersMapFromSlice(users)
	for _, u := range upds {
		switch ev := u.(type) {
		case *tg.UpdateMessageReactions:
			if ev.MsgID == msgID {
				return parseTGReactions(ev.Reactions, usersByID, selfID), ev.Reactions.Min, true
			}
		case *tg.UpdateEditMessage:
			if m, ok := ev.Message.(*tg.Message); ok && m.ID == msgID {
				mr, _ := m.GetReactions()
				return parseTGReactions(mr, usersByID, selfID), mr.Min, true
			}
		case *tg.UpdateEditChannelMessage:
			if m, ok := ev.Message.(*tg.Message); ok && m.ID == msgID {
				mr, _ := m.GetReactions()
				return parseTGReactions(mr, usersByID, selfID), mr.Min, true
			}
		}
	}
	return nil, false, false
}

// extractAllReactionsFromUpdates 从 MTProto Updates 响应中批量提取每条消息的最新表情回应快照。
func extractAllReactionsFromUpdates(upd tg.UpdatesClass, selfID int64) map[int][]ReactionSnapshot {
	out := map[int][]ReactionSnapshot{}
	var upds []tg.UpdateClass
	var users []tg.UserClass
	switch v := upd.(type) {
	case *tg.Updates:
		upds = v.Updates
		users = v.Users
	case *tg.UpdatesCombined:
		upds = v.Updates
		users = v.Users
	default:
		return out
	}
	usersByID := usersMapFromSlice(users)
	for _, u := range upds {
		switch ev := u.(type) {
		case *tg.UpdateMessageReactions:
			if ev.MsgID > 0 {
				out[ev.MsgID] = parseTGReactions(ev.Reactions, usersByID, selfID)
			}
		case *tg.UpdateEditMessage:
			if m, ok := ev.Message.(*tg.Message); ok && m.ID > 0 {
				mr, _ := m.GetReactions()
				out[m.ID] = parseTGReactions(mr, usersByID, selfID)
			}
		case *tg.UpdateEditChannelMessage:
			if m, ok := ev.Message.(*tg.Message); ok && m.ID > 0 {
				mr, _ := m.GetReactions()
				out[m.ID] = parseTGReactions(mr, usersByID, selfID)
			}
		}
	}
	return out
}

func usersMapFromSlice(users []tg.UserClass) map[int64]*tg.User {
	out := make(map[int64]*tg.User, len(users))
	for _, uc := range users {
		if u, ok := uc.(*tg.User); ok && u != nil {
			out[u.ID] = u
		}
	}
	return out
}

func channelParticipantUserID(p tg.ChannelParticipantClass) (int64, bool) {
	uid, _, _, ok := channelParticipantInfo(p)
	return uid, ok
}

func channelParticipantInfo(p tg.ChannelParticipantClass) (int64, GroupMemberRole, string, bool) {
	switch v := p.(type) {
	case *tg.ChannelParticipant:
		return v.UserID, GroupRoleMember, v.Rank, true
	case *tg.ChannelParticipantSelf:
		return v.UserID, GroupRoleMember, v.Rank, true
	case *tg.ChannelParticipantCreator:
		return v.UserID, GroupRoleOwner, v.Rank, true
	case *tg.ChannelParticipantAdmin:
		return v.UserID, GroupRoleAdmin, v.Rank, true
	default:
		return 0, "", "", false
	}
}

func chatParticipantInfo(p tg.ChatParticipantClass) (int64, GroupMemberRole, string, bool) {
	switch v := p.(type) {
	case *tg.ChatParticipant:
		return v.UserID, GroupRoleMember, v.Rank, true
	case *tg.ChatParticipantCreator:
		return v.UserID, GroupRoleOwner, v.Rank, true
	case *tg.ChatParticipantAdmin:
		return v.UserID, GroupRoleAdmin, v.Rank, true
	default:
		return 0, "", "", false
	}
}

func primaryUsernameOf(u *tg.User) string {
	if u == nil {
		return ""
	}
	if uname := strings.TrimPrefix(strings.TrimSpace(u.Username), "@"); uname != "" {
		return uname
	}
	for _, un := range u.Usernames {
		if un.Active {
			if uname := strings.TrimPrefix(strings.TrimSpace(un.Username), "@"); uname != "" {
				return uname
			}
		}
	}
	return ""
}

func externalMemberPriority(m ExternalMemberSummary) int {
	switch {
	case m.Role == GroupRoleOwner:
		return 0
	case m.Role == GroupRoleAdmin:
		return 1
	case !m.IsBot:
		return 2
	default:
		return 3
	}
}

func sortExternalMembers(items []ExternalMemberSummary) {
	slices.SortStableFunc(items, func(a, b ExternalMemberSummary) int {
		pa, pb := externalMemberPriority(a), externalMemberPriority(b)
		if pa != pb {
			return pa - pb
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
}

func parseChatAvailableReactions(avail tg.ChatReactionsClass) *GroupReactionsMeta {
	switch v := avail.(type) {
	case *tg.ChatReactionsNone:
		return &GroupReactionsMeta{Disabled: true}
	case *tg.ChatReactionsSome:
		var list []string
		for _, rc := range v.Reactions {
			if emoji, _, ok := extractTGEmoji(rc); ok &&
				emoji != ReactionPaidKey &&
				!strings.HasPrefix(emoji, ReactionCustomPrefix) {
				list = append(list, emoji)
			}
		}
		return &GroupReactionsMeta{Available: list}
	case *tg.ChatReactionsAll:
		return &GroupReactionsMeta{}
	default:
		return nil
	}
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

func utf16Slice(s string, offset, length int) string {
	if offset < 0 || length <= 0 {
		return ""
	}
	endTarget := offset + length
	pos := 0
	startByte, endByte := -1, -1
	for i, r := range s {
		if pos == offset && startByte < 0 {
			startByte = i
		}
		pos += utf16.RuneLen(r)
		if pos >= endTarget && startByte >= 0 {
			endByte = i + len(string(r))
			break
		}
	}
	if startByte < 0 {
		return ""
	}
	if endByte < 0 {
		endByte = len(s)
	}
	return s[startByte:endByte]
}

func mapTGReactionError(err error, msg string) error {
	if err == nil {
		return nil
	}
	if tgerr.Is(err, "REACTION_INVALID") {
		return fmt.Errorf("%w: %w", ErrReactionInvalid, err)
	}
	if tgerr.Is(err, "REACTIONS_TOO_MANY", "PREMIUM_ACCOUNT_REQUIRED") {
		return fmt.Errorf("%w: %w", ErrReactionsTooMany, err)
	}
	if tgerr.Is(err, "CHAT_WRITE_FORBIDDEN", "MESSAGE_ID_INVALID", "MSG_ID_INVALID", "CHAT_ADMIN_REQUIRED") {
		return fmt.Errorf("%w: %w", ErrReactionForbidden, err)
	}
	return WrapTGError(err, msg)
}

// extractTGMedia 从 MTProto MessageMediaClass 中解析照片或文档附件的元数据与下载引用，并记录来源对话和消息 ID 以便 file_reference 过期时刷新。
func extractTGMedia(mc tg.MessageMediaClass, peer Peer, msgID int) []IncomingMedia {
	if mc == nil {
		return nil
	}
	switch m := mc.(type) {
	case *tg.MessageMediaPhoto:
		p, ok := m.Photo.(*tg.Photo)
		if !ok || p == nil {
			return nil
		}
		var bestType string
		var bestW, bestH int
		var bestSize int64
		for _, sz := range p.Sizes {
			switch s := sz.(type) {
			case *tg.PhotoSize:
				if s.W*s.H >= bestW*bestH {
					bestType, bestW, bestH, bestSize = s.Type, s.W, s.H, int64(s.Size)
				}
			case *tg.PhotoSizeProgressive:
				if s.W*s.H >= bestW*bestH {
					bestType, bestW, bestH = s.Type, s.W, s.H
					if len(s.Sizes) > 0 {
						bestSize = int64(s.Sizes[len(s.Sizes)-1])
					}
				}
			}
		}
		if bestType == "" {
			return nil
		}
		filename := fmt.Sprintf("photo_%d.jpg", p.ID)
		ref := encodeMediaRef(mediaRef{
			Kind:           "photo",
			ID:             p.ID,
			AccessHash:     p.AccessHash,
			FileRef:        p.FileReference,
			ThumbSize:      bestType,
			Filename:       filename,
			ContentType:    "image/jpeg",
			Size:           bestSize,
			PeerType:       peer.PeerType,
			PeerID:         peer.PeerID,
			PeerAccessHash: int64(peer.AccessHash),
			MessageID:      msgID,
		})
		return []IncomingMedia{{
			Kind:        AttachmentImage,
			Filename:    filename,
			ContentType: "image/jpeg",
			Size:        bestSize,
			Width:       bestW,
			Height:      bestH,
			SourceRef:   ref,
			AutoFetch:   true,
		}}
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil
		}
		mime := strings.TrimSpace(doc.MimeType)
		if mime == "" {
			mime = "application/octet-stream"
		}
		var filename string
		var width, height, durationMs int
		var isVoice bool
		kind := AttachmentFile
		if strings.HasPrefix(mime, "image/") {
			kind = AttachmentImage
		} else if strings.HasPrefix(mime, "video/") || m.Video {
			kind = AttachmentVideo
		} else if strings.HasPrefix(mime, "audio/") || m.Voice {
			kind = AttachmentAudio
			isVoice = m.Voice
		}
		for _, attr := range doc.Attributes {
			switch a := attr.(type) {
			case *tg.DocumentAttributeFilename:
				filename = strings.TrimSpace(a.FileName)
			case *tg.DocumentAttributeImageSize:
				width, height = a.W, a.H
			case *tg.DocumentAttributeVideo:
				kind = AttachmentVideo
				width, height = a.W, a.H
				durationMs = int(a.Duration * 1000)
			case *tg.DocumentAttributeAudio:
				kind = AttachmentAudio
				durationMs = a.Duration * 1000
				if a.Voice {
					isVoice = true
				}
			}
		}
		if filename == "" {
			filename = fmt.Sprintf("document_%d", doc.ID)
		}
		ref := encodeMediaRef(mediaRef{
			Kind:           "doc",
			ID:             doc.ID,
			AccessHash:     doc.AccessHash,
			FileRef:        doc.FileReference,
			Filename:       filename,
			ContentType:    mime,
			Size:           doc.Size,
			PeerType:       peer.PeerType,
			PeerID:         peer.PeerID,
			PeerAccessHash: int64(peer.AccessHash),
			MessageID:      msgID,
		})
		// 提取视频/文档的清晰封面缩略图引用（几 KB JPEG），供界面在未拉取大文件前直接展示封面
		var thumbRef string
		if thumbType, thumbSize := pickBestThumb(doc.Thumbs); thumbType != "" {
			thumbRef = encodeMediaRef(mediaRef{
				Kind:           "doc",
				ID:             doc.ID,
				AccessHash:     doc.AccessHash,
				FileRef:        doc.FileReference,
				ThumbSize:      thumbType,
				Filename:       fmt.Sprintf("thumb_%d.jpg", doc.ID),
				ContentType:    "image/jpeg",
				Size:           thumbSize,
				PeerType:       peer.PeerType,
				PeerID:         peer.PeerID,
				PeerAccessHash: int64(peer.AccessHash),
				MessageID:      msgID,
			})
		}
		// 图片、语音与 5 MiB 以内小文件自动拉取；视频与大文件保持 remote 按需点击拉取
		defaultAudioLimit := DefaultAutoFetchAudioMaxBytes
		autoFetch := kind == AttachmentImage ||
			(kind == AttachmentAudio && doc.Size <= defaultAudioLimit) ||
			(kind == AttachmentFile && doc.Size > 0 && doc.Size <= 5*1024*1024)
		return []IncomingMedia{{
			Kind:           kind,
			Filename:       filename,
			ContentType:    mime,
			Size:           doc.Size,
			Width:          width,
			Height:         height,
			DurationMs:     durationMs,
			IsVoice:        isVoice,
			SourceRef:      ref,
			ThumbSourceRef: thumbRef,
			AutoFetch:      autoFetch,
		}}
	default:
		return nil
	}
}

// pickBestThumb 从 MTProto 缩略图列表中挑选像素面积最大的清晰静态封面（PhotoSize 或 PhotoSizeProgressive）。
func pickBestThumb(thumbs []tg.PhotoSizeClass) (sizeType string, byteSize int64) {
	var bestArea int
	for _, sz := range thumbs {
		switch s := sz.(type) {
		case *tg.PhotoSize:
			if s.Type != "" && s.W*s.H >= bestArea {
				sizeType, byteSize, bestArea = s.Type, int64(s.Size), s.W*s.H
			}
		case *tg.PhotoSizeProgressive:
			if s.Type != "" && s.W*s.H >= bestArea {
				sizeType, bestArea = s.Type, s.W*s.H
				if len(s.Sizes) > 0 {
					byteSize = int64(s.Sizes[len(s.Sizes)-1])
				}
			}
		}
	}
	return sizeType, byteSize
}

func resolveEntityName(peerType string, id int64, e tg.Entities) string {
	switch peerType {
	case "user":
		if u, ok := e.Users[id]; ok {
			return formatUserName(u)
		}
	case "chat":
		if c, ok := e.Chats[id]; ok {
			return c.Title
		}
	case "channel":
		if c, ok := e.Channels[id]; ok {
			return c.Title
		}
	}
	return ""
}

func formatUserName(u *tg.User) string {
	name := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return "Telegram User"
}

// extractUserPhoto 从 MTProto 用户对象读取头像标识与数据中心编号，并对 min 实体做保护判断。
func extractUserPhoto(u *tg.User) (photoID string, dcID int, known bool) {
	if u == nil {
		return "", 0, false
	}
	if p, ok := u.Photo.(*tg.UserProfilePhoto); ok && p != nil && p.PhotoID != 0 {
		return strconv.FormatInt(p.PhotoID, 10), p.DCID, true
	}
	if u.Min && !u.ApplyMinPhoto {
		return "", 0, false
	}
	return "", 0, true
}

// extractChatPhoto 从 MTProto 群聊或频道头像字段读取照片标识与数据中心编号，并对 min 实体做保护判断。
func extractChatPhoto(photo tg.ChatPhotoClass, isMin bool) (photoID string, dcID int, known bool) {
	if p, ok := photo.(*tg.ChatPhoto); ok && p != nil && p.PhotoID != 0 {
		return strconv.FormatInt(p.PhotoID, 10), p.DCID, true
	}
	if isMin {
		return "", 0, false
	}
	return "", 0, true
}

func randomInt64() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]))
}

// deterministicRandomID 为同一个时间线消息片段生成确定的 MTProto random_id，确保跨重试发送幂等去重。
func deterministicRandomID(itemID string, partIdx int) int64 {
	if strings.TrimSpace(itemID) == "" {
		return randomInt64()
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", itemID, partIdx)))
	v := int64(binary.LittleEndian.Uint64(sum[:8]))
	if v == 0 {
		return 1
	}
	return v
}

// ExtractMedia 从 MTProto MessageMediaClass 提取入站媒体附件元数据与下载引用。
func ExtractMedia(mc tg.MessageMediaClass, peer Peer, msgID int) []IncomingMedia {
	return extractTGMedia(mc, peer, msgID)
}

// MediaRef 是序列化的 MTProto 远端媒体定位引用，用于跨进程或按需下载及 file_reference 刷新。
type MediaRef = mediaRef

// EncodeMediaRef 将媒体定位引用编码为字符串。
func EncodeMediaRef(r MediaRef) string { return encodeMediaRef(r) }

// DecodeMediaRef 从字符串还原媒体定位引用。
func DecodeMediaRef(raw string) (MediaRef, error) { return decodeMediaRef(raw) }

// BuildInputEntities 将出站 OutgoingEntity 列表转换为 MTProto tg.MessageEntityClass 切片。
func BuildInputEntities(entities []OutgoingEntity) []tg.MessageEntityClass {
	return buildTGInputEntities(entities)
}

// ParseMessageMentions 从 MTProto 消息实体提取结构化 @ 提及区间。
func ParseMessageMentions(raw, trimmed string, entities []tg.MessageEntityClass, users map[int64]*tg.User) []Mention {
	return parseTGMessageMentions(raw, trimmed, entities, users)
}

// ParseMessageLinks 从 MTProto 消息实体提取结构化链接区间。
func ParseMessageLinks(raw, trimmed string, entities []tg.MessageEntityClass) []Link {
	return parseTGMessageLinks(raw, trimmed, entities)
}

// ParseReactions 解析 MTProto 消息表情回应统计与近期回应用户。
func ParseReactions(mr tg.MessageReactions, users map[int64]*tg.User, selfID int64) []ReactionSnapshot {
	return parseTGReactions(mr, users, selfID)
}

// ParseForwardOrigin 解析 MTProto 转发消息来源元数据。
func ParseForwardOrigin(fwd tg.MessageFwdHeader, e tg.Entities) *ForwardOrigin {
	return parseTGForwardOrigin(fwd, e)
}

// ParseGroupBotCommands 从 MTProto 完整群信息中提取群内机器人斜杠命令列表。
func ParseGroupBotCommands(full *tg.MessagesChatFull) []BotCommand {
	return parseGroupBotCommands(full)
}

// ParseIncomingMessage 将单条 MTProto 消息及实体上下文解析为结构化的 IncomingMessage。
func ParseIncomingMessage(mc tg.MessageClass, e tg.Entities, selfID int64, strictGroup bool, resolveChannel func(channelID int64) (accessHash int64, isMegagroup bool, known bool)) (IncomingMessage, bool) {
	return parseTGMessage(mc, e, selfID, strictGroup, resolveChannel)
}

// NewLiveClientFromAPI 使用指定的 tg.Client 构造 LiveClient，便于自定义 RPC 调用器或单元测试驱动 MTProto 逻辑。
func NewLiveClientFromAPI(api *tg.Client, selfID int64) LiveClient {
	return &gotdLiveClient{
		api:                    api,
		selfID:                 selfID,
		avatarMaxBytes:         DefaultAvatarMaxBytes,
		autoFetchAudioMaxBytes: DefaultAutoFetchAudioMaxBytes,
	}
}

// DeterministicRandomID 基于消息标识与分片序号生成确定性的 MTProto 64 位幂等随机 ID。
func DeterministicRandomID(itemID string, partIdx int) int64 {
	return deterministicRandomID(itemID, partIdx)
}

// ExtractUserPhoto 提取 Telegram 用户的远端头像标识、DC 编号与是否已确认头像状态。
func ExtractUserPhoto(u *tg.User) (photoID string, dcID int, known bool) {
	return extractUserPhoto(u)
}

// ExtractChatPhoto 提取 Telegram 群聊/频道的远端头像标识、DC 编号与是否已确认头像状态。
func ExtractChatPhoto(photo tg.ChatPhotoClass, isMin bool) (photoID string, dcID int, known bool) {
	return extractChatPhoto(photo, isMin)
}

// ExtractForwardedMessages 从 messages.forwardMessages 返回的 Updates 中提取已转发消息元数据列表。
func ExtractForwardedMessages(u tg.UpdatesClass, msgIDs []int, randomIDs []int64, dropAuthor bool, selfID int64) []ForwardedMessageInfo {
	return extractForwardedMessages(u, msgIDs, randomIDs, dropAuthor, selfID)
}

// ParallelDownloadMinSize 是启用多线程并行分块媒体下载的文件体积下限。
const ParallelDownloadMinSize = parallelDownloadMinSize

// ParseMuteState 解析 MTProto 对话通知设置相对于当前时刻的三态静音覆写状态。
func ParseMuteState(ns tg.PeerNotifySettings, now time.Time) MuteState {
	return parseMuteState(ns, now)
}

// ParseNotifyUpdate 解析 MTProto UpdateNotifySettings 实时静音设置变更事件。
func ParseNotifyUpdate(u *tg.UpdateNotifySettings, now time.Time) (NotifyUpdate, bool) {
	return parseNotifyUpdate(u, now)
}

// ParseEditEvent 解析 MTProto 消息编辑事件。
func ParseEditEvent(mc tg.MessageClass, e tg.Entities) (MessageEditEvent, bool) {
	return parseTGEditEvent(mc, e)
}

// ParseReadHistoryInboxUpdate 解析单聊或普通群入站已读水位变更事件。
func ParseReadHistoryInboxUpdate(u *tg.UpdateReadHistoryInbox) (ReadInboxUpdate, bool) {
	return parseReadHistoryInboxUpdate(u)
}

// ParseReadChannelInboxUpdate 解析超级群或频道入站已读水位变更事件。
func ParseReadChannelInboxUpdate(u *tg.UpdateReadChannelInbox) (ReadInboxUpdate, bool) {
	return parseReadChannelInboxUpdate(u)
}
