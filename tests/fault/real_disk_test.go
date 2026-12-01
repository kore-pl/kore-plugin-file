//go:build linux

// 真实 ENOSPC 用例（task-166）：user+mount 命名空间内 1 MiB tmpfs 被写满，
// 真实内核 ENOSPC 打在 file.write 与 file.upload 两个生产写面上。
//
// 挂 tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
//
// 为什么不用 /dev/full：fileop 的写入目标必须通过根目录沙箱解析（ResolveTarget
// 不允许写到根外），原子写的临时文件也必须落在目标目录——/dev/full 无法成为写路径；
// 因此用 tmpfs 配额制造真实内核 ENOSPC。
//
// 子用例断言（生产路径）：
//  1. 控制组：statfs 容量 ≤2 MiB 且对满载文件系统的新建小文件写入必得 ENOSPC
//     （证明限额真实生效，不是目录权限之类的旁路）；
//  2. file.write：2 MiB 内容写入满载 tmpfs → E_INTERNAL + 内核 errno 原文
//     "no space left on device" + 「磁盘剩余空间」处置建议；目标文件零半写、
//     临时文件（.kore-file-*.tmp）零残留；
//  3. file.upload：同一满载面再打 upload → 同样 E_INTERNAL + errno 原文，
//     目标目录零残留。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-file/internal/fileop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 1 MiB tmpfs 的根目录。
	realENOSPCChildEnv = "KORE_REAL_FILE_ENOSPC_DIR"

	// realENOSPCChildCase 是子用例过滤表达式：父进程复跑同一二进制时只跑它。
	realENOSPCChildCase = "^TestRealENOSPCWriteNoHalfWrite$"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与种子目录，远小于一次 2 MiB 写入。
	realENOSPCTmpfsSize = "1m"

	// realENOSPCWriteBytes 是 file.write 注入的内容字节数（2 MiB ≫ 1 MiB 限额）。
	realENOSPCWriteBytes = 2 << 20

	// realENOSPCUploadBytes 是 file.upload 注入的文件字节数（1 MiB ≫ 剩余空间）。
	realENOSPCUploadBytes = 1 << 20
)

