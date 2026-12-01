//go:build linux

// 真实 cgroup 用例（task-166）：systemd 用户瞬时 scope 施加 MemoryMax=32M +
// MemorySwapMax=0 + OOMPolicy=continue，两个方向都用真实内核事实取证：
//
//  1. 机制面（TestRealCgroupOOMScopeKernelEnforcement）：scope 内先记录
//     memory.max / memory.swap.max，再用 python3 触碰 128 MiB 匿名内存，内核
//     OOM killer 以 SIGKILL 终止它；sh 在 hog 死后把退出状态与 memory.events
//     落进证据。断言 memory.max=33554432、swap.max=0、hog 退出状态 137、
//     oom_kill≥1、scope 目录被 systemd 卸载无残留——限额与 OOM 是内核真实行为。
//  2. 插件面（TestRealCgroupPluginServesWithinBudget）：真实构建的插件二进制在
//     同一 32M 限额的 scope 内被拉起，真实 UDS 握手 + file.list + file.write(1 MiB)
//     + file.read 全链路往返成功，配对 shutdown 后 scope 以退出码 0 结束；同时以
//     握手 hello 上报的生产 pid 取 /proc/<pid>/status 的 VmHWM，断言峰值 RSS 低于
//     32M 内核上限——插件在真实 cgroup 约束内正常服务（设计预算 ≤24 MiB 与限额兼容）。
//
// 方法面说明（不伪造）：file 方法面自身受 8 MiB 内容上限与流式压缩保护，任何单个
// file 方法都无法把进程推过 32M——这不是缺陷而是设计预算（RESOURCE-MODEL 单插件
// ≤24 MiB）；因此方法级「cgroup 超限 → E_UNSUPPORTED」仍由合成用例证明映射，
// 真实物理面由上面两个方向取证。
//
// 依赖 systemd 用户管理器（systemd-run --user）与 python3；环境不具备时 skip 并
// 打印复现命令与原文——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// realCgroupMemoryMax 是瞬时 scope 的内存上限（与任务口径一致）。
	realCgroupMemoryMax = "32M"
	// realCgroupMemoryBytes 是 32M 的字节数，用于核对 scope 内 memory.max 实际生效值。
	realCgroupMemoryBytes = 32 << 20
	// realCgroupHogBytes 是机制面替身触碰的匿名内存：远大于 32M 限额，保证触发内核 OOM。
	realCgroupHogBytes = 128 << 20
	// realCgroupKilledStatus 是 shell 观察到的「子进程被 SIGKILL 终止」退出状态（128+9）。
	realCgroupKilledStatus = 137
	// realCgroupScopeBudget 是等待瞬时 scope 结束的上限。
	realCgroupScopeBudget = 30 * time.Second
)

// realCgroupSupport 是 cgroup 用例依赖的用户态命令绝对路径。
type realCgroupSupport struct {
	systemdRun string
}

// realRequireCgroupSupport 做真实注入前的环境探测：门控、命令、用户会话变量、
// cgroup v2，并在一个一次性 scope 上核对 MemoryMax=32M 确实生效。任何一项不满足
// 都 skip 并打印原因与复现命令，不把环境缺失伪装成通过。
func realRequireCgroupSupport(t *testing.T) realCgroupSupport {
	t.Helper()
	requireRealFault(t)
	support := realCgroupSupport{
		systemdRun: requireBin(t, "systemd-run",
			"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- python3 -c 'a=b\"x\"*(128<<20)'`"),
	}
	requireBin(t, "python3", "复现命令 `python3 -c 'a=b\"x\"*(128<<20)'`")

	if strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")) == "" || strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")) == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；"+
				"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`",
			os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("DBUS_SESSION_BUS_ADDRESS")))
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 cgroup v2 的 memory.max 与 memory.events",
			err, stat.Type))
	}

	// 预检：用户管理器可达，且 scope 上两个内存属性真的落进 cgroup。
	probeUnit := fmt.Sprintf("kore-file-cgroup-probe-%d-%d", os.Getpid(), time.Now().UnixNano())
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+probeUnit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（退出 %v；原文：%s）；"+
				"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			realErrText(err), realLastLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(realCgroupMemoryBytes) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 的 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, realCgroupMemoryBytes, realLastLine(string(out))))
	}
	return support
}

