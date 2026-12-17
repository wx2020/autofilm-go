package alistsync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
)

func newRestartClient(t *testing.T, handler http.Handler) (*alist.AlistClient, *logrus.Logger) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := alist.GetClient(srv.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)
	return client, logger
}

func writeJSON(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"code":200,"message":"ok","data":` + data + `}`))
}

func meOK(w http.ResponseWriter) {
	writeJSON(w, `{"base_path":"/","id":1}`)
}

func writeNotFound(w http.ResponseWriter) {
	w.Write([]byte(`{"code":404,"message":"object not found"}`))
}

// TestCopyOneAdoptsRunningTask 目标不可见（云驱动上传中）+ undone 已有精确匹配任务：
// 不重提 FSCopy、不删目标，直接按 tid 轮询 info 直到完成。
func TestCopyOneAdoptsRunningTask(t *testing.T) {
	old := copyPollInterval
	copyPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = old })

	var copies, removes, infoCalls int32
	var completed atomic.Bool
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/admin/task/copy/undone":
			// 本地实测格式：目标侧是目录。首条是与目标同名但已取消中（state=3）的残留，
			// 必须跳过并绑定后一条真正在跑的任务（实测样本里这种重复确实存在）。
			writeJSON(w, `[{"id":"canceling-1","name":"copy [/local](/tv_series/dir/ep.mkv) to [/wo](/电视剧/dir)","state":3,"status":"","progress":0,"total_bytes":0},{"id":"adopt-1","name":"copy [/local](/tv_series/dir/ep.mkv) to [/wo](/电视剧/dir)","state":1,"status":"uploading","progress":50,"total_bytes":200}]`)
		case "/api/admin/task/copy/info":
			if r.URL.Query().Get("tid") != "adopt-1" {
				t.Errorf("info tid = %q, want adopt-1", r.URL.Query().Get("tid"))
			}
			n := atomic.AddInt32(&infoCalls, 1)
			if n >= 2 {
				completed.Store(true)
				writeJSON(w, `[{"id":"adopt-1","name":"copy [/local](/tv_series/dir/ep.mkv) to [/wo](/电视剧/dir)","state":2,"progress":100,"total_bytes":200}]`)
				return
			}
			writeJSON(w, `[{"id":"adopt-1","name":"copy [/local](/tv_series/dir/ep.mkv) to [/wo](/电视剧/dir)","state":1,"progress":50,"total_bytes":200}]`)
		case "/api/fs/get":
			if !completed.Load() {
				writeNotFound(w)
				return
			}
			writeJSON(w, `{"name":"ep.mkv","size":100,"is_dir":false}`)
		case "/api/fs/copy":
			atomic.AddInt32(&copies, 1)
			writeJSON(w, `{"task":[1]}`)
		case "/api/fs/remove":
			atomic.AddInt32(&removes, 1)
			writeJSON(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))

	as := &AlistSync{
		config: &Config{ID: "adopt-w"},
		client: client,
		logger: logger,
	}
	const cfgID, fileName = "adopt-w", "ep.mkv"
	defer ClearCopyProgress(cfgID, fileName)

	f := alist.AlistPath{FullPath: "/local/tv_series/dir/ep.mkv", Name: fileName, Size: 100}
	ok, skip, stopped, err := as.copyOne(context.Background(), PairConfig{Src: "/local/tv_series", Dst: "/wo/电视剧"}, f)
	if err != nil || !ok || skip || stopped {
		t.Fatalf("接管任务应成功收尾: ok=%v skip=%v stopped=%v err=%v", ok, skip, stopped, err)
	}
	if n := atomic.LoadInt32(&copies); n != 0 {
		t.Fatalf("命中在途任务不得重复提交 FSCopy，got %d 次", n)
	}
	if n := atomic.LoadInt32(&removes); n != 0 {
		t.Fatalf("接管等待期间不得删除目标，got %d 次 remove", n)
	}
	if n := atomic.LoadInt32(&infoCalls); n < 2 {
		t.Fatalf("应按绑定 tid 轮询 info，got %d 次", n)
	}
}

// TestCopyOneListTasksErrorSkips ListTasks 失败时保守跳过本轮，不提交复制、不删目标。
func TestCopyOneListTasksErrorSkips(t *testing.T) {
	var copies, removes int32
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/admin/task/copy/undone":
			http.Error(w, "upstream 500", http.StatusInternalServerError)
		case "/api/fs/copy":
			atomic.AddInt32(&copies, 1)
			writeJSON(w, `{"task":[1]}`)
		case "/api/fs/remove":
			atomic.AddInt32(&removes, 1)
			writeJSON(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	as := &AlistSync{config: &Config{ID: "adopt-err"}, client: client, logger: logger}
	f := alist.AlistPath{FullPath: "/src/a.mkv", Name: "a.mkv", Size: 100}
	ok, skip, stopped, err := as.copyOne(context.Background(), PairConfig{Src: "/src", Dst: "/dst"}, f)
	if err != nil || ok || !skip || stopped {
		t.Fatalf("查询在途任务失败应跳过本轮: ok=%v skip=%v stopped=%v err=%v", ok, skip, stopped, err)
	}
	if n := atomic.LoadInt32(&copies); n != 0 {
		t.Fatalf("查询失败不得提交 FSCopy，got %d 次", n)
	}
	if n := atomic.LoadInt32(&removes); n != 0 {
		t.Fatalf("查询失败不得删除目标，got %d 次", n)
	}
}

// TestCopyOneDifferentDirNotAdopted 在途任务仅 basename 相同但源/目标不同目录：必须正常提交 FSCopy。
func TestCopyOneDifferentDirNotAdopted(t *testing.T) {
	var copies int32
	var copied atomic.Bool
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/admin/task/copy/undone":
			// 目标目录 /dst2，不是本文件的 /dst；basename 同为 a.mkv
			writeJSON(w, `[{"id":"other-1","name":"copy [/src](/src/a.mkv) to [/dst2](/dst2)","state":1,"progress":10,"total_bytes":100}]`)
		case "/api/fs/get":
			if copied.Load() {
				writeJSON(w, `{"name":"a.mkv","size":100,"is_dir":false}`)
			} else {
				writeNotFound(w)
			}
		case "/api/fs/copy":
			atomic.AddInt32(&copies, 1)
			copied.Store(true)
			writeJSON(w, `{"task":[1]}`)
		case "/api/fs/remove":
			writeJSON(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	as := &AlistSync{config: &Config{ID: "adopt-diff"}, client: client, logger: logger}
	f := alist.AlistPath{FullPath: "/src/a.mkv", Name: "a.mkv", Size: 100}
	ok, skip, stopped, err := as.copyOne(context.Background(), PairConfig{Src: "/src", Dst: "/dst"}, f)
	if err != nil || !ok || skip || stopped {
		t.Fatalf("不同目录不应接管，应正常复制: ok=%v skip=%v stopped=%v err=%v", ok, skip, stopped, err)
	}
	if n := atomic.LoadInt32(&copies); n != 1 {
		t.Fatalf("未命中在途任务应恰好提交 1 次 FSCopy，got %d", n)
	}
}

// TestDaemonRetryTargetCompleteNoCopyNoRemove 守护重试时目标已完整：
// 不提交 copy、不清理残留，直接置 succeeded 并移出内存表。
func TestDaemonRetryTargetCompleteNoCopyNoRemove(t *testing.T) {
	var copies, removes int32
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/fs/get":
			writeJSON(w, `{"name":"a.mkv","size":100,"is_dir":false}`)
		case "/api/fs/copy":
			atomic.AddInt32(&copies, 1)
			writeJSON(w, `{"task":[1]}`)
		case "/api/fs/remove":
			atomic.AddInt32(&removes, 1)
			writeJSON(w, `{}`)
		case "/api/admin/task/copy/undone":
			writeJSON(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	queue := NewQueueManager(t.TempDir(), logger)
	d := NewRetryDaemon(client, queue, "cfg-full", &RetryConfig{MaxAttempts: 10, Backoff: "expo"}, true, logger)
	defer d.Stop()
	task := &SyncTask{
		ID: "/dst/a.mkv", SyncConfigID: "cfg-full",
		SrcPath: "/src/a.mkv", DstPath: "/dst/a.mkv",
		State: "failed", Attempts: 1, NextRetryAt: time.Now().Add(-time.Second),
	}
	if err := queue.Save(task); err != nil {
		t.Fatalf("Save: %v", err)
	}
	d.AddTask(task)
	d.checkRetryTask(context.Background(), task)

	got, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != "succeeded" {
		t.Fatalf("目标完整应置 succeeded，got %s (%s)", got.State, got.LastError)
	}
	if d.HasTask(task.ID) {
		t.Fatal("成功后应从守护内存表移除")
	}
	if n := atomic.LoadInt32(&copies); n != 0 {
		t.Fatalf("目标完整不得提交 FSCopy，got %d 次", n)
	}
	if n := atomic.LoadInt32(&removes); n != 0 {
		t.Fatalf("目标完整不得清理/删除目标，got %d 次", n)
	}
}

// TestDaemonRetryIncompleteTargetAdoptsRunningTask 目标存在但不完整且 undone 命中：
// 接管等待，不清理残留、不重提复制。
func TestDaemonRetryIncompleteTargetAdoptsRunningTask(t *testing.T) {
	old := copyPollInterval
	copyPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = old })

	var copies, removes int32
	var complete atomic.Bool
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/fs/get":
			var req struct {
				Path string `json:"path"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if strings.HasPrefix(req.Path, "/src/") {
				writeJSON(w, `{"name":"a.mkv","size":100,"is_dir":false}`)
				return
			}
			if complete.Load() {
				writeJSON(w, `{"name":"a.mkv","size":100,"is_dir":false}`)
				return
			}
			writeJSON(w, `{"name":"a.mkv","size":40,"is_dir":false}`) // 半截文件
		case "/api/admin/task/copy/undone":
			writeJSON(w, `[{"id":"srv-adopt","name":"copy [/src](/src/a.mkv) to [/dst](/dst)","state":1,"progress":40,"total_bytes":100}]`)
		case "/api/admin/task/copy/info":
			if r.URL.Query().Get("tid") != "srv-adopt" {
				t.Errorf("info tid = %q", r.URL.Query().Get("tid"))
			}
			complete.Store(true)
			writeJSON(w, `[{"id":"srv-adopt","state":2,"progress":100,"total_bytes":100}]`)
		case "/api/fs/copy":
			atomic.AddInt32(&copies, 1)
			writeJSON(w, `{"task":[1]}`)
		case "/api/fs/remove":
			atomic.AddInt32(&removes, 1)
			writeJSON(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	queue := NewQueueManager(t.TempDir(), logger)
	d := NewRetryDaemon(client, queue, "cfg-adopt", &RetryConfig{MaxAttempts: 10, Backoff: "expo"}, true, logger)
	defer d.Stop()
	task := &SyncTask{
		ID: "/dst/a.mkv", SyncConfigID: "cfg-adopt",
		SrcPath: "/src/a.mkv", DstPath: "/dst/a.mkv",
		State: "failed", Attempts: 1, NextRetryAt: time.Now().Add(-time.Second),
	}
	if err := queue.Save(task); err != nil {
		t.Fatalf("Save: %v", err)
	}
	d.AddTask(task)
	d.checkRetryTask(context.Background(), task)

	got, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != "succeeded" {
		t.Fatalf("接管成功应置 succeeded，got %s (%s)", got.State, got.LastError)
	}
	if n := atomic.LoadInt32(&copies); n != 0 {
		t.Fatalf("命中在途任务不得重提 FSCopy，got %d 次", n)
	}
	if n := atomic.LoadInt32(&removes); n != 0 {
		t.Fatalf("命中在途任务不得清理半截残留，got %d 次", n)
	}
}

