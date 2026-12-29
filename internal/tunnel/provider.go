package tunnel

import (
	"context"

	"cfquicktunnel/internal/store"
)

// provider 一种隧道的接入方式：cloudflared 子进程或内置 SSH 客户端。
// Start 阻塞到公网地址就绪，Stop 释放资源（幂等），Done 在隧道彻底结束后关闭。
type provider interface {
	Start(ctx context.Context) (string, error)
	Stop()
	PID() int
	Done() <-chan struct{}
	Err() error
}

// providerDeps provider 需要的配置与回调
type providerDeps struct {
	cfg       store.Tunnel
	localAddr string       // 本地代理地址（快捷隧道 / SRV.US 隧道），命名隧道为空
	logf      func(string) // 追加隧道日志
	setURL    func(string) // 运行中更新公网地址（命名隧道云端下发、SRV.US 重连后回填）
	// linkDown / linkUp 连接健康状态回调（目前仅 SRV.US 使用）：
	// 连接断开或重连失败时调用 linkDown 进入“重连中”，重连成功后调用 linkUp 恢复。
	linkDown func(reason string)
	linkUp   func()
}

// rateLimitError Cloudflare 限流导致的启动失败，可按退避策略自动重试
type rateLimitError struct{ msg string }

func (e *rateLimitError) Error() string { return e.msg }