// TestRealCgroupOOMScopeKernelEnforcement 真实 cgroup 内存超限机制：32M scope 内
// python3 触碰 128 MiB → 内核 OOM SIGKILL（退出状态 137、oom_kill≥1），证据全来自
// /sys/fs/cgroup 与 shell 的 wait 状态，不是测试构造。
func TestRealCgroupOOMScopeKernelEnforcement(t *testing.T) {
	support := realRequireCgroupSupport(t)

	dir := t.TempDir()
	evidence := filepath.Join(dir, "evidence.txt")

	command := fmt.Sprintf(`e=%s;cg=/sys/fs/cgroup$(sed -n 's/^0:://p' /proc/self/cgroup);{ echo "cgroup=$cg"; echo "memory.max=$(cat "$cg/memory.max")"; echo "memory.swap.max=$(cat "$cg/memory.swap.max")"; }>"$e";python3 -c 'import os,sys;sys.stdout.write("py_pid=%%d\n"%%os.getpid());sys.stdout.flush();a=bytearray(b"x"*(%d))';st=$?;{ echo "hog_status=$st";awk '/oom_kill/{print "oom_kill="$2}' "$cg/memory.events"; }>>"$e";exit $st`,
		realQuoteShellArg(evidence), realCgroupHogBytes)

	unit := fmt.Sprintf("kore-file-cgroup-oom-%d-%d", os.Getpid(), time.Now().UnixNano())
	cmd := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+unit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", "sh", "-c", command)
	var scopeOutput strings.Builder
	cmd.Stdout = &scopeOutput
	cmd.Stderr = &scopeOutput
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实 cgroup scope 失败：%v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// 证据 1：scope 内替身已记录限额（scope 真的在跑）。
	realWaitEvidenceField(t, evidence, "memory.max", realCgroupScopeBudget)

	// 等待 scope 结束：shell 的退出状态必须是 137（128+SIGKILL）。
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(realCgroupScopeBudget):
		t.Fatalf("真实 cgroup scope 在 %s 内未结束（挂住）：%s", realCgroupScopeBudget, scopeOutput.String())
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != realCgroupKilledStatus {
		t.Fatalf("真实 scope 退出状态 = %v（期望 exit %d）：%s", waitErr, realCgroupKilledStatus, scopeOutput.String())
	}

	// 证据 2：内核事实（全部来自 /sys/fs/cgroup 与 shell 的 wait 状态）。
	fields := realReadEvidence(t, evidence)
	if got := fields["memory.max"]; got != strconv.Itoa(realCgroupMemoryBytes) {
		t.Fatalf("scope 内 memory.max = %q，期望 %d（限额未生效）", got, realCgroupMemoryBytes)
	}
	if got := fields["memory.swap.max"]; got != "0" {
		t.Fatalf("scope 内 memory.swap.max = %q，期望 0（swap 未关闭）", got)
	}
	if got := fields["hog_status"]; got != strconv.Itoa(realCgroupKilledStatus) {
		t.Fatalf("内存 hog 退出状态 = %q，期望 %d（未被 SIGKILL）", got, realCgroupKilledStatus)
	}
	oomKill, err := strconv.Atoi(fields["oom_kill"])
	if err != nil || oomKill < 1 {
		t.Fatalf("memory.events oom_kill = %q（期望 ≥1；证据：%v）", fields["oom_kill"], fields)
	}

	// 证据 3：瞬时 scope 的 cgroup 目录被 systemd 卸载，无残留。
	realRequireScopeRemoved(t, fields["cgroup"])

	t.Logf("真实 cgroup OOM 证据：scope=%s memory.max=%s memory.swap.max=0；"+
		"hog 被 SIGKILL（退出状态 %d，memory.events oom_kill=%d）；scope 无残留",
		unit, fields["memory.max"], realCgroupKilledStatus, oomKill)
}