// TestDaemonRetryIncompleteTargetRemovesBeforeCopy 目标不完整且无在途任务：
// 先清残留再提交 FSCopy，之后按目标状态成功收尾。
func TestDaemonRetryIncompleteTargetRemovesBeforeCopy(t *testing.T) {
	var copies, removes int32
	var copied atomic.Bool
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/fs/get":
			var req struct {
				Path string `json:"path"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if strings.HasPrefix(req.Path, "/src/") || copied.Load() {
				writeJSON(w, `{"name":"a.mkv","size":100,"is_dir":false}`)
				return
			}
			writeJSON(w, `{"name":"a.mkv","size":40,"is_dir":false}`)
		case "/api/admin/task/copy/undone":
			writeJSON(w, `[]`)
		case "/api/fs/copy":
			atomic.AddInt32(&copies, 1)
			copied.Store(true)
			writeJSON(w, `{"task":[1]}`)
		case "/api/fs/remove":
			atomic.AddInt32(&removes, 1)
			writeJSON(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	queue := NewQueueManager(t.TempDir(), logger)
	d := NewRetryDaemon(client, queue, "cfg-repair", &RetryConfig{MaxAttempts: 10, Backoff: "expo"}, true, logger)
	defer d.Stop()
	task := &SyncTask{
		ID: "/dst/a.mkv", SyncConfigID: "cfg-repair",
		SrcPath: "/src/a.mkv", DstPath: "/dst/a.mkv",
		State: "failed", Attempts: 1, NextRetryAt: time.Now().Add(-time.Second),
	}
	if err := queue.Save(task); err != nil {
		t.Fatalf("Save: %v", err)
	}
	d.AddTask(task)
	d.checkRetryTask(context.Background(), task)

	got, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != "succeeded" {
		t.Fatalf("重新复制应成功，got %s (%s)", got.State, got.LastError)
	}
	if n := atomic.LoadInt32(&copies); n != 1 {
		t.Fatalf("应恰好提交 1 次 FSCopy，got %d", n)
	}
	if n := atomic.LoadInt32(&removes); n != 1 {
		t.Fatalf("残留半截目标应清理 1 次，got %d", n)
	}
}

// TestLoadPendingTasksFiltersByConfig 多配置守护互不恢复对方队列任务。
func TestLoadPendingTasksFiltersByConfig(t *testing.T) {
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)
	queue := NewQueueManager(t.TempDir(), logger)
	for _, cfgID := range []string{"cfg-a", "cfg-b"} {
		if err := queue.Save(&SyncTask{
			ID: fmt.Sprintf("/dst/%s.mkv", cfgID), SyncConfigID: cfgID,
			SrcPath: fmt.Sprintf("/src/%s.mkv", cfgID), DstPath: fmt.Sprintf("/dst/%s.mkv", cfgID),
			State: "failed", Attempts: 1, NextRetryAt: time.Now().Add(-time.Hour),
		}); err != nil {
			t.Fatalf("Save %s: %v", cfgID, err)
		}
	}
	d := NewRetryDaemon(nil, queue, "cfg-a", &RetryConfig{MaxAttempts: 10, Backoff: "expo"}, true, logger)
	d.loadPendingTasks()
	d.activeMu.RLock()
	defer d.activeMu.RUnlock()
	if len(d.activeTasks) != 1 {
		t.Fatalf("只应恢复本配置任务，got %d: %+v", len(d.activeTasks), d.activeTasks)
	}
	if _, ok := d.activeTasks["/dst/cfg-b.mkv"]; ok {
		t.Fatal("不应恢复其他配置的队列任务")
	}
}

// TestDaemonStopUnblocksWait 守护 Stop 关闭 stopCh 后，正在等待长任务的轮询应立即退出，
// 不阻塞 wg.Wait，且不把停机误记为失败/重试。
func TestDaemonStopUnblocksWait(t *testing.T) {
	oldPoll, oldDaemon := copyPollInterval, daemonPollInterval
	copyPollInterval = 10 * time.Millisecond
	daemonPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { copyPollInterval, daemonPollInterval = oldPoll, oldDaemon })

	infoFirst := make(chan struct{})
	var once sync.Once
	client, logger := newRestartClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			meOK(w)
		case "/api/fs/get":
			var req struct {
				Path string `json:"path"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if strings.HasPrefix(req.Path, "/src/") {
				writeJSON(w, `{"name":"a.mkv","size":100,"is_dir":false}`)
				return
			}
			writeNotFound(w)
		case "/api/admin/task/copy/undone":
			writeJSON(w, `[{"id":"long-1","name":"copy [/src](/src/a.mkv) to [/dst](/dst)","state":1,"progress":10,"total_bytes":100}]`)
		case "/api/admin/task/copy/info":
			once.Do(func() { close(infoFirst) })
			writeJSON(w, `[{"id":"long-1","state":1,"progress":10,"total_bytes":100}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	queue := NewQueueManager(t.TempDir(), logger)
	d := NewRetryDaemon(client, queue, "cfg-stop", &RetryConfig{MaxAttempts: 10, Backoff: "expo"}, true, logger)
	task := &SyncTask{
		ID: "/dst/a.mkv", SyncConfigID: "cfg-stop",
		SrcPath: "/src/a.mkv", DstPath: "/dst/a.mkv",
		State: "failed", Attempts: 1, NextRetryAt: time.Now().Add(-time.Hour),
	}
	if err := queue.Save(task); err != nil {
		t.Fatalf("Save: %v", err)
	}
	d.AddTask(task)
	d.Start(context.Background())

	select {
	case <-infoFirst:
	case <-time.After(3 * time.Second):
		t.Fatal("守护轮询未进入等待")
	}
	stopped := make(chan struct{})
	go func() { d.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop 被 waitCopyDoneWith 阻塞")
	}
	got, err := queue.Load(task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != "failed" || got.Attempts != 1 {
		t.Fatalf("停机打断等待不应改状态/计数，got %+v", got)
	}
}
