package update

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// newQuietService 构造只带静默 logger 的 Service：finishAfterInstall 会记日志，
// 生产路径由 NewService 保证 logger 非 nil。
func newQuietService() *Service {
	return &Service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// TestFinishAfterInstallManualWithoutHook 钉住旧路径：没有注入自动交接钩子
// （Windows / 非 systemd / 测试装配）时，替换完成后仍提示手动重启，
// handoff 为空 —— 前端据此继续显示「立即重启以生效」按钮。
func TestFinishAfterInstallManualWithoutHook(t *testing.T) {
	s := newQuietService()
	task := &Task{ID: "t1", Kind: "update"}
	s.finishAfterInstall(context.Background(), task, "已更新到 v1.2.3（上一版本已备份，可回滚）")

	snap := task.Snapshot()
	if !snap.Done || snap.Phase != "done" || snap.Percent != 100 {
		t.Fatalf("任务应已完成: %+v", snap)
	}
	if snap.Handoff != "" {
		t.Fatalf("未注入钩子时不应标记 handoff，实际 %q", snap.Handoff)
	}
	if !strings.Contains(snap.Message, "重启服务后生效") {
		t.Fatalf("应保留手动重启提示，实际 %q", snap.Message)
	}
}

// TestFinishAfterInstallAutoHandoffOK 钉住自动无感交接成功的状态：
// handoff=ok 且文案说明服务未中断 —— 前端轮询到它就直接等新进程刷新。
func TestFinishAfterInstallAutoHandoffOK(t *testing.T) {
	s := newQuietService()
	called := false
	s.SetAutoHandoff(func(ctx context.Context) error {
		called = true
		return nil
	})
	task := &Task{ID: "t2", Kind: "update"}
	s.finishAfterInstall(context.Background(), task, "已更新到 v1.2.3（上一版本已备份，可回滚）")

	if !called {
		t.Fatal("注入的自动交接钩子应被调用")
	}
	snap := task.Snapshot()
	if !snap.Done || snap.Failed {
		t.Fatalf("交接成功时任务应成功结束: %+v", snap)
	}
	if snap.Handoff != "ok" {
		t.Fatalf("handoff 应为 ok，实际 %q", snap.Handoff)
	}
	if !strings.Contains(snap.Message, "新进程已接手") || !strings.Contains(snap.Message, "服务未中断") {
		t.Fatalf("文案应说明无感切换完成，实际 %q", snap.Message)
	}
}

// TestFinishAfterInstallAutoHandoffFailed 钉住自动交接失败时的语义：
// 文件已落盘（任务不算失败），handoff=failed，文案说明当前进程继续服务、
// 可手动重启 —— 自动流程里没人盯着，失败的交接绝不能把正在服务的进程退掉。
func TestFinishAfterInstallAutoHandoffFailed(t *testing.T) {
	s := newQuietService()
	s.SetAutoHandoff(func(ctx context.Context) error {
		return errors.New("新进程 30s 内没有就绪")
	})
	task := &Task{ID: "t3", Kind: "update"}
	s.finishAfterInstall(context.Background(), task, "已更新到 v1.2.3（上一版本已备份，可回滚）")

	snap := task.Snapshot()
	if !snap.Done || snap.Failed {
		t.Fatalf("文件已替换，交接失败不应把任务标成失败: %+v", snap)
	}
	if snap.Handoff != "failed" {
		t.Fatalf("handoff 应为 failed，实际 %q", snap.Handoff)
	}
	if !strings.Contains(snap.Message, "新进程 30s 内没有就绪") || !strings.Contains(snap.Message, "当前进程继续服务") {
		t.Fatalf("文案应带上失败原因并说明继续服务，实际 %q", snap.Message)
	}
}

// TestFinishAfterInstallAutoHandoffPendingVisible 钉住交接进行中时任务对外可见的状态：
// handoff=pending、phase=switching —— 前端轮询到它就直接转入「等新进程」，
// 即使交接成功后老进程立刻关闭监听、新进程内存里查不到这个任务。
func TestFinishAfterInstallAutoHandoffPendingVisible(t *testing.T) {
	s := newQuietService()
	var seen *Task
	s.SetAutoHandoff(func(ctx context.Context) error {
		// 钩子执行期间（交接正在发生）任务应已落 pending。
		seen = s.task.Snapshot()
		return nil
	})
	task := &Task{ID: "t5", Kind: "update"}
	s.task = task
	s.finishAfterInstall(context.Background(), task, "已更新到 v1.2.3（上一版本已备份，可回滚）")

	if seen == nil || seen.Handoff != "pending" || seen.Phase != "switching" {
		t.Fatalf("交接进行中任务应为 pending/switching，实际 %+v", seen)
	}
	if seen.Done {
		t.Fatal("交接进行中不应标为已完成")
	}
	snap := task.Snapshot()
	if snap.Handoff != "ok" || !snap.Done {
		t.Fatalf("交接结束后应为 ok/done，实际 %+v", snap)
	}
}

// TestFinishAfterInstallRollbackMessage 确认回滚复用同一条收尾逻辑：
// 文案用「已回滚到」而不是「已更新到」。
func TestFinishAfterInstallRollbackMessage(t *testing.T) {
	s := newQuietService()
	s.SetAutoHandoff(func(ctx context.Context) error { return nil })
	task := &Task{ID: "t4", Kind: "rollback"}
	s.finishAfterInstall(context.Background(), task, "已回滚到 v1.1.2")

	snap := task.Snapshot()
	if snap.Handoff != "ok" || !strings.Contains(snap.Message, "已回滚到 v1.1.2") {
		t.Fatalf("回滚收尾文案或 handoff 不符: %+v", snap)
	}
}