// TestRealCgroupPluginServesWithinBudget 真实插件二进制在 32M cgroup 限额内全链路
// 服务：握手 + file.list + file.write(1 MiB) + file.read 往返成功、配对 shutdown、
// scope 退出码 0；hello 上报的生产 pid 的 VmHWM 峰值 RSS 低于内核上限。
func TestRealCgroupPluginServesWithinBudget(t *testing.T) {
	support := realRequireCgroupSupport(t)
	binary := realBuildBinary(t)
	root := realRootFixture(t)

	sockDir := realShortSockDir(t)
	sock := filepath.Join(sockDir, "kore.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("监听临时 UDS 失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	unit := fmt.Sprintf("kore-file-cgroup-serve-%d-%d", os.Getpid(), time.Now().UnixNano())
	cmd := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+unit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", binary)
	cmd.Env = append(os.Environ(),
		"KORE_PLUGIN_SOCK="+sock,
		"KORE_LOG_LEVEL=error",
		"KORE_FILE_ROOT="+root,
	)
	var scopeOutput strings.Builder
	cmd.Stdout = &scopeOutput
	cmd.Stderr = &scopeOutput
	if err := cmd.Start(); err != nil {
		_ = ln.Close()
		t.Fatalf("在真实 cgroup scope 内启动插件失败: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	conn, acceptErr := ln.Accept()
	if acceptErr != nil {
		t.Fatalf("接受插件连接失败: %v", acceptErr)
	}
	defer func() { _ = conn.Close() }()

	// 握手：hello 帧里的 pid 是插件自己上报的生产事实（不是测试构造）。
	hello := realHandshakeWith(t, conn)
	var helloParams struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(hello.Params, &helloParams); err != nil || helloParams.PID <= 0 {
		t.Fatalf("hello 上报的 pid 不可用: params=%s err=%v", hello.Params, err)
	}
	pluginPID := helloParams.PID

	// 全链路真实往返：list → write(1 MiB) → read。
	listed := realCallMethod(t, conn, "file.list", json.RawMessage(`{"path":"docs"}`), "r-cg-list")
	if listed.Error != nil {
		t.Fatalf("32M 限额内 file.list 意外报错: %s", listed.Error.Message)
	}
	content := strings.Repeat("kore-file-cgroup-serve-", 47775) // ≈1 MiB
	writeParams := fmt.Sprintf(`{"path":"docs/cg-target.txt","content":%q,"create_if_missing":true}`, content)
	written := realCallMethod(t, conn, "file.write", json.RawMessage(writeParams), "r-cg-write")
	if written.Error != nil {
		t.Fatalf("32M 限额内 file.write 意外报错: %s", written.Error.Message)
	}
	var writeResult struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(written.Result, &writeResult); err != nil || writeResult.Size != int64(len(content)) {
		t.Fatalf("32M 限额内 file.write 结果异常: result=%s err=%v", written.Result, err)
	}
	// 默认读取上限是 1 MiB，显式给到生产契约硬上限 8 MiB 再读。
	readBack := realCallMethod(t, conn, "file.read", json.RawMessage(`{"path":"docs/cg-target.txt","max_bytes":8388608}`), "r-cg-read")
	if readBack.Error != nil {
		t.Fatalf("32M 限额内 file.read 意外报错: %s", readBack.Error.Message)
	}
	var readResult struct {
		Size     int64  `json:"size"`
		Content  string `json:"content"`
		IsBinary bool   `json:"is_binary"`
	}
	if err := json.Unmarshal(readBack.Result, &readResult); err != nil {
		t.Fatalf("file.read 结果解码失败: %v", err)
	}
	if readResult.Size != int64(len(content)) || readResult.Content != content || readResult.IsBinary {
		t.Fatalf("32M 限额内 file.read 内容不一致: size=%d len(content)=%d is_binary=%v",
			readResult.Size, len(readResult.Content), readResult.IsBinary)
	}

	// 证据 1：插件进程峰值 RSS（VmHWM，来自 /proc，内核事实）低于 32M 内核上限。
	hwm := realVmHWM(t, pluginPID)
	if hwm <= 0 || hwm >= realCgroupMemoryBytes {
		t.Fatalf("插件 VmHWM = %d 字节，期望 0 < VmHWM < %d（超出 32M 限额意味着进程早被 OOM）", hwm, realCgroupMemoryBytes)
	}

	// 配对 shutdown：插件优雅退出 → scope 退出码 0。
	realShutdownWithReply(t, conn)
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(realCgroupScopeBudget):
		_ = cmd.Process.Kill()
		t.Fatalf("真实 cgroup scope 在 %s 内未结束（挂住）：%s", realCgroupScopeBudget, scopeOutput.String())
	}
	realRequireExitCode(t, waitErr, 0)

	t.Logf("真实 cgroup 服务证据：scope=%s memory.max=%d；插件 pid=%d 在限额内完成握手 + "+
		"file.list + file.write(%d 字节) + file.read 往返，VmHWM=%d 字节 < 32M 上限，scope 退出码 0",
		unit, realCgroupMemoryBytes, pluginPID, len(content), hwm)
}

// realVmHWM 读取 /proc/<pid>/status 的 VmHWM（峰值 RSS，单位 kB）。
func realVmHWM(t *testing.T, pid int) int64 {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatalf("读 /proc/%d/status 失败：%v", pid, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				t.Fatalf("VmHWM 行形状异常：%q", line)
			}
			kb, convErr := strconv.ParseInt(fields[1], 10, 64)
			if convErr != nil {
				t.Fatalf("VmHWM 解析失败：%q", line)
			}
			return kb << 10
		}
	}
	t.Fatalf("/proc/%d/status 无 VmHWM 行", pid)
	return 0
}

