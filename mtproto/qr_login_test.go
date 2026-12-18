package mtproto

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// invokerFunc 将函数适配为 tg.Invoker，在单元测试中按顺序响应 MTProto RPC 调用。
type invokerFunc func(ctx context.Context, input bin.Encoder, output bin.Decoder) error

// Invoke 执行单次模拟 MTProto RPC 调用。
func (f invokerFunc) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return f(ctx, input, output)
}

// encodeRPCResult 将 TL 对象编码并通过 output.Decode 写入调用方响应结构。
func encodeRPCResult(obj bin.Encoder, output bin.Decoder) error {
	var buf bin.Buffer
	if err := obj.Encode(&buf); err != nil {
		return err
	}
	return output.Decode(&buf)
}

// stubQRLoginClient 模拟 qrLoginClient，记录跨 DC 迁移目标并将 RPC 请求转给自定义 Invoker。
type stubQRLoginClient struct {
	api        *tg.Client
	migratedTo []int
	onMigrate  func(dcID int) error
}

// API 返回绑定了模拟 Invoker 的 Telegram RPC 客户端。
func (s *stubQRLoginClient) API() *tg.Client { return s.api }

// MigrateTo 记录目标 DC 并执行可选回调。
func (s *stubQRLoginClient) MigrateTo(_ context.Context, dcID int) error {
	s.migratedTo = append(s.migratedTo, dcID)
	if s.onMigrate != nil {
		return s.onMigrate(dcID)
	}
	return nil
}

// TestGotdLoginDriverRunQRMigrateDC 验证扫码账号位于其他 DC 时自动迁移到目标 DC 并完成令牌导入。
func TestGotdLoginDriverRunQRMigrateDC(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const (
		testAppID   = 123456
		testAppHash = "test-app-hash"
	)
	migrateToken := []byte("dc4-migrate-token")
	expires := int(time.Now().Add(5 * time.Minute).Unix())

	storage := &MemSessionStorage{}
	var step int
	client := &stubQRLoginClient{
		onMigrate: func(dcID int) error {
			return storage.StoreSession(ctx, []byte(`{"dc":4,"key":"migrated-dc4"}`))
		},
	}
	client.api = tg.NewClient(invokerFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		step++
		switch step {
		case 1:
			req, ok := input.(*tg.AuthExportLoginTokenRequest)
			if !ok || req.APIID != testAppID || req.APIHash != testAppHash {
				return fmt.Errorf("step 1 unexpected request: %T %+v", input, input)
			}
			return encodeRPCResult(&tg.AuthLoginToken{
				Expires: expires,
				Token:   []byte("initial-qr-token"),
			}, output)
		case 2:
			if _, ok := input.(*tg.AuthExportLoginTokenRequest); !ok {
				return fmt.Errorf("step 2 unexpected request: %T", input)
			}
			return encodeRPCResult(&tg.AuthLoginTokenMigrateTo{
				DCID:  4,
				Token: migrateToken,
			}, output)
		case 3:
			req, ok := input.(*tg.AuthImportLoginTokenRequest)
			if !ok || !bytes.Equal(req.Token, migrateToken) {
				return fmt.Errorf("step 3 unexpected request: %T %+v", input, input)
			}
			if len(client.migratedTo) != 1 || client.migratedTo[0] != 4 {
				return fmt.Errorf("import invoked before migrating to DC 4: migratedTo=%v", client.migratedTo)
			}
			return encodeRPCResult(&tg.AuthLoginTokenSuccess{
				Authorization: &tg.AuthAuthorization{
					User: &tg.User{
						ID:        778899,
						Username:  "dc4user",
						FirstName: "Alice",
						Phone:     "8613800138000",
					},
				},
			}, output)
		default:
			return fmt.Errorf("unexpected RPC call #%d: %T", step, input)
		}
	}))

	d := &gotdLoginDriver{
		storage: storage,
		readyCh: make(chan error, 1),
	}
	loggedIn := make(chan struct{}, 1)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.runQR(runCtx, client, testAppID, testAppHash, loggedIn, func(context.Context) error {
			return fmt.Errorf("unexpected 2FA password request")
		})
	}()

	if err := d.waitInitial(ctx); err != nil {
		cancelRun()
		<-errCh
		t.Fatalf("waitInitial: %v", err)
	}
	st := d.State()
	if st.Step != StepAwaitingQR || !strings.HasPrefix(st.QRDataURL, "data:image/png;base64,") {
		cancelRun()
		<-errCh
		t.Fatalf("unexpected awaiting state: %+v", st)
	}

	loggedIn <- struct{}{}
	if err := <-errCh; err != nil {
		t.Fatalf("runQR returned error: %v", err)
	}

	if len(client.migratedTo) != 1 || client.migratedTo[0] != 4 {
		t.Fatalf("migratedTo = %v, want [4]", client.migratedTo)
	}
	final := d.State()
	if final.Step != StepConnected {
		t.Fatalf("final step = %q, want %q", final.Step, StepConnected)
	}
	if final.Profile.UserID != 778899 || final.Profile.Username != "dc4user" || final.Profile.DisplayName != "Alice" {
		t.Fatalf("unexpected profile: %+v", final.Profile)
	}
	if string(final.SessionData) != `{"dc":4,"key":"migrated-dc4"}` {
		t.Fatalf("unexpected session data: %q", string(final.SessionData))
	}
}

