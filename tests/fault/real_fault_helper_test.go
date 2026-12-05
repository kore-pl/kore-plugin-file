//go:build linux

// 真实故障套件（task-166）的公共夹具：环境门控、skip 原文打印、真实插件二进制
// 的 UDS 黑盒驱动与回收断言。
//
// 四类真实注入——真实插件进程 SIGKILL（kill -9）、慢上游下生产 2s 握手预算真实
// 到期、真实内核 ENOSPC（user+mount 命名空间内 1 MiB tmpfs 写满）、systemd 用户
// 瞬时 scope 的真实内核 OOM、32M 限额内真实服务之外，cgroup 故障注入改为委派子树
// memory.high 软限（节流不杀进程）——全部由 KORE_REAL_FAULT=1 门控：
// 未开启时 `go test ./tests/fault/...` 只跑进程内合成用例，真实用例打印 skip 原因
// （含可复现命令）后跳过。skip 不是通过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
//
// 隔离口径（G-29 运行态写边界）：真实用例一律把 KORE_FILE_ROOT 指向 t.TempDir()、
// UDS socket 落在短前缀临时目录（ADR-0072 §2.3 的 sun_path 108 B 上限教训），
// 绝不触碰本机真实文件系统根；插件二进制构建产物只写临时目录，仓库文件不动。
package fault

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realCallBudget 是单次方法调用的读帧预算：故障方法必须收敛，不能挂住。
	realCallBudget = 15 * time.Second

	// realExitBudget 是等待插件进程自行退出的上限。
	realExitBudget = 10 * time.Second

	// realHelloLimit 是握手超时用例的观测上限：生产 helloTimeout=2s + 退出余量。
	realHelloLimit = 6 * time.Second
)

// requireRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实子进程 kill -9 / 生产握手超时 / 内核 ENOSPC / cgroup 内存软限）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原始输出）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// realBuildBinary 用 `go build` 构建真实插件二进制，返回二进制绝对路径。
// 构建继承 GOCACHE/GOTMPDIR，并强制 GOWORK=off，与验收命令口径一致；产物只写
// 临时目录，不改仓库 bin/ 与 dist 输入。
func realBuildBinary(t *testing.T) string {
	t.Helper()
	goBin := requireBin(t, "go", "复现命令 `GOWORK=off go build -o /tmp/kore-plugin-file .`")
	repoRoot := realRepoRoot(t)
	output := filepath.Join(t.TempDir(), "kore-plugin-file")
	cmd := exec.Command(goBin, "build", "-o", output, ".")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建插件二进制失败：%v\n%s", err, out)
	}
	return output
}

// realRepoRoot 返回本仓根目录（<repo>/tests/fault → <repo>）。
func realRepoRoot(t *testing.T) string {
	t.Helper()
	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取测试工作目录失败：%v", err)
	}
	return filepath.Dir(filepath.Dir(packageDir))
}

// realShortSockDir 返回一个短前缀临时目录：UDS socket 路径必须落在
// sun_path 的 108 字节上限内（ADR-0072 §2.3 的 dns 教训），不拼测试名。
func realShortSockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kfsock")
	if err != nil {
		t.Fatalf("创建短前缀 socket 目录失败：%v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// realRootFixture 造一个真实临时根：docs 目录 + 种子文件，路径解析必须通过。
func realRootFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatalf("造 docs 目录失败：%v", err)
	}
	if err := os.WriteFile(filepath.Join(docs, "a.txt"), []byte("seed"), 0o644); err != nil {
		t.Fatalf("造种子文件失败：%v", err)
	}
	return root
}

// realStartPlugin 在临时 UDS 上拉起真实插件进程，返回进程与 accept 函数。
// root 非空时通过 KORE_FILE_ROOT 注入；写边界只落在测试临时目录。
func realStartPlugin(t *testing.T, binary, root string) (*exec.Cmd, func() net.Conn) {
	t.Helper()
	sockDir := realShortSockDir(t)
	sock := filepath.Join(sockDir, "kore.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("监听临时 UDS 失败: %v", err)
	}
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(),
		"KORE_PLUGIN_SOCK="+sock,
		"KORE_LOG_LEVEL=error",
		"KORE_FILE_ROOT="+root,
	)
	if err := cmd.Start(); err != nil {
		_ = ln.Close()
		t.Fatalf("启动插件进程失败: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
		_ = ln.Close()
	})
	accept := func() net.Conn {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			t.Fatalf("接受插件连接失败: %v", acceptErr)
		}
		return conn
	}
	return cmd, accept
}