// TestRealENOSPCWriteNoHalfWrite 真实 ENOSPC：1 MiB tmpfs 被真实写满后，
// 生产 file.write / file.upload 撞上内核 ENOSPC → errno 可读 + 零半写。
func TestRealENOSPCWriteNoHalfWrite(t *testing.T) {
	requireRealFault(t)
	if rootDir := os.Getenv(realENOSPCChildEnv); rootDir != "" {
		realENOSPCChildAssertions(t, rootDir)
		return
	}

	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=1m tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=2048'`")
	sh := requireBin(t, "sh", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=1m tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=2048'`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 1 MiB tmpfs、写 2 MiB 撞满、再新建小文件被内核拒绝。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=2048 2>/dev/null
if echo x > "$1/probe.txt" 2>/dev/null; then rm -f "$1/probe.txt"; echo PROBE-NOT-FULL; exit 99; fi
echo PROBE-ENOSPC-OK`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr != nil || !strings.Contains(string(probeOut), "PROBE-ENOSPC-OK") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			realErrText(probeErr)+"；原文："+realLastLine(string(probeOut))+
			"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=1m tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=2048'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产写路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, realENOSPCChildCase)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	// 退出码 0 不足以证明实跑：必须命中子用例且没被 skip（-run 未命中也是 exit 0）。
	if strings.Contains(string(childOut), "--- SKIP") ||
		!strings.Contains(string(childOut), "--- PASS: "+strings.Trim(realENOSPCChildCase, "^$")) ||
		!strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有真实 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		realLastLine(string(childOut)))
}

// realENOSPCChildAssertions 是命名空间内的子用例：在已挂 1 MiB tmpfs 的根目录上走
// 生产 file.write / file.upload 的真实写路径，断言内核 ENOSPC 被读成可读错误且零半写。
func realENOSPCChildAssertions(t *testing.T, rootDir string) {
	t.Helper()

	// 证据 0：根目录容量确实是 1 MiB 级 tmpfs（限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(rootDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", rootDir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 2<<20 {
		t.Fatalf("根目录容量 = %d 字节，期望 ≤2 MiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 生产写面的初始形态：docs 目录先建好，让失败打在「生产真正写数据」的路径上，
	// 而不是打在 mkdir 上。
	if err := os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755); err != nil {
		t.Fatalf("造 docs 目录失败：%v", err)
	}

	// 把 tmpfs 写满：向单个文件追加 4 KiB 块直到内核拒绝（不耗尽 inode，只耗尽数据块）。
	realFillUntilFull(t, rootDir)
	probePath := filepath.Join(rootDir, "kernel-probe.txt")
	probeErr := os.WriteFile(probePath, []byte("probe"), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(probeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：满载 tmpfs 上的新建文件写入未返回 ENOSPC，而是 %v", probeErr)
	}

	// 写面 1：file.write 的 2 MiB 原子写 → CreateTemp 成功（inode 有余）、WriteString
	// 撞内核 ENOSPC → E_INTERNAL + errno 原文；失败清理临时文件，目标零半写。
	content := strings.Repeat("kore-file-enospc-", 123842) // > 2 MiB
	if len(content) < realENOSPCWriteBytes {
		t.Fatalf("测试内容构造不足 %d 字节：实际 %d", realENOSPCWriteBytes, len(content))
	}
	content = content[:realENOSPCWriteBytes]
	writeParams := fmt.Sprintf(`{"path":"docs/target.txt","content":%q,"create_if_missing":true}`, content)
	result, werr := fileop.Call("file.write", json.RawMessage(writeParams), rootDir, nil)
	if werr == nil {
		t.Fatalf("满载 tmpfs 上 file.write 不应成功（结果=%s）", result)
	}
	if werr.Code != pluginapi.E_INTERNAL {
		t.Fatalf("file.write 错误码=%q，期望 E_INTERNAL（message=%q）", werr.Code, werr.Message)
	}
	if !strings.Contains(werr.Message, "no space left on device") {
		t.Fatalf("file.write 错误信息 %q 未含内核 ENOSPC 原文 no space left on device", werr.Message)
	}
	if !strings.Contains(werr.Message, "磁盘剩余空间") {
		t.Fatalf("file.write 错误信息 %q 未含「磁盘剩余空间」处置建议", werr.Message)
	}
	if strings.Contains(werr.Message, rootDir) {
		t.Fatalf("file.write 错误信息泄露宿主绝对路径：%q", werr.Message)
	}
	if _, statErr := os.Stat(filepath.Join(rootDir, "docs", "target.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("file.write 失败后目标不得存在（零半写）：stat=%v", statErr)
	}
	if residue := realTempResidue(t, filepath.Join(rootDir, "docs")); len(residue) != 0 {
		t.Fatalf("file.write 失败后临时文件零残留，实际 %v", residue)
	}

	// 写面 2：file.upload 的同一满载面 → 同样 E_INTERNAL + errno 原文，目标目录零残留。
	payload := make([]byte, realENOSPCUploadBytes)
	for i := range payload {
		payload[i] = byte('A' + i%26)
	}
	uploadParams := fmt.Sprintf(`{"path":"docs","filename":"up.bin","data_base64":%q,"overwrite":true}`,
		base64.StdEncoding.EncodeToString(payload))
	result, uerr := fileop.Call("file.upload", json.RawMessage(uploadParams), rootDir, nil)
	if uerr == nil {
		t.Fatalf("满载 tmpfs 上 file.upload 不应成功（结果=%s）", result)
	}
	if uerr.Code != pluginapi.E_INTERNAL {
		t.Fatalf("file.upload 错误码=%q，期望 E_INTERNAL（message=%q）", uerr.Code, uerr.Message)
	}
	if !strings.Contains(uerr.Message, "no space left on device") {
		t.Fatalf("file.upload 错误信息 %q 未含内核 ENOSPC 原文 no space left on device", uerr.Message)
	}
	if residue := realTempResidue(t, filepath.Join(rootDir, "docs")); len(residue) != 0 {
		t.Fatalf("file.upload 失败后临时文件零残留，实际 %v", residue)
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组新建文件写入 → ENOSPC；"+
		"file.write 2 MiB → E_INTERNAL（%q）；目标零半写、临时零残留；"+
		"file.upload 1 MiB → E_INTERNAL（%q）、目录零残留",
		totalBytes, werr.Message, uerr.Message)
}

// realFillUntilFull 向 tmpfs 单文件追加 4 KiB 块直到内核拒绝；上限 1024 次
// （4 KiB × 1024 = 4 MiB ≫ 1 MiB 限额的 4 倍余量），超限说明限额未生效，按硬失败处理。
func realFillUntilFull(t *testing.T, dir string) {
	t.Helper()
	filler := filepath.Join(dir, "filler.bin")
	chunk := make([]byte, 4096)
	for attempt := 0; attempt < 1024; attempt++ {
		file, err := os.OpenFile(filler, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			if errors.Is(err, syscall.ENOSPC) {
				return // 连新建/打开都被拒绝：文件系统已满
			}
			t.Fatalf("打开填充文件失败：%v", err)
		}
		_, writeErr := file.Write(chunk)
		_ = file.Close()
		if writeErr != nil {
			if errors.Is(writeErr, syscall.ENOSPC) {
				return
			}
			t.Fatalf("填充 tmpfs 失败：%v", writeErr)
		}
	}
	t.Fatalf("追加 1024 次 4 KiB 后 tmpfs 仍未写满（限额未生效）")
}

// realTempResidue 列出目录下 atomicWrite 临时文件（.kore-file-*.tmp）的残留。
func realTempResidue(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s 失败：%v", dir, err)
	}
	residue := make([]string, 0, 2)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".kore-file-") && strings.HasSuffix(entry.Name(), ".tmp") {
			residue = append(residue, entry.Name())
		}
	}
	return residue
}

// realErrText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func realErrText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// realLastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func realLastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
