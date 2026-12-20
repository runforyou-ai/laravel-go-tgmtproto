package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestAccessHashJSONRoundTrip(t *testing.T) {
	t.Parallel()

	const (
		posHash AccessHash = 8543210987654321987
		negHash AccessHash = -7123456789012345678
	)

	peer := Peer{
		ExternalChatID: "tg:user:5964496917",
		PeerType:       "user",
		PeerID:         5964496917,
		AccessHash:     posHash,
		Title:          "Rahul",
	}
	raw, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"access_hash":"8543210987654321987"`) {
		t.Fatalf("access_hash 应编码为 JSON 字符串，实际 %s", string(raw))
	}
	var decoded Peer
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.AccessHash != posHash {
		t.Fatalf("正 64 位 access_hash 还原失真：got=%d want=%d", decoded.AccessHash, posHash)
	}

	var negDecoded AccessHash
	negRaw, _ := json.Marshal(negHash)
	if err := json.Unmarshal(negRaw, &negDecoded); err != nil || negDecoded != negHash {
		t.Fatalf("负 64 位 access_hash 还原失真：got=%d err=%v", negDecoded, err)
	}

	var legacyFloat AccessHash
	if err := json.Unmarshal([]byte(`5.43210987654321e+18`), &legacyFloat); err != nil || legacyFloat != 0 {
		t.Fatalf("科学计数法失真数值应归零：got=%d err=%v", legacyFloat, err)
	}
}

func TestWrapTGErrorClassification(t *testing.T) {
	t.Parallel()

	flood := WrapTGError(tgerr.New(420, "FLOOD_WAIT_12"), "send message")
	if wait, ok := RetryAfter(flood); !ok || wait != 12*time.Second {
		t.Fatalf("expected 12s flood wait, got wait=%s ok=%v", wait, ok)
	}
	if !tgerr.Is(flood, "FLOOD_WAIT") {
		t.Fatalf("expected tgerr preserved: %v", flood)
	}

	perm := WrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "send message")
	if !IsPermanent(perm) || !tgerr.Is(perm, "PEER_ID_INVALID") {
		t.Fatalf("expected permanent PEER_ID_INVALID, got %v", perm)
	}

	revoked := WrapTGError(tgerr.New(401, "AUTH_KEY_UNREGISTERED"), "run")
	if !errors.Is(revoked, ErrNotConnected) || !IsAuthRevokedError(revoked) {
		t.Fatalf("expected ErrNotConnected for AUTH_KEY_UNREGISTERED, got %v", revoked)
	}
}

func TestExtractMediaAndDecodeRef(t *testing.T) {
	t.Parallel()

	doc := &tg.Document{
		ID:            987654321,
		AccessHash:    11223344,
		FileReference: []byte{1, 2, 3},
		MimeType:      "video/mp4",
		Size:          64 << 20,
		Thumbs: []tg.PhotoSizeClass{
			&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{0x01, 0x02}},
			&tg.PhotoSize{Type: "s", W: 90, H: 60, Size: 1200},
			&tg.PhotoSize{Type: "m", W: 320, H: 180, Size: 8400},
		},
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{W: 1920, H: 1080, Duration: 42.5},
			&tg.DocumentAttributeFilename{FileName: "demo.mp4"},
		},
	}
	peer := Peer{
		ExternalChatID: "tg:channel:3001",
		PeerType:       "channel",
		PeerID:         3001,
		AccessHash:     778899,
		IsGroup:        true,
	}
	media := ExtractMedia(&tg.MessageMediaDocument{Document: doc, Video: true}, peer, 456)
	if len(media) != 1 {
		t.Fatalf("expected 1 media, got %d", len(media))
	}
	m := media[0]
	if m.Kind != AttachmentVideo || m.AutoFetch || m.Filename != "demo.mp4" || m.ThumbSourceRef == "" {
		t.Fatalf("unexpected media: %+v", m)
	}
	mainRef, err := DecodeMediaRef(m.SourceRef)
	if err != nil {
		t.Fatalf("decode main ref: %v", err)
	}
	if mainRef.PeerType != "channel" || mainRef.PeerID != 3001 || mainRef.MessageID != 456 {
		t.Fatalf("unexpected main ref: %+v", mainRef)
	}
}

func TestProxyHelpersAndBaseDialer(t *testing.T) {
	t.Parallel()

	if !ValidSOCKS5Proxy("socks5://user:secret@127.0.0.1:1080") {
		t.Fatal("expected valid socks5 url")
	}
	if ValidSOCKS5Proxy("http://127.0.0.1:8080") {
		t.Fatal("http proxy should be rejected")
	}
	if got := RedactProxyURL("socks5://user:secret@127.0.0.1:1080"); got != "socks5://user:xxxxx@127.0.0.1:1080" {
		t.Fatalf("unexpected redacted url: %q", got)
	}

	called := false
	sentinel := errors.New("blocked by custom dialer")
	_, err := Dial(t.Context(), "", "tcp", "149.154.167.50:443", func(_ context.Context, network, addr string) (net.Conn, error) {
		called = true
		if network != "tcp" || addr != "149.154.167.50:443" {
			t.Fatalf("unexpected dial args: %s %s", network, addr)
		}
		return nil, sentinel
	})
	if !called || !errors.Is(err, sentinel) {
		t.Fatalf("expected custom BaseDialer to be called, called=%v err=%v", called, err)
	}
}

func TestOrderedPipeWriterReassembly(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ow := &orderedPipeWriter{w: &out, maxBytes: 12}

	if _, err := ow.WriteAt([]byte("IJKL"), 8); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("should buffer out-of-order chunk, got %q", out.String())
	}
	if _, err := ow.WriteAt([]byte("EFGH"), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := ow.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if err := ow.CheckComplete(); err != nil {
		t.Fatalf("check complete: %v", err)
	}
	if out.String() != "ABCDEFGHIJKL" {
		t.Fatalf("reassembled = %q, want ABCDEFGHIJKL", out.String())
	}

	if _, err := ow.WriteAt([]byte("X"), 12); !errors.Is(err, ErrMediaTooLarge) {
		t.Fatalf("over maxBytes err=%v, want ErrMediaTooLarge", err)
	}

	var gapOut bytes.Buffer
	gap := &orderedPipeWriter{w: &gapOut}
	_, _ = gap.WriteAt([]byte("ABCD"), 0)
	_, _ = gap.WriteAt([]byte("IJKL"), 8)
	if err := gap.CheckComplete(); err == nil {
		t.Fatal("expected CheckComplete to fail on missing gap")
	}
}

func TestBroadcastChannelParsingAndNotify(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	entities := tg.Entities{
		Channels: map[int64]*tg.Channel{
			5001: {
				ID:         5001,
				AccessHash: 1111,
				Title:      "行业公告频道",
				Username:   "industry_news",
				Broadcast:  true,
			},
			5002: {
				ID:         5002,
				AccessHash: 2222,
				Title:      "官方发布频道",
				Broadcast:  true,
			},
		},
	}
	entities.Channels[5002].SetAdminRights(tg.ChatAdminRights{PostMessages: true})

	// 1. 只读广播频道无 FromID 帖子应归属到频道自身，并标记 IsBroadcast=true, CanPost=false
	msgReadOnly := &tg.Message{
		ID:      101,
		PeerID:  &tg.PeerChannel{ChannelID: 5001},
		Date:    int(now.Unix()),
		Message: "最新风控公告",
		Post:    true,
	}
	parsedRO, ok := ParseIncomingMessage(msgReadOnly, entities, 999, true, nil)
	if !ok {
		t.Fatal("expected broadcast channel post to be parsed")
	}
	if !parsedRO.Peer.IsGroup || !parsedRO.Peer.IsBroadcast || parsedRO.Peer.CanPost {
		t.Fatalf("unexpected readonly broadcast peer: %+v", parsedRO.Peer)
	}
	if parsedRO.SenderID != "tg:channel:5001" || parsedRO.SenderName != "行业公告频道" {
		t.Fatalf("unexpected channel sender: id=%q name=%q", parsedRO.SenderID, parsedRO.SenderName)
	}

	// 2. 带 PostAuthor 署名的可发帖频道消息应保留署名并标记 CanPost=true
	msgSigned := &tg.Message{
		ID:      102,
		PeerID:  &tg.PeerChannel{ChannelID: 5002},
		Date:    int(now.Unix()),
		Message: "系统维护通知",
		Post:    true,
	}
	msgSigned.SetPostAuthor("Alice")
	parsedSigned, ok := ParseIncomingMessage(msgSigned, entities, 999, true, nil)
	if !ok {
		t.Fatal("expected admin broadcast channel post to be parsed")
	}
	if !parsedSigned.Peer.IsBroadcast || !parsedSigned.Peer.CanPost {
		t.Fatalf("expected CanPost=true for admin broadcast channel: %+v", parsedSigned.Peer)
	}
	if parsedSigned.SenderID != "tg:channel:5002:author:alice" || parsedSigned.SenderName != "官方发布频道 · Alice" {
		t.Fatalf("unexpected signed channel sender: id=%q name=%q", parsedSigned.SenderID, parsedSigned.SenderName)
	}

	// 3. 缺少实体时通过 resolveChannel 识别已知广播频道
	resolvedOnly, ok := ParseIncomingMessage(&tg.Message{
		ID:      103,
		PeerID:  &tg.PeerChannel{ChannelID: 5003},
		Date:    int(now.Unix()),
		Message: "增量更新",
	}, tg.Entities{}, 999, true, func(channelID int64) (int64, bool, bool) {
		if channelID == 5003 {
			return 3333, false, true
		}
		return 0, false, false
	})
	if !ok || !resolvedOnly.Peer.IsBroadcast || resolvedOnly.Peer.AccessHash != 3333 {
		t.Fatalf("expected known broadcast channel via resolver: ok=%v peer=%+v", ok, resolvedOnly.Peer)
	}

	// 4. NotifyBroadcasts 全局默认静音解析与 ResolvePeer
	var ns tg.PeerNotifySettings
	ns.SetSilent(true)
	upd, ok := ParseNotifyUpdate(&tg.UpdateNotifySettings{
		Peer:           &tg.NotifyBroadcasts{},
		NotifySettings: ns,
	}, now)
	if !ok || upd.Scope != NotifyScopeBroadcasts || upd.State != MuteMuted {
		t.Fatalf("expected NotifyBroadcasts muted, got ok=%v upd=%+v", ok, upd)
	}
	defaults := NotifyDefaults{UsersMuted: false, ChatsMuted: false, BroadcastsMuted: true}
	if !defaults.ResolvePeer(true, true, MuteDefault) {
		t.Fatal("expected broadcast default muted")
	}
	if defaults.ResolvePeer(true, true, MuteUnmuted) {
		t.Fatal("expected explicit unmuted to override broadcast default")
	}
	if defaults.ResolvePeer(true, false, MuteDefault) {
		t.Fatal("expected megagroup to follow ChatsMuted=false")
	}
}
