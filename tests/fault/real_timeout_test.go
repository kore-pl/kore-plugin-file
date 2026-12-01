//go:build linux

// 真实超时用例（task-166）：慢上游（内核侧接受连接、读了 kore.hello 却迟迟不回）
// + 生产预算（handshake.go 的 helloTimeout=2s SetDeadline 真实到期）。
//
// 观测语义：握手预算到期后插件以退出码 1 退出并停止服务，对应内核调用方收到
// E_UPSTREAM（无响应）。断言：
//  1. 对照组：及时回 hello 的同一二进制保持健康（file.list 真实往返成功 + 配对
//     shutdown 优雅退出码 0）——排除「启动即失败」的假通过；
//  2. 实验组：不回 hello 时插件在真实 2s 预算内退出（耗时 ≥ 生产预算附近，证明
//     SetDeadline 真的等满而不是秒退；≤ 2s+余量，证明超时后立即收敛）；
//  3. 退出码恰为 1（生产超时分支），且不是被测试杀死的。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestRealTimeoutHandshakeSlowUpstreamExitOne 真实慢上游：不回 kore.hello 响应，
// 插件的生产 2s 握手预算真实到期 → 退出码 1（E_UPSTREAM 语义），对照组健康。
func TestRealTimeoutHandshakeSlowUpstreamExitOne(t *testing.T) {
	requireRealFault(t)
	binary := realBuildBinary(t)
	root := realRootFixture(t)

	// 对照组：正常握手后插件应保持服务（file.list 真实往返），配对 shutdown 后退出码 0。
	okCmd, okAccept := realStartPlugin(t, binary, root)
	okConn := okAccept()
	realHandshakeWith(t, okConn)
	okResponse := realCallMethod(t, okConn, "file.list", json.RawMessage(`{"path":"docs"}`), "r-timeout-sanity")
	if okResponse.Error != nil {
		t.Fatalf("对照组 file.list 意外报错: %s", okResponse.Error.Message)
	}
	realShutdownWithReply(t, okConn)
	_ = okConn.Close()
	realRequireExitCode(t, realAwaitExit(t, okCmd, realExitBudget), 0)

	// 实验组：接受连接、读走 kore.hello、但 >2s 预算内不回响应（慢上游）。
	cmd, accept := realStartPlugin(t, binary, root)
	conn := accept()
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(realHelloLimit))
	payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	if err != nil {
		t.Fatalf("读 kore.hello 失败: %v", err)
	}
	env, err := pluginapi.DecodeFrame(payload)
	if err != nil {
		t.Fatalf("解码 kore.hello 失败: %v", err)
	}
	hello, ok := env.(*pluginapi.Request)
	if !ok || hello.Method != "kore.hello" {
		t.Fatalf("首帧不是 kore.hello: %T %+v", env, env)
	}
	started := time.Now()

	// 慢上游：整个观测窗口内不回帧（远超生产 2s 预算）。
	_ = conn.SetDeadline(time.Now().Add(realHelloLimit))
	waitErr := realAwaitExit(t, cmd, realHelloLimit)
	elapsed := time.Since(started)

	// 证据 1：生产预算真实生效——插件不是秒退（≥1.5s），也不是挂死（≤6s 上限）。
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("插件耗时 %s 退出，早于生产握手预算 2s-余量：疑似未走真实 SetDeadline 路径", elapsed)
	}
	// 证据 2：退出码恰为 1（生产超时分支），不是信号终止。
	realRequireExitCode(t, waitErr, 1)
	_ = conn.SetDeadline(time.Time{})
	t.Logf("真实超时证据：慢上游不回 hello，插件经生产 helloTimeout=2s SetDeadline 预算退出，"+
		"耗时=%s、退出码=1（对照组同二进制 file.list 往返成功且 shutdown 退出码 0）", elapsed)
}
