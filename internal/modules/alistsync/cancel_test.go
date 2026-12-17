package alistsync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
)

// TestQueuedFileSkippedByConfigCancelAndNotEnqueued 排队文件（尚未提交、无进度项）
// 在配置级停止标记下被 worker 跳过：不算失败、不入重试队列、不进守护内存表。
func TestQueuedFileSkippedByConfigCancelAndNotEnqueued(t *testing.T) {
	as, queue, daemon, copies := newTestSync(t, true)
	defer ClearConfigCancelAll(as.config.ID)

	CancelConfigAll(as.config.ID) // 「停止该配置全部」：0 个在途，仅置配置级标记

	f := alist.AlistPath{FullPath: "/src/a.mkv", Name: "a.mkv", Size: 100}
	ok, skip, stopped, err := as.copyOne(t.Context(), PairConfig{Src: "/src", Dst: "/dst"}, f)
	if err != nil {
		t.Fatalf("停止的排队文件不应报错: %v", err)
	}
	if ok || skip {
		t.Fatalf("排队文件应记为手动停止，got ok=%v skip=%v", ok, skip)
	}
	if !stopped {
		t.Fatal("copyOne 应返回 stopped=true")
	}
	if *copies != 0 {
		t.Fatalf("不应提交复制，got %d 次", *copies)
	}
	tasks, err := queue.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("停止的排队文件不得入重试队列，got %+v", tasks)
	}
	daemon.activeMu.RLock()
	n := len(daemon.activeTasks)
	daemon.activeMu.RUnlock()
	if n != 0 {
		t.Fatalf("守护内存表应无任务，got %d", n)
	}
	if progress := ListCopyProgress(); len(progress) != 0 {
		t.Fatalf("排队文件被跳过不应产生进度项，got %+v", progress)
	}
}

// TestPerFileCancelSkipsBeforeSubmit 单文件停止（进度卡片按钮）：进度项在案时
// 受理，worker 提交前跳过；进度项随复制生命周期销毁，不残留到下一轮。
func TestPerFileCancelSkipsBeforeSubmit(t *testing.T) {
	as, queue, _, copies := newTestSync(t, true)

	SetCopyProgress(as.config.ID, "b.mkv", 0, 0) // 模拟进度卡片已出现
	defer ClearCopyProgress(as.config.ID, "b.mkv")
	if !RequestFileCancel(as.config.ID, "b.mkv") {
		t.Fatal("在途文件应受理停止请求")
	}

	f := alist.AlistPath{FullPath: "/src/dir/b.mkv", Name: "b.mkv", Size: 100}
	ok, skip, stopped, err := as.copyOne(t.Context(), PairConfig{Src: "/src", Dst: "/dst"}, f)
	if err != nil {
		t.Fatalf("停止的文件不应报错: %v", err)
	}
	if ok || skip || !stopped {
		t.Fatalf("应记为手动停止，got ok=%v skip=%v stopped=%v", ok, skip, stopped)
	}
	if *copies != 0 {
		t.Fatalf("不应提交复制，got %d 次", *copies)
	}
	tasks, err := queue.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("停止的文件不得入重试队列，got %+v", tasks)
	}
	if progress := ListCopyProgress(); len(progress) != 0 {
		t.Fatalf("复制终止后进度项应消失，got %+v", progress)
	}
}

