package tgmtproto_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gotd/td/tgerr"
	"go.laravel.com/config"
	"go.laravel.com/redis"

	"github.com/runforyou-ai/laravel-go-tgmtproto"
	"github.com/runforyou-ai/laravel-go-tgmtproto/mtproto"
)

type denyingLocker struct {
	attempts atomic.Int32
}

func (l *denyingLocker) Hold(_ context.Context, _ string, _ time.Duration, _ func(context.Context) error) error {
	l.attempts.Add(1)
	return tgmtproto.ErrLockNotAcquired
}

func TestSupervisorLifecycleUpdateRestartAndLockDeny(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu       sync.Mutex
		desired  = map[string]string{"a": "v1"}
		updated  []string
		errCalls int
		starts   atomic.Int32
		started  = make(chan string, 10)
	)

	var sup *tgmtproto.Supervisor[string, string]
	sup = tgmtproto.NewSupervisor(tgmtproto.SupervisorOptions[string, string]{
		SyncInterval:   time.Hour,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		Equal:          func(a, b string) bool { return a == b },
		Load: func(context.Context) (map[string]string, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make(map[string]string, len(desired))
			for k, v := range desired {
				out[k] = v
			}
			return out, nil
		},
		OnUpdate: func(key, spec string) {
			mu.Lock()
			updated = append(updated, key+"="+spec)
			mu.Unlock()
		},
		Run: func(runCtx context.Context, key, spec string, ready func()) error {
			ready()
			starts.Add(1)
			started <- key + ":" + spec
			<-runCtx.Done()
			return runCtx.Err()
		},
		OnError: func(context.Context, string, string, error) {
			mu.Lock()
			errCalls++
			mu.Unlock()
		},
	})

	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()

	select {
	case got := <-started:
		if got != "a:v1" {
			t.Fatalf("first start = %q, want a:v1", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待首次启动超时")
	}

	// 热更新规格不应重启连接，应触发 OnUpdate
	mu.Lock()
	desired["a"] = "v2"
	mu.Unlock()
	sup.Wake()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(updated)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待 OnUpdate 回调超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if starts.Load() != 1 {
		t.Fatalf("热更新不应重启连接，starts=%d", starts.Load())
	}

	// Restart 应立即重建且使用最新规格 v2
	sup.Restart("a")
	select {
	case got := <-started:
		if got != "a:v2" {
			t.Fatalf("restarted spec = %q, want a:v2", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待 Restart 重建超时")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("等待 Supervisor 优雅退出超时")
	}
	mu.Lock()
	if errCalls != 0 {
		t.Fatalf("正常取消与重启不应调用 OnError, errCalls=%d", errCalls)
	}
	mu.Unlock()

	// 验证 ErrLockNotAcquired 不触发 OnError
	dl := &denyingLocker{}
	var deniedErrors atomic.Int32
	denySup := tgmtproto.NewSupervisor(tgmtproto.SupervisorOptions[string, string]{
		Locker:      dl,
		LockName:    func(k string) string { return "conn:" + k },
		AcquireWait: 20 * time.Millisecond,
		Load: func(context.Context) (map[string]string, error) {
			return map[string]string{"b": "v1"}, nil
		},
		Run: func(context.Context, string, string, func()) error {
			t.Error("未抢到锁时不应调用 Run")
			return nil
		},
		OnError: func(context.Context, string, string, error) {
			deniedErrors.Add(1)
		},
	})
	dCtx, dCancel := context.WithCancel(t.Context())
	dDone := make(chan struct{})
	go func() {
		defer close(dDone)
		_ = denySup.Run(dCtx)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for dl.attempts.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("等待锁重试超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
	dCancel()
	<-dDone
	if deniedErrors.Load() != 0 {
		t.Fatalf("ErrLockNotAcquired 不应触发 OnError, got %d", deniedErrors.Load())
	}
}

func TestMemoryBusPubSubAndRequestReply(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	bus := tgmtproto.NewMemoryBus()
	if _, err := bus.Request(ctx, "rpc.missing", []byte("hi")); !errors.Is(err, tgmtproto.ErrNoResponders) {
		t.Fatalf("无订阅者应返回 ErrNoResponders, got %v", err)
	}

	sub, err := bus.SubscribeRequest(ctx, "rpc.echo", func(_ context.Context, data []byte) []byte {
		return append([]byte("echo:"), data...)
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := bus.Request(ctx, "rpc.echo", []byte("hello"))
	if err != nil || string(resp) != "echo:hello" {
		t.Fatalf("Request 结果异常: resp=%q err=%v", string(resp), err)
	}
	if err := sub.Unsubscribe(); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Request(ctx, "rpc.echo", []byte("hello")); !errors.Is(err, tgmtproto.ErrNoResponders) {
		t.Fatalf("退订后应返回 ErrNoResponders, got %v", err)
	}

	gotCh := make(chan string, 1)
	pubSub, err := bus.Subscribe(ctx, "ctrl.1", func(data []byte) {
		gotCh <- string(data)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pubSub.Unsubscribe() }()
	if err := bus.Publish(ctx, "ctrl.1", []byte("reload")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-gotCh:
		if got != "reload" {
			t.Fatalf("got=%q, want reload", got)
		}
	case <-time.After(time.Second):
		t.Fatal("等待广播消息超时")
	}
}

func TestEncodeDecodeMTProtoErrorRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		err      error
		wantIs   error
		wantTG   string
		wantWait time.Duration
		wantPerm bool
	}{
		{"not_connected", mtproto.ErrNotConnected, mtproto.ErrNotConnected, "", 0, false},
		{"media_too_large", mtproto.ErrMediaTooLarge, mtproto.ErrMediaTooLarge, "", 0, false},
		{"flood_wait", mtproto.WrapTGError(tgerr.New(420, "FLOOD_WAIT_9"), "send"), nil, "FLOOD_WAIT", 9 * time.Second, false},
		{"permanent_peer_invalid", mtproto.WrapTGError(tgerr.New(400, "PEER_ID_INVALID"), "send"), nil, "PEER_ID_INVALID", 0, true},
	}
	for _, tc := range cases {
		re := tgmtproto.EncodeMTProtoError(tc.err)
		dec := tgmtproto.DecodeMTProtoError(re)
		if tc.wantIs != nil && !errors.Is(dec, tc.wantIs) {
			t.Fatalf("%s: decoded=%v 未保留 %v", tc.name, dec, tc.wantIs)
		}
		if tc.wantTG != "" && !tgerr.Is(dec, tc.wantTG) {
			t.Fatalf("%s: decoded=%v 未保留 tgerr %s", tc.name, dec, tc.wantTG)
		}
		if tc.wantWait > 0 {
			if w, ok := mtproto.RetryAfter(dec); !ok || w != tc.wantWait {
				t.Fatalf("%s: RetryAfter=%s ok=%v want=%s", tc.name, w, ok, tc.wantWait)
			}
		}
		if gotPerm := mtproto.IsPermanent(dec); gotPerm != tc.wantPerm {
			t.Fatalf("%s: IsPermanent=%v want=%v", tc.name, gotPerm, tc.wantPerm)
		}
	}
}

func TestRedisLockerAndRedisBusIntegration(t *testing.T) {
	t.Parallel()

	redisURL := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if redisURL == "" {
		t.Skip("REDIS_URL 未设置，跳过 Redis Locker/Bus 集成测试")
	}

	conns := redis.New(config.Redis{
		Connections: map[string]config.RedisConnection{
			"default": {URL: redisURL},
		},
	})
	t.Cleanup(func() { _ = conns.Close() })
	client, err := conns.Client("default")
	if err != nil {
		t.Fatalf("获取 Redis 客户端失败: %v", err)
	}
	ctx := t.Context()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("测试 Redis 不可达 (%v)，跳过集成测试", err)
	}

	prefix := "tgmtproto_test:" + uuid.NewString()[:8] + ":"

	// 1. 验证 RedisLocker 独占抢锁、拒绝竞争者与释放后可再次获取
	locker := tgmtproto.NewRedisLocker(client, prefix+"lock:")
	held := make(chan struct{})
	release := make(chan struct{})
	holdDone := make(chan error, 1)
	go func() {
		holdDone <- locker.Hold(ctx, "acct-1", 3*time.Second, func(hCtx context.Context) error {
			close(held)
			select {
			case <-release:
				return nil
			case <-hCtx.Done():
				return hCtx.Err()
			}
		})
	}()
	<-held

	if err := locker.Hold(ctx, "acct-1", 3*time.Second, func(context.Context) error {
		t.Error("竞争节点不应拿到已被占用的锁")
		return nil
	}); !errors.Is(err, tgmtproto.ErrLockNotAcquired) {
		t.Fatalf("预期 ErrLockNotAcquired, 实际 %v", err)
	}

	close(release)
	if err := <-holdDone; err != nil {
		t.Fatalf("首个持锁协程退出异常: %v", err)
	}

	if err := locker.Hold(ctx, "acct-1", 3*time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("释放锁后应可立即重新抢占: %v", err)
	}

	// 2. 验证 RedisBus 跨订阅 Request/Reply 与无订阅者立即返回 ErrNoResponders
	bus1 := tgmtproto.NewRedisBus(client, prefix+"bus:")
	bus2 := tgmtproto.NewRedisBus(client, prefix+"bus:")

	if _, err := bus2.Request(ctx, "rpc.none", []byte("ping")); !errors.Is(err, tgmtproto.ErrNoResponders) {
		t.Fatalf("无订阅者应立即返回 ErrNoResponders, got %v", err)
	}

	sub, err := bus1.SubscribeRequest(ctx, "rpc.acct1", func(_ context.Context, data []byte) []byte {
		return append([]byte("ok:"), data...)
	})
	if err != nil {
		t.Fatalf("SubscribeRequest: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := bus2.Request(reqCtx, "rpc.acct1", []byte("payload"))
	if err != nil || string(resp) != "ok:payload" {
		t.Fatalf("RedisBus Request 异常: resp=%q err=%v", string(resp), err)
	}

	// 验证单向广播
	ctrlGot := make(chan string, 1)
	ctrlSub, err := bus1.Subscribe(ctx, "ctrl.acct1", func(data []byte) {
		ctrlGot <- string(data)
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = ctrlSub.Unsubscribe() }()
	if err := bus2.Publish(ctx, "ctrl.acct1", []byte("restart")); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	select {
	case got := <-ctrlGot:
		if got != "restart" {
			t.Fatalf("got=%q, want restart", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待 RedisBus 广播超时")
	}
}
