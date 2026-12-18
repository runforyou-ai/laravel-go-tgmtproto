package tgmtproto

import (
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/tgerr"

	"github.com/runforyou-ai/laravel-go-tgmtproto/mtproto"
)

// RPCError 是可跨进程总线序列化透传的 MTProto 错误载荷，保留语义错误码、tgerr.Error、限流时长与永久失败标记。
type RPCError struct {
	Code          string `json:"code,omitempty"`
	Message       string `json:"message"`
	RetryAfterSec int    `json:"retry_after_sec,omitempty"`
	Permanent     bool   `json:"permanent,omitempty"`
	TGCode        int    `json:"tg_code,omitempty"`
	TGType        string `json:"tg_type,omitempty"`
	TGMessage     string `json:"tg_message,omitempty"`
}

// RPCTGError 在跨实例 RPC 返回错误时保留原始错误文案与底层 tgerr.Error，供 tgerr.Is / tgerr.As 识别。
type RPCTGError struct {
	Msg   string
	TGErr *tgerr.Error
}

// Error 返回跨实例透传的原始错误文案。
func (e *RPCTGError) Error() string { return e.Msg }

// Unwrap 返回底层 *tgerr.Error。
func (e *RPCTGError) Unwrap() error { return e.TGErr }

// EncodeMTProtoError 将 mtproto 协议错误编码为可跨总线传输的 *RPCError。
func EncodeMTProtoError(err error) *RPCError {
	if err == nil {
		return nil
	}
	out := &RPCError{
		Message:   err.Error(),
		Permanent: mtproto.IsPermanent(err),
	}
	switch {
	case errors.Is(err, mtproto.ErrNotConnected):
		out.Code = "mtproto.not_connected"
	case errors.Is(err, mtproto.ErrLoginFailed):
		out.Code = "mtproto.login_failed"
	case errors.Is(err, mtproto.ErrMediaUnavailable):
		out.Code = "mtproto.media_unavailable"
	case errors.Is(err, mtproto.ErrMediaTooLarge):
		out.Code = "mtproto.media_too_large"
	case errors.Is(err, mtproto.ErrEditExpired):
		out.Code = "mtproto.edit_expired"
	case errors.Is(err, mtproto.ErrEditForbidden):
		out.Code = "mtproto.edit_forbidden"
	case errors.Is(err, mtproto.ErrDeleteForbidden):
		out.Code = "mtproto.delete_forbidden"
	case errors.Is(err, mtproto.ErrForwardForbidden):
		out.Code = "mtproto.forward_forbidden"
	case errors.Is(err, mtproto.ErrForwardMessageNotFound):
		out.Code = "mtproto.forward_message_not_found"
	case errors.Is(err, mtproto.ErrReactionForbidden):
		out.Code = "mtproto.reaction_forbidden"
	case errors.Is(err, mtproto.ErrReactionInvalid):
		out.Code = "mtproto.reaction_invalid"
	case errors.Is(err, mtproto.ErrReactionsTooMany):
		out.Code = "mtproto.reactions_too_many"
	case errors.Is(err, mtproto.ErrExternalMemberNotFound):
		out.Code = "mtproto.external_member_not_found"
	case errors.Is(err, mtproto.ErrExternalLinkExpired):
		out.Code = "mtproto.external_link_expired"
	case errors.Is(err, mtproto.ErrExternalLinkLimitReached):
		out.Code = "mtproto.external_link_limit_reached"
	case errors.Is(err, mtproto.ErrExternalLinkForbidden):
		out.Code = "mtproto.external_link_forbidden"
	case errors.Is(err, mtproto.ErrExternalLinkUnsupported):
		out.Code = "mtproto.external_link_unsupported"
	}
	rpcErr, hasTGErr := tgerr.As(err)
	if hasTGErr {
		out.TGCode = rpcErr.Code
		out.TGType = rpcErr.Type
		out.TGMessage = rpcErr.Message
	}
	if d, ok := mtproto.RetryAfter(err); ok {
		out.RetryAfterSec = max(1, int((d+time.Second-1)/time.Second))
		out.Permanent = false
	} else if hasTGErr {
		switch rpcErr.Type {
		case "FLOOD_WAIT", "FLOOD_PREMIUM_WAIT", "SLOWMODE_WAIT":
			sec := rpcErr.Argument
			if sec <= 0 {
				sec = 5
			}
			out.RetryAfterSec = sec
			out.Permanent = false
		}
	}
	return out
}