// TestGotdLoginDriverRunQRMigrateDCWith2FA 验证跨 DC 导入令牌返回 SESSION_PASSWORD_NEEDED 时进入 2FA 密码流程。
func TestGotdLoginDriverRunQRMigrateDCWith2FA(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const (
		testAppID   = 123456
		testAppHash = "test-app-hash"
	)
	migrateToken := []byte("dc4-2fa-token")
	expires := int(time.Now().Add(5 * time.Minute).Unix())

	var step int
	client := &stubQRLoginClient{}
	client.api = tg.NewClient(invokerFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		step++
		switch step {
		case 1:
			return encodeRPCResult(&tg.AuthLoginToken{
				Expires: expires,
				Token:   []byte("initial-qr-token"),
			}, output)
		case 2:
			return encodeRPCResult(&tg.AuthLoginTokenMigrateTo{
				DCID:  4,
				Token: migrateToken,
			}, output)
		case 3:
			req, ok := input.(*tg.AuthImportLoginTokenRequest)
			if !ok || !bytes.Equal(req.Token, migrateToken) {
				return fmt.Errorf("step 3 unexpected request: %T %+v", input, input)
			}
			return &tgerr.Error{
				Code:    401,
				Message: "SESSION_PASSWORD_NEEDED",
				Type:    "SESSION_PASSWORD_NEEDED",
			}
		default:
			return fmt.Errorf("unexpected RPC call #%d: %T", step, input)
		}
	}))

	d := &gotdLoginDriver{
		storage: &MemSessionStorage{},
		readyCh: make(chan error, 1),
	}
	loggedIn := make(chan struct{}, 1)
	passwordRequested := false

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.runQR(runCtx, client, testAppID, testAppHash, loggedIn, func(context.Context) error {
			passwordRequested = true
			return nil
		})
	}()

	if err := d.waitInitial(ctx); err != nil {
		cancelRun()
		<-errCh
		t.Fatalf("waitInitial: %v", err)
	}
	loggedIn <- struct{}{}

	if err := <-errCh; err != nil {
		t.Fatalf("runQR returned error: %v", err)
	}
	if len(client.migratedTo) != 1 || client.migratedTo[0] != 4 {
		t.Fatalf("migratedTo = %v, want [4]", client.migratedTo)
	}
	if !passwordRequested {
		t.Fatal("expected 2FA password callback to be invoked after DC migration")
	}
}