// TestStopAllForConfigMarksInFlightAndFlag 「停止该配置全部」：在途文件逐个置
// 停止标记（不误伤其他配置）、置配置级标记（排队跳过）；不在复制的文件不受理。
func TestStopAllForConfigMarksInFlightAndFlag(t *testing.T) {
	SetCopyProgress("cfg-x", "1.mkv", 50, 0)
	SetCopyProgress("cfg-x", "2.mkv", 10, 0)
	SetCopyProgress("cfg-y", "3.mkv", 0, 0)
	defer func() {
		ClearCopyProgress("cfg-x", "1.mkv")
		ClearCopyProgress("cfg-x", "2.mkv")
		ClearCopyProgress("cfg-y", "3.mkv")
		ClearConfigCancelAll("cfg-x")
	}()

	if n := CancelConfigAll("cfg-x"); n != 2 {
		t.Fatalf("应标记 2 个在途文件，got %d", n)
	}
	if !IsCopyCanceled("cfg-x", "1.mkv") || !IsCopyCanceled("cfg-x", "2.mkv") {
		t.Fatal("cfg-x 的在途文件应全部收到停止标记")
	}
	if IsCopyCanceled("cfg-y", "3.mkv") {
		t.Fatal("停止 cfg-x 不得误伤 cfg-y")
	}
	if !IsConfigCancelAll("cfg-x") {
		t.Fatal("应置配置级停止标记（排队文件跳过依据）")
	}
	if IsConfigCancelAll("cfg-y") {
		t.Fatal("cfg-y 不应被置标记")
	}
	if RequestFileCancel("cfg-x", "nope.mkv") {
		t.Fatal("不在复制中的文件不得受理停止请求")
	}
	ClearConfigCancelAll("cfg-x")
	if IsConfigCancelAll("cfg-x") {
		t.Fatal("ClearConfigCancelAll 后标记应清除")
	}
}

// TestCancelDuringWaitCallsServerCancel 等待裁决中停止：经 undone 表按文件名
// 绑定 tid 后请求服务端取消（httptest 桩断言 cancel 端点被调用），并清理残留目标。
func TestCancelDuringWaitCallsServerCancel(t *testing.T) {
	var cancelHits []string
	var removes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"base_path":"/","id":1}}`))
		case "/api/fs/get":
			w.Write([]byte(`{"code":404,"message":"object not found"}`))
		case "/api/fs/remove":
			removes++
			w.Write([]byte(`{"code":200,"message":"ok","data":{}}`))
		case "/api/admin/task/copy/undone":
			w.Write([]byte(`{"code":200,"message":"ok","data":[{"id":"srv-1","name":"copy [/src](/src/a.mkv) to [/dst](/dst/a.mkv)","state":"RUNNING","progress":30}]}`))
		case "/api/admin/task/offline_download/cancel", "/api/admin/task/upload/cancel":
			// 非本类型任务：按“不存在”返回（isNotFoundMessage 免重试）
			w.Write([]byte(`{"code":404,"message":"task not found"}`))
		case "/api/admin/task/copy/cancel":
			cancelHits = append(cancelHits, r.URL.RawQuery)
			w.Write([]byte(`{"code":200,"message":"ok","data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := alist.GetClient(srv.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)

	done, stopped := waitCopyDoneWith(t.Context(), client, logger, "cfg-z", "/src/a.mkv", "/dst/a.mkv", "a.mkv", 100, "", func() bool { return true })
	if !stopped || done {
		t.Fatalf("应返回手动停止结论，got done=%v stopped=%v", done, stopped)
	}
	if len(cancelHits) != 1 {
		t.Fatalf("应恰好调用一次 copy cancel 端点，got %v", cancelHits)
	}
	if !strings.Contains(cancelHits[0], "tid=srv-1") {
		t.Fatalf("cancel 应携带绑定到的服务端 tid，got %q", cancelHits[0])
	}
	if removes != 1 {
		t.Fatalf("停止后应清理残留目标 1 次，got %d", removes)
	}
}