// DecodeMTProtoError 将跨总线返回的 *RPCError 还原为带哨兵错误、tgerr.Error、FloodWaitError 与 PermanentError 的 Go error。
func DecodeMTProtoError(re *RPCError) error {
	if re == nil {
		return nil
	}
	var cause error
	if re.TGType != "" {
		cause = &RPCTGError{
			Msg: re.Message,
			TGErr: &tgerr.Error{
				Code:    re.TGCode,
				Type:    re.TGType,
				Message: re.TGMessage,
			},
		}
	} else {
		cause = errors.New(re.Message)
	}
	var err error
	switch re.Code {
	case "mtproto.not_connected":
		err = fmt.Errorf("%w: %w", mtproto.ErrNotConnected, cause)
	case "mtproto.login_failed":
		err = fmt.Errorf("%w: %w", mtproto.ErrLoginFailed, cause)
	case "mtproto.media_unavailable":
		err = fmt.Errorf("%w: %w", mtproto.ErrMediaUnavailable, cause)
	case "mtproto.media_too_large":
		err = fmt.Errorf("%w: %w", mtproto.ErrMediaTooLarge, cause)
	case "mtproto.edit_expired":
		err = fmt.Errorf("%w: %w", mtproto.ErrEditExpired, cause)
	case "mtproto.edit_forbidden":
		err = fmt.Errorf("%w: %w", mtproto.ErrEditForbidden, cause)
	case "mtproto.delete_forbidden":
		err = fmt.Errorf("%w: %w", mtproto.ErrDeleteForbidden, cause)
	case "mtproto.forward_forbidden":
		err = fmt.Errorf("%w: %w", mtproto.ErrForwardForbidden, cause)
	case "mtproto.forward_message_not_found":
		err = fmt.Errorf("%w: %w", mtproto.ErrForwardMessageNotFound, cause)
	case "mtproto.reaction_forbidden":
		err = fmt.Errorf("%w: %w", mtproto.ErrReactionForbidden, cause)
	case "mtproto.reaction_invalid":
		err = fmt.Errorf("%w: %w", mtproto.ErrReactionInvalid, cause)
	case "mtproto.reactions_too_many":
		err = fmt.Errorf("%w: %w", mtproto.ErrReactionsTooMany, cause)
	case "mtproto.external_member_not_found":
		err = fmt.Errorf("%w: %w", mtproto.ErrExternalMemberNotFound, cause)
	case "mtproto.external_link_expired":
		err = fmt.Errorf("%w: %w", mtproto.ErrExternalLinkExpired, cause)
	case "mtproto.external_link_limit_reached":
		err = fmt.Errorf("%w: %w", mtproto.ErrExternalLinkLimitReached, cause)
	case "mtproto.external_link_forbidden":
		err = fmt.Errorf("%w: %w", mtproto.ErrExternalLinkForbidden, cause)
	case "mtproto.external_link_unsupported":
		err = fmt.Errorf("%w: %w", mtproto.ErrExternalLinkUnsupported, cause)
	default:
		err = cause
	}
	if re.RetryAfterSec > 0 && !re.Permanent {
		return &mtproto.FloodWaitError{Err: err, RetryAfter: time.Duration(re.RetryAfterSec) * time.Second}
	}
	if re.Permanent {
		return &mtproto.PermanentError{Err: err}
	}
	return err
}
