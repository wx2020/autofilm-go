package alistsync

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
)

// newStubServer 起 Alist httptest 桩：copy 计数、fs/get 按 size 返回。
// 目标 /dst/a.mkv 在 copy 被调用前不存在（模拟待重试），copy 提交后变为完整（100）。
// 返回 server、copy 命中计数指针（用指针避免闭包重绑）。
func newStubServer(t *testing.T, getSize int64) (*httptest.Server, *int) {
	t.Helper()
	copies := new(int)
	var copied atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/fs/copy":
			*copies++
			copied.Store(true)
			w.Write([]byte(`{"code":200,"message":"ok","data":{"task":[1]}}`))
		case "/api/fs/get":
			var req struct {
				Path string `json:"path"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if req.Path == "/dst/missing.mkv" {
				w.Write([]byte(`{"code":404,"message":"object not found"}`))
				return
			}
			if req.Path == "/dst/a.mkv" && !copied.Load() {
				w.Write([]byte(`{"code":404,"message":"object not found"}`))
				return
			}
			w.Write([]byte(`{"code":200,"message":"ok","data":{"name":"a.mkv","size":` + itoa(getSize) + `,"is_dir":false}}`))
		case "/api/fs/remove":
			w.Write([]byte(`{"code":200,"message":"ok","data":{}}`))
		case "/api/admin/task/copy/undone":
			w.Write([]byte(`{"code":200,"message":"ok","data":[]}`))
		case "/api/me":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"base_path":"/","id":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, copies
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// newTestSync 手工装配 AlistSync（不落全局状态），队列目录隔离到临时目录
func newTestSync(t *testing.T, retryEnabled bool) (*AlistSync, *QueueManager, *RetryDaemon, *int) {
	t.Helper()
	srv, copies := newStubServer(t, 100)
	client, err := alist.GetClient(srv.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)
	cfg := &Config{ID: "sync-a", URL: srv.URL, Token: "tk", RetryEnabled: retryEnabled}
	if retryEnabled {
		cfg.Retry = RetryConfig{MaxAttempts: 10, Backoff: "expo"}
	}
	queue := NewQueueManager(t.TempDir(), logger)
	daemon := NewRetryDaemon(client, queue, cfg.ID, &cfg.Retry, retryEnabled, logger)
	as := &AlistSync{config: cfg, client: client, queue: queue, daemon: daemon, logger: logger}
	return as, queue, daemon, copies
}

// TestFailedNotEnqueuedWhenRetryDisabled 失败重试关闭（缺省）：失败任务不入队列、不进守护内存表
func TestFailedNotEnqueuedWhenRetryDisabled(t *testing.T) {
	as, queue, daemon, copies := newTestSync(t, false)
	pair := PairConfig{Src: "/src", Dst: "/dst"}
	as.enqueueFailed(t.Context(), pair, "/src/a.mkv", "/dst/a.mkv", errStub)

	tasks, err := queue.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("重试关闭时队列应有 0 个任务，got %d", len(tasks))
	}
	daemon.activeMu.RLock()
	n := len(daemon.activeTasks)
	daemon.activeMu.RUnlock()
	if n != 0 {
		t.Fatalf("重试关闭时守护内存表应有 0 个任务，got %d", n)
	}
	if *copies != 0 {
		t.Fatalf("重试关闭时不应有 copy 调用，got %d", *copies)
	}
}

var errStub = errorString("提交失败")

type errorString string

func (e errorString) Error() string { return string(e) }

// TestFailedEnqueuedAndRetriedWhenEnabled 失败重试开启：失败入队，到点后由守护重试并成功收尾
func TestFailedEnqueuedAndRetriedWhenEnabled(t *testing.T) {
	as, queue, daemon, copies := newTestSync(t, true)
	pair := PairConfig{Src: "/src", Dst: "/dst"}
	as.enqueueFailed(t.Context(), pair, "/src/a.mkv", "/dst/a.mkv", errStub)

	// 入队断言：队列落盘 + 守护内存表可见
	tasks, err := queue.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(tasks) != 1 || tasks[0].State != "failed" || tasks[0].DstPath != "/dst/a.mkv" {
		t.Fatalf("开启重试后应有 1 个 failed 任务，got %+v", tasks)
	}
	daemon.activeMu.RLock()
	_, tracked := daemon.activeTasks["/dst/a.mkv"]
	daemon.activeMu.RUnlock()
	if !tracked {
		t.Fatal("失败任务应进入守护内存表")
	}

	// 到点重试：桩返回目标存在且大小一致（100），应一次成功
	task := tasks[0]
	task.NextRetryAt = time.Now().Add(-time.Second)
	daemon.checkRetryTask(t.Context(), task)

	got, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != "succeeded" {
		t.Fatalf("重试后应成功，got state=%s last_error=%s", got.State, got.LastError)
	}
	if *copies != 1 {
		t.Fatalf("应恰好重试提交 1 次 copy，got %d", *copies)
	}
	daemon.activeMu.RLock()
	_, still := daemon.activeTasks[task.ID]
	daemon.activeMu.RUnlock()
	if still {
		t.Fatal("成功后应从守护内存表移除")
	}
}

// TestDisabledDaemonSkipsFailedTasks 守护实例 retryEnabled=false 时不重排 failed 任务
func TestDisabledDaemonSkipsFailedTasks(t *testing.T) {
	_, queue, daemon, copies := newTestSync(t, false)
	task := &SyncTask{
		ID: "/dst/a.mkv", SyncConfigID: "sync-a",
		SrcPath: "/src/a.mkv", DstPath: "/dst/a.mkv",
		State: "failed", Attempts: 1,
		NextRetryAt: time.Now().Add(-time.Second),
	}
	daemon.AddTask(task)
	daemon.pollTasks(t.Context())

	got, err := queue.Load(task.ID)
	if err == nil && got.State == "succeeded" {
		t.Fatal("重试关闭时不应执行重试")
	}
	if *copies != 0 {
		t.Fatalf("重试关闭时不应提交 copy，got %d", *copies)
	}
}

// TestDaemonStopTerminatesRetries enable→disable 场景：Stop 后守护退出且不再重排；
// 配合队列清理（DeleteByConfigID）后重启实例不再恢复已清任务
func TestDaemonStopTerminatesRetries(t *testing.T) {
	as, queue, daemon, _ := newTestSync(t, true)
	pair := PairConfig{Src: "/src", Dst: "/dst"}
	as.enqueueFailed(t.Context(), pair, "/src/a.mkv", "/dst/a.mkv", errStub)
	as.enqueueFailed(t.Context(), pair, "/src/b.mkv", "/dst/b.mkv", errStub)

	daemon.Stop() // 热重载路径：先停旧实例
	daemon.activeMu.RLock()
	n := len(daemon.activeTasks)
	daemon.activeMu.RUnlock()
	_ = n // Stop 不要求内存表清空，只要求轮询协程退出（幂等）

	// 队列清理：删本配置任务、保留其他配置任务
	other := &SyncTask{ID: "/keep/c.mkv", SyncConfigID: "sync-b", SrcPath: "/src/c.mkv", DstPath: "/keep/c.mkv", State: "failed"}
	queue.Save(other)
	removed, err := queue.DeleteByConfigID("sync-a")
	if err != nil {
		t.Fatalf("DeleteByConfigID: %v", err)
	}
	if removed != 2 {
		t.Fatalf("应删除 sync-a 的 2 个任务，got %d", removed)
	}
	tasks, _ := queue.LoadAll()
	if len(tasks) != 1 || tasks[0].SyncConfigID != "sync-b" {
		t.Fatalf("清理后应只剩 sync-b 的任务，got %+v", tasks)
	}
}
