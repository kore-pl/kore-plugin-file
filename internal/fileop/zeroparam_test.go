package fileop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// zeroParamWriteFake 是 file.write 的 fakeExec 级替身：只拦截 Write，
// 其余执行面方法继承 realFS，但本用例的调用路径不会触发它们（路径解析对
// t.TempDir() 只读）。真实写盘被 fake 截获，因此不创建/修改任何测试目录外的文件，
// 不执行命令、不联网、不需要 root（G-29）。
type zeroParamWriteFake struct {
	realFS
	writes []zeroParamWriteCall
}

type zeroParamWriteCall struct {
	abs             string
	content         string
	createIfMissing bool
}

func (f *zeroParamWriteFake) Write(abs, content string, createIfMissing bool) (WriteData, error) {
	f.writes = append(f.writes, zeroParamWriteCall{abs: abs, content: content, createIfMissing: createIfMissing})
	return WriteData{Size: int64(len(content)), ModTime: time.Now(), Created: true}, nil
}

// TestWriteZeroParamUsesFakeExecutor 是 G-33 规则 A1（写操作零参数不得返回
// E_INVALID）的 in-process 回归证明。
//
// 为什么用 file.write 的最小参数形态：file 插件没有「无需目标即可写」的方法——
// path 是不可约的写入目标，猜一个路径会把内容写到用户没指定的位置（与站点插件
// 不能猜域名同理）。这里把除目标外的所有参数都取 JSON/Go 零值：content 为空串、
// create_if_missing 为 false，即「零可选参数写入空文件」。经与真实请求同一入口
// Call() 传入 fakeExec 级替身，断言：
//   - 结果不是 E_INVALID（A1 要消灭的失效模式：用户按默认动作点一下就被判参数非法）；
//   - 调用真的到达执行面（fake 收到一次 Write），不是被参数校验挡回来的假成功；
//   - 写入目标是 t.TempDir() 下的受控路径，且 fake 替身没有真的落盘。
func TestWriteZeroParamUsesFakeExecutor(t *testing.T) {
	root := t.TempDir()
	fake := &zeroParamWriteFake{}

	// 零可选参数：只有不可约的目标 path；content / create_if_missing 均为零值。
	result, perr := Call("file.write", json.RawMessage(`{"path":"zero-param.txt"}`), root, fake)
	if perr != nil {
		if perr.Code == pluginapi.E_INVALID {
			t.Fatalf("写操作零可选参数返回 E_INVALID（A1 违规）: %s %s", perr.Code, perr.Message)
		}
		t.Fatalf("零参数写返回不允许的错误: %s %s", perr.Code, perr.Message)
	}

	var written WriteResult
	if err := json.Unmarshal(result, &written); err != nil {
		t.Fatalf("解析零参数写结果失败: %v (%s)", err, result)
	}
	if written.Path != "zero-param.txt" || written.Size != 0 {
		t.Fatalf("零参数写结果异常: %+v", written)
	}

	// 证明真的走到了执行面，而不是在参数校验阶段被吞掉后回了个空成功。
	if len(fake.writes) != 1 {
		t.Fatalf("fake 执行面收到 %d 次 Write，期望 1 次", len(fake.writes))
	}
	wantAbs := filepath.Join(root, "zero-param.txt")
	got := fake.writes[0]
	if got.abs != wantAbs || got.content != "" || got.createIfMissing {
		t.Fatalf("fake 收到的写入参数异常: abs=%q content=%q createIfMissing=%v，期望 abs=%q content 空、createIfMissing=false",
			got.abs, got.content, got.createIfMissing, wantAbs)
	}

	// 证明是 fake 替身生效：受控路径下没有真的生成文件，未触碰真实系统状态。
	if _, err := os.Lstat(wantAbs); !os.IsNotExist(err) {
		t.Fatalf("fake 替身不应真的落盘，实际 stat 结果: %v", err)
	}
}