// realRequireScopeRemoved 等待瞬时 scope 的 cgroup 目录被 systemd 卸载（无残留）。
func realRequireScopeRemoved(t *testing.T, cgroupPath string) {
	t.Helper()
	rel := strings.TrimPrefix(strings.TrimSpace(cgroupPath), "/")
	if rel == "" {
		t.Fatalf("scope 未记录 cgroup 路径")
	}
	deadline := time.Now().Add(realCgroupScopeBudget)
	for {
		if _, err := os.Stat(filepath.Join("/sys/fs/cgroup", rel)); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("瞬时 scope 的 cgroup 目录 %s 未被 systemd 卸载（残留）", rel)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// realQuoteShellArg 把路径单引号转义，嵌入 sh 命令时保持字面量。
func realQuoteShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// realReadEvidence 把证据文件读出并解析成 map（缺失键由调用方断言报错）。
func realReadEvidence(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取证据文件 %s 失败：%v", path, err)
	}
	return realParseEvidence(string(data))
}

// realWaitEvidenceField 等待证据文件里出现 key= 行并返回其值。
// scope 启动需要时间：文件尚不存在按「还没写出来」处理，超时才硬失败。
func realWaitEvidenceField(t *testing.T, path, key string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if data, err := os.ReadFile(path); err == nil {
			fields := realParseEvidence(string(data))
			if value, ok := fields[key]; ok {
				return value
			}
			lastErr = fmt.Errorf("证据文件尚无 %s= 行（现有键：%v）", key, realEvidenceKeys(fields))
		} else if os.IsNotExist(err) {
			lastErr = fmt.Errorf("证据文件尚未写出：%v", err)
		} else {
			t.Fatalf("读取证据文件 %s 失败：%v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待证据 %s 超时（%s）：%v", key, timeout, lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// realParseEvidence 把 "k=v" 行解析成 map（等待与严格读取共用）。
func realParseEvidence(text string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok && key != "" {
			fields[key] = value
		}
	}
	return fields
}

// realEvidenceKeys 列出证据键（用于失败信息）。
func realEvidenceKeys(fields map[string]string) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	return keys
}