// TestCancelDuringWaitServerCancelFailureIsNotError 服务端取消失败仅记日志，
// 停止结论不变（不算错误，不入重试队列由调用方保证）。
func TestCancelDuringWaitServerCancelFailureIsNotError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"base_path":"/","id":1}}`))
		case "/api/fs/get":
			w.Write([]byte(`{"code":404,"message":"object not found"}`))
		case "/api/fs/remove":
			w.Write([]byte(`{"code":200,"message":"ok","data":{}}`))
		case "/api/admin/task/copy/undone":
			w.Write([]byte(`{"code":200,"message":"ok","data":[{"id":"srv-1","name":"copy [/src](/src/a.mkv) to [/dst](/dst/a.mkv)","state":"RUNNING"}]}`))
		default:
			// 所有 cancel 端点全部按“不存在”失败（isNotFoundMessage 免退避重试）
			w.Write([]byte(`{"code":404,"message":"task not found"}`))
		}
	}))
	defer srv.Close()

	client, err := alist.GetClient(srv.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)

	done, stopped := waitCopyDoneWith(t.Context(), client, logger, "cfg-z", "/src/a.mkv", "/dst/a.mkv", "a.mkv", 100, "", func() bool { return true })
	if !stopped || done {
		t.Fatalf("服务端取消失败仍应返回停止结论，got done=%v stopped=%v", done, stopped)
	}
}

// purgeOtherDaemons 测试隔离：把先前测试遗留的守护实例移出存活表，
// 避免 CancelTaskFromDaemons 对已关闭的 httptest 服务端发起无谓重试。
// 当前测试自己的守护保留在表内，生产接线（全表遍历）仍被真实执行。
func purgeOtherDaemons(keep *RetryDaemon) {
	liveDaemonsMu.Lock()
	defer liveDaemonsMu.Unlock()
	for d := range liveDaemons {
		if d != keep {
			delete(liveDaemons, d)
		}
	}
}

// TestRunningQueueTaskCancelNoReEnqueue running 队列任务取消：移出守护内存表
// （不再重排）、落库 canceled；新守护恢复不复活 canceled 任务。
func TestRunningQueueTaskCancelNoReEnqueue(t *testing.T) {
	as, queue, daemon, copies := newTestSync(t, true)
	task := &SyncTask{
		ID: "/dst/r.mkv", SyncConfigID: as.config.ID,
		SrcPath: "/src/r.mkv", DstPath: "/dst/r.mkv",
		State: "running", AlistTaskID: "srv-9", Attempts: 1,
	}
	if err := queue.Save(task); err != nil {
		t.Fatalf("Save: %v", err)
	}
	daemon.AddTask(task)

	// 复刻 handleCancelSyncTask 的落库语义：置 canceled、清 NextRetryAt
	task.State = "canceled"
	task.LastError = "手动取消"
	task.NextRetryAt = time.Time{}
	if err := queue.Save(task); err != nil {
		t.Fatalf("Save canceled: %v", err)
	}
	purgeOtherDaemons(daemon)
	CancelTaskFromDaemons(task.ID, task.AlistTaskID)

	daemon.activeMu.RLock()
	n := len(daemon.activeTasks)
	daemon.activeMu.RUnlock()
	if n != 0 {
		t.Fatalf("取消后应移出守护内存表，got %d", n)
	}
	daemon.pollTasks(t.Context())
	if *copies != 0 {
		t.Fatalf("取消后不得重排/重试，got %d 次 copy", *copies)
	}
	got, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != "canceled" {
		t.Fatalf("落库状态应为 canceled，got %s", got.State)
	}

	// 新守护（等价进程重启）恢复队列：canceled 不得复活
	d2 := NewRetryDaemon(as.client, queue, as.config.ID, &as.config.Retry, true, as.logger)
	t.Cleanup(d2.Stop)
	d2.loadPendingTasks()
	d2.activeMu.RLock()
	n2 := len(d2.activeTasks)
	d2.activeMu.RUnlock()
	if n2 != 0 {
		t.Fatalf("loadPendingTasks 不应恢复 canceled 任务，got %d", n2)
	}
	d2.pollTasks(t.Context())
	got2, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load after poll: %v", err)
	}
	if got2.State != "canceled" {
		t.Fatalf("poll 后状态应保持 canceled，got %s", got2.State)
	}
	if *copies != 0 {
		t.Fatalf("新守护不得重排 canceled 任务，got %d 次 copy", *copies)
	}
}

// TestWaitContextCancelIsNotManualStop ctx 取消与手动停止的边界：
// 进程停机/热重载的 ctx 取消返回 (false,false)，不得记为手动停止
func TestWaitContextCancelIsNotManualStop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"base_path":"/","id":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := alist.GetClient(srv.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)

	old := copyPollInterval
	copyPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = old })

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // 立即取消：应返回 (false,false)，与手动停止可区分
	done, stopped := waitCopyDoneWith(ctx, client, logger, "cfg-z", "/src/a.mkv", "/dst/a.mkv", "a.mkv", 100, "", func() bool { return false })
	if done || stopped {
		t.Fatalf("ctx 取消不应记为完成或手动停止，got done=%v stopped=%v", done, stopped)
	}
}
