//go:build linux

// 真实 SIGKILL 用例（task-166）：真实构建的插件二进制作为真实子进程被外部 kill -9。
//
// 观测语义：进程被 SIGKILL 后，内核侧调用方收到连接关闭/读超时，对应协议 E_UPSTREAM
// （"插件进程无响应/崩溃/连接中断"）。断言：
//  1. kill 前同一条真实 UDS 连接上 file.list 完整往返成功（证明进程真的在服务，
//     故障断言不是「永远失败」的假通过）；
//  2. kill -9 后进程以 SIGKILL 信号终止（WaitStatus.Signaled + 信号 9）；
//  3. 同一连接上再发 file.write 读不到任何响应帧（超时/关闭类错误）→ E_UPSTREAM 语义；
//  4. 在途 compress 被 kill 打断时，归档目标要么不存在、要么是完整可解析的 zip
//     （atomicWrite 的 temp+rename 原子契约在真实 kill -9 下零半归档）。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestRealKillPluginProcessSigkillNoResponse 真实 kill -9：插件二进制子进程被信号
// 终止后同一 UDS 连接不再有响应帧（E_UPSTREAM 语义），且 kill 前 file.list 真实往返成功。
func TestRealKillPluginProcessSigkillNoResponse(t *testing.T) {
	requireRealFault(t)
	binary := realBuildBinary(t)
	root := realRootFixture(t)

	cmd, accept := realStartPlugin(t, binary, root)
	conn := accept()
	defer func() { _ = conn.Close() }()
	realHandshakeWith(t, conn)

	// 证据 1：kill 前 file.list 真实往返成功（进程确实在服务，不是空壳）。
	response := realCallMethod(t, conn, "file.list", json.RawMessage(`{"path":"docs"}`), "r-kill-sanity")
	if response.Error != nil {
		t.Fatalf("kill 前 file.list 意外报错: %s", response.Error.Message)
	}
	var listed struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(response.Result, &listed); err != nil || listed.Count < 1 {
		t.Fatalf("kill 前 file.list 结果异常: result=%s err=%v", response.Result, err)
	}

	// 真实注入：外部 SIGKILL（kill -9）真实子进程。
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("发送 SIGKILL(kill -9) 失败: %v", err)
	}
	realRequireSignaled(t, realAwaitExit(t, cmd, realExitBudget))

	// 证据 2：kill 后同一连接上 file.write 读不到响应帧（超时/关闭 → E_UPSTREAM 语义）。
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id-killed", ReqID: "r-killed",
		Method: "file.write", Params: json.RawMessage(`{"path":"docs/after-kill.txt","content":"x"}`),
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	writeErr := pluginapi.WriteJSON(conn, request)
	_ = writeErr // kill 后写失败属预期表现，关键是下面读不到响应
	payload, readErr := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	_ = payload
	if readErr == nil {
		t.Fatal("插件被 kill -9 后仍读到响应帧，违背 E_UPSTREAM 故障隔离预期")
	}
	if !realIsTimeoutOrClosed(readErr) {
		t.Fatalf("读错误类型异常（非超时/关闭/EOF）: %v", readErr)
	}
	_ = conn.SetDeadline(time.Time{})
	t.Logf("真实 kill -9 证据：进程被信号 9 终止（WaitStatus.Signaled）；kill 前 file.list 往返 count=%d；"+
		"kill 后同连接读错误=%v → E_UPSTREAM 语义", listed.Count, readErr)
}

// TestRealKillDuringCompressTargetIntegrity 在途 compress 被 kill -9 打断：归档目标
// 零半归档（不存在或完整可解析），atomicWrite 原子契约在真实信号终止下成立。
func TestRealKillDuringCompressTargetIntegrity(t *testing.T) {
	requireRealFault(t)
	binary := realBuildBinary(t)
	root := realRootFixture(t)

	// 造一个真实大源树：256 个 48 KiB 混合内容文件（约 12 MiB），让压缩有真实耗时。
	big := filepath.Join(root, "docs", "big")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatalf("造 big 源目录失败: %v", err)
	}
	block := strings.Repeat("kore-file-real-fault-", 2300) // ≈48 KiB
	for i := range 256 {
		name := filepath.Join(big, fmt.Sprintf("part-%03d.dat", i))
		if err := os.WriteFile(name, []byte(fmt.Sprintf("%04d|%s", i, block)), 0o644); err != nil {
			t.Fatalf("造大源文件失败: %v", err)
		}
	}

	cmd, accept := realStartPlugin(t, binary, root)
	conn := accept()
	defer func() { _ = conn.Close() }()
	realHandshakeWith(t, conn)

	// 发起在途 compress，给压缩留 120ms 后 kill -9：无论 kill 落在压缩前/中/后，
	// 目标「不存在或完整 zip」的不变式都必须成立。
	params := `{"paths":["docs/big"],"archive_path":"docs/big.zip","format":"zip"}`
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id-kill-mid", ReqID: "r-kill-mid",
		Method: "file.compress", Params: json.RawMessage(params),
	}
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		t.Fatalf("写 file.compress 请求失败: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("发送 SIGKILL(kill -9) 失败: %v", err)
	}
	realRequireSignaled(t, realAwaitExit(t, cmd, realExitBudget))

	// 不变式：目标要么不存在，要么是完整可解析的 zip（temp+rename 原子契约）。
	target := filepath.Join(root, "docs", "big.zip")
	info, statErr := os.Stat(target)
	switch {
	case os.IsNotExist(statErr):
		t.Logf("真实 kill -9（在途 compress）证据：进程被信号 9 终止；归档目标 %s 不存在（压缩未完成即终止，零半归档）", target)
	case statErr != nil:
		t.Fatalf("stat 归档目标失败: %v", statErr)
	default:
		reader, openErr := zip.OpenReader(target)
		if openErr != nil {
			t.Fatalf("归档目标存在但不是完整 zip（原子契约被破坏，size=%d）：%v", info.Size(), openErr)
		}
		defer func() { _ = reader.Close() }()
		// 257 = 源目录自身 1 条目录条目 + 256 个文件条目（writeZip 的目录条目契约）。
		if len(reader.File) != 257 {
			t.Fatalf("归档条目数=%d，期望 257（半归档冒充完整）", len(reader.File))
		}
		t.Logf("真实 kill -9（在途 compress）证据：进程被信号 9 终止；kill 已晚于压缩完成，归档完整可解析（%d 条目）", len(reader.File))
	}
}