// realHandshakeWith 扮演内核侧：读插件主动发来的 kore.hello，回 ok 响应完成握手；
// 返回 hello 请求本身（调用方可从中取生产字段，如 pid）。
func realHandshakeWith(t *testing.T, conn net.Conn) *pluginapi.Request {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(realCallBudget))
	payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	if err != nil {
		t.Fatalf("读 kore.hello 失败: %v", err)
	}
	env, err := pluginapi.DecodeFrame(payload)
	if err != nil {
		t.Fatalf("解码 kore.hello 失败: %v", err)
	}
	req, ok := env.(*pluginapi.Request)
	if !ok || req.Method != "kore.hello" {
		t.Fatalf("首帧不是 kore.hello: %T %+v", env, env)
	}
	response := &pluginapi.Response{
		Type:   pluginapi.TypeResponse,
		ID:     req.ID,
		ReqID:  req.ReqID,
		Result: json.RawMessage(`{"ok":true,"protocol":"` + pluginapi.Protocol + `"}`),
	}
	if err := pluginapi.WriteJSON(conn, response); err != nil {
		t.Fatalf("回 kore.hello 响应失败: %v", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return req
}

// realCallMethod 发一个业务请求并读回响应（不在此处发 shutdown）。
func realCallMethod(t *testing.T, conn net.Conn, method string, params json.RawMessage, reqID string) *pluginapi.Response {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(realCallBudget))
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id-" + reqID, ReqID: reqID,
		Method: method, Params: params,
	}
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		t.Fatalf("写 %s 请求失败: %v", method, err)
	}
	payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	if err != nil {
		t.Fatalf("读 %s 响应失败: %v", method, err)
	}
	env, err := pluginapi.DecodeFrame(payload)
	if err != nil {
		t.Fatalf("解码 %s 响应失败: %v", method, err)
	}
	response, ok := env.(*pluginapi.Response)
	if !ok {
		t.Fatalf("%s 响应帧类型是 %T，不是 response", method, env)
	}
	_ = conn.SetDeadline(time.Time{})
	return response
}

// realShutdownWithReply 发 kore.shutdown 并配对读回响应帧，避免插件写阻塞在半途。
func realShutdownWithReply(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(realCallBudget))
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id-shutdown", ReqID: "r-shutdown",
		Method: "kore.shutdown",
	}
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		return // 进程已故障时写失败属预期，不在此处 Fatal
	}
	payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	if err != nil {
		return // 同上：故障场景下连接断开是预期
	}
	if env, err := pluginapi.DecodeFrame(payload); err == nil {
		if response, ok := env.(*pluginapi.Response); ok && response.Error != nil {
			t.Logf("kore.shutdown 返回错误: %s", response.Error.Message)
		}
	}
}

// realIsTimeoutOrClosed 判断错误是否为超时或连接关闭（二者都证明插件不再服务）。
func realIsTimeoutOrClosed(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "closed") ||
		strings.Contains(msg, "broken pipe") || strings.Contains(msg, "reset") ||
		strings.Contains(msg, "eof")
}

// realRequireSignaled 断言进程确实被信号终止且信号就是 SIGKILL。
// 退出码 -1（信号终止的 exec 口径）或 137（shell 上报的 128+9）都接受。
func realRequireSignaled(t *testing.T, waitErr error) {
	t.Helper()
	if waitErr == nil {
		t.Fatal("被 SIGKILL 的插件进程不应正常退出")
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok {
		t.Fatalf("退出错误类型=%T，期望 *exec.ExitError", waitErr)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("插件进程退出状态=%v，期望被 SIGKILL 信号终止（退出码=%d）", status, exitErr.ExitCode())
	}
}

// realRequireExitCode 断言进程以给定退出码自行退出（不是被信号杀死）。
// cmd.Wait() 对 exit 0 返回 nil：nil 即退出码 0，不是「存活」。
func realRequireExitCode(t *testing.T, waitErr error, want int) {
	t.Helper()
	got := 0
	if waitErr != nil {
		exitErr, ok := waitErr.(*exec.ExitError)
		if !ok {
			t.Fatalf("退出错误类型=%T，期望 *exec.ExitError", waitErr)
		}
		got = exitErr.ExitCode()
	}
	if got != want {
		t.Fatalf("插件进程退出码=%d，期望 %d", got, want)
	}
}

// realAwaitExit 在预算内等进程退出并返回 Wait 的结果；超时先杀再失败。
func realAwaitExit(t *testing.T, cmd *exec.Cmd, budget time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case waitErr := <-done:
		return waitErr
	case <-time.After(budget):
		_ = cmd.Process.Kill()
		t.Fatalf("进程在 %s 内未退出（疑似永久挂起），已补杀", budget)
		return nil
	}
}
