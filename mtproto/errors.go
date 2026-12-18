// Package mtproto 提供基于纯 Go github.com/gotd/td 的 Telegram 个人号 MTProto 运行时，
// 包含交互式登录驱动（扫码、手机号验证码与 2FA）、长连接实时事件监听、对话分页、历史拉取、
// 流式媒体下载与引用自动刷新、消息收发/编辑/删除/转发、表情回应、群成员查询及链接解析能力。
package mtproto

import (
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/tgerr"
)

var (
	// ErrNotConnected 表示 Telegram 个人号当前未连接或授权已失效，需要重新登录。
	ErrNotConnected = errors.New("mtproto: account not connected or authorization revoked")
	// ErrLoginFailed 表示 Telegram 交互式登录验证失败（验证码错误、密码错误或连接中断）。
	ErrLoginFailed = errors.New("mtproto: login verification failed")
	// ErrMediaTooLarge 表示远端媒体超出允许下载的字节上限。
	ErrMediaTooLarge = errors.New("mtproto: media exceeds maximum allowed size")
	// ErrMediaUnavailable 表示远端媒体已失效、被删除或缺少有效引用。
	ErrMediaUnavailable = errors.New("mtproto: media unavailable")
	// ErrEditExpired 表示远端消息已超过允许编辑的时间窗口。
	ErrEditExpired = errors.New("mtproto: message edit window expired")
	// ErrEditForbidden 表示远端拒绝编辑该消息。
	ErrEditForbidden = errors.New("mtproto: message edit forbidden")
	// ErrDeleteForbidden 表示远端拒绝删除该消息。
	ErrDeleteForbidden = errors.New("mtproto: message delete forbidden")
	// ErrForwardForbidden 表示远端禁止转发该消息或禁止向目标会话发送转发消息。
	ErrForwardForbidden = errors.New("mtproto: message forward forbidden")
	// ErrForwardMessageNotFound 表示待转发的源消息在远端不存在或已失效。
	ErrForwardMessageNotFound = errors.New("mtproto: forward source message not found")
	// ErrReactionForbidden 表示远端禁止在该会话或消息上发送表情回应。
	ErrReactionForbidden = errors.New("mtproto: reaction forbidden")
	// ErrReactionInvalid 表示远端不支持或不允许该表情符号回应。
	ErrReactionInvalid = errors.New("mtproto: reaction invalid")
	// ErrReactionsTooMany 表示消息或当前账号的表情回应数量达到平台上限。
	ErrReactionsTooMany = errors.New("mtproto: too many reactions")
	// ErrExternalMemberNotFound 表示指定的外部群成员在远端不存在或无法解析。
	ErrExternalMemberNotFound = errors.New("mtproto: external member not found")
	// ErrExternalLinkExpired 表示群邀请链接或外部用户名已过期、失效或不存在。
	ErrExternalLinkExpired = errors.New("mtproto: external link expired or invalid")
	// ErrExternalLinkLimitReached 表示账号加入的群组数量或群成员数已达上限。
	ErrExternalLinkLimitReached = errors.New("mtproto: external link join limit reached")
	// ErrExternalLinkForbidden 表示账号被群组封禁或无权限加入目标群聊。
	ErrExternalLinkForbidden = errors.New("mtproto: external link join forbidden")
	// ErrExternalLinkUnsupported 表示该外部链接或目标对象类型不受支持。
	ErrExternalLinkUnsupported = errors.New("mtproto: external link unsupported")
)

// FloodWaitError 表示触发 Telegram 限流，调用方应在 RetryAfter 之后再重试。
type FloodWaitError struct {
	Err        error
	RetryAfter time.Duration
}

// Error 返回底层错误描述。
func (e *FloodWaitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("mtproto: flood wait %s", e.RetryAfter)
	}
	return e.Err.Error()
}

// Unwrap 返回被包装的原始错误，保留 tgerr.Error 识别能力。
func (e *FloodWaitError) Unwrap() error { return e.Err }

// PermanentError 表示远端永久业务拒绝（例如拉黑、无权限或消息过长），重试无意义。
type PermanentError struct {
	Err error
}

// Error 返回底层错误描述。
func (e *PermanentError) Error() string {
	if e.Err == nil {
		return "mtproto: permanent error"
	}
	return e.Err.Error()
}

// Unwrap 返回被包装的原始错误，保留 tgerr.Error 识别能力。
func (e *PermanentError) Unwrap() error { return e.Err }

// RetryAfter 检查 err 链中是否包含限流等待错误，并返回建议重试时长。
func RetryAfter(err error) (time.Duration, bool) {
	var fw *FloodWaitError
	if errors.As(err, &fw) && fw.RetryAfter > 0 {
		return fw.RetryAfter, true
	}
	return 0, false
}

// IsPermanent 报告 err 链中是否包含不可通过重试恢复的永久业务错误。
func IsPermanent(err error) bool {
	var pe *PermanentError
	return errors.As(err, &pe)
}

// IsAuthRevokedError 判断 MTProto 错误是否属于会话撤销、注销或封号，无法通过重连恢复。
func IsAuthRevokedError(err error) bool {
	return tgerr.Is(err,
		"AUTH_KEY_UNREGISTERED",
		"AUTH_KEY_INVALID",
		"USER_DEACTIVATED",
		"USER_DEACTIVATED_BAN",
		"SESSION_REVOKED",
		"SESSION_EXPIRED",
		"UNAUTHORIZED",
	)
}

// WrapTGError 将 MTProto RPC 错误按语义分类为鉴权失效、限流等待、永久业务拒绝或可退避重试的临时错误。
func WrapTGError(err error, msg string) error {
	if err == nil {
		return nil
	}
	wrapped := fmt.Errorf("%s: %w", msg, err)
	if IsAuthRevokedError(err) {
		return fmt.Errorf("%w: %w", ErrNotConnected, wrapped)
	}
	if rpcErr, ok := tgerr.As(err); ok {
		switch rpcErr.Type {
		case "FLOOD_WAIT", "FLOOD_PREMIUM_WAIT", "SLOWMODE_WAIT":
			wait := time.Duration(rpcErr.Argument) * time.Second
			if wait <= 0 {
				wait = 5 * time.Second
			}
			return &FloodWaitError{Err: wrapped, RetryAfter: wait}
		case "PEER_ID_INVALID",
			"USER_IS_BLOCKED",
			"INPUT_USER_DEACTIVATED",
			"CHAT_WRITE_FORBIDDEN",
			"CHANNEL_PRIVATE",
			"USER_BANNED_IN_CHANNEL",
			"PEER_FLOOD",
			"CHAT_RESTRICTED",
			"MESSAGE_TOO_LONG",
			"USER_PRIVACY_RESTRICTED",
			"CHAT_ADMIN_REQUIRED",
			"PHOTO_SAVE_FILE_INVALID",
			"PHOTO_INVALID_DIMENSIONS",
			"PHOTO_EXT_INVALID",
			"IMAGE_PROCESS_FAILED",
			"MEDIA_INVALID",
			"MEDIA_CAPTION_TOO_LONG":
			return &PermanentError{Err: wrapped}
		}
	}
	return wrapped
}
