package mtproto

import (
	"context"
	"net"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// DialFunc 定义建立底层网络连接的函数签名，调用方可注入带 SSRF 防护或自定义超时的拨号器。
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// defaultDialTimeout 是未提供自定义 BaseDialer 时默认的 TCP 拨号超时。
const defaultDialTimeout = 10 * time.Second

// funcDialer 将 DialFunc 适配为 proxy.Dialer 与 proxy.ContextDialer。
type funcDialer struct {
	fn DialFunc
}

// Dial 建立不带外部上下文的网络连接。
func (d funcDialer) Dial(network, addr string) (net.Conn, error) {
	return d.fn(context.Background(), network, addr)
}

// DialContext 建立携带上下文的网络连接。
func (d funcDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.fn(ctx, network, addr)
}

// Dial 按可选 SOCKS5 代理配置连接到目标地址；可选传入 baseDial 作为底层拨号器（如 SSRF 防护拨号器）。
func Dial(ctx context.Context, proxyURL, network, addr string, baseDial ...DialFunc) (net.Conn, error) {
	var fn DialFunc
	if len(baseDial) > 0 && baseDial[0] != nil {
		fn = baseDial[0]
	} else {
		d := &net.Dialer{Timeout: defaultDialTimeout}
		fn = d.DialContext
	}
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return fn(ctx, network, addr)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, err
	}
	var auth *proxy.Auth
	if u.User != nil {
		pwd, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pwd}
	}
	d, err := proxy.SOCKS5("tcp", u.Host, auth, funcDialer{fn: fn})
	if err != nil {
		return nil, err
	}
	if cd, ok := d.(proxy.ContextDialer); ok {
		return cd.DialContext(ctx, network, addr)
	}
	return d.Dial(network, addr)
}

// ValidSOCKS5Proxy 校验 SOCKS5 代理地址格式是否合法（仅允许 socks5:// 或 socks5h://）。
func ValidSOCKS5Proxy(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme == "socks5" || scheme == "socks5h"
}

// RedactProxyURL 隐藏 SOCKS5 代理地址中的认证密码，保留协议、用户名、主机与端口供日志或界面回显。
func RedactProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	return u.Redacted()
}
