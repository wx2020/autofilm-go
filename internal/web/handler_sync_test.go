package web

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/akimio/autofilm/internal/modules/alistsync"
	"github.com/akimio/autofilm/internal/storage"
	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
	_ "modernc.org/sqlite"
)

// newSyncTestServer 起带 DB 的测试服务器（admin token 鉴权），并隔离全局 Store
func newSyncTestServer(t *testing.T) (*httptest.Server, *storage.Store) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	if err = storage.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	store := storage.NewStore(db, make([]byte, 32))
	storage.SetGlobalStore(store)
	t.Cleanup(func() { storage.SetGlobalStore(nil) })

	srv := httptest.NewServer(NewServer(&WebConfig{Enabled: true, Host: "127.0.0.1", Port: 8080, Token: "tk"}).httpServer.Handler)
	t.Cleanup(srv.Close)
	return srv, store
}

func doJSON(t *testing.T, srv *httptest.Server, method, path string, body any) *http.Response {
	t.Helper()
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer tk")
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestSyncCancelEndpointValidation 前后端校验一致：
// 未认证 → 401；缺 config_id → 400；停止单文件不在复制中 → 404；
// 停止全部 → 200 并计数（在途逐个标记 + 配置级标记）。
func TestSyncCancelEndpointValidation(t *testing.T) {
	srv, _ := newSyncTestServer(t)

	// 未认证 → 401（挂 admin/operator 组）
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/sync/cancel", bytes.NewReader([]byte(`{}`)))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未认证应 401，got %d", resp.StatusCode)
	}

	// 缺 config_id → 400
	if resp := doJSON(t, srv, http.MethodPost, "/api/sync/cancel", map[string]string{}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("缺 config_id 应 400，got %d", resp.StatusCode)
	}

	// 单文件不在复制中 → 404
	if resp := doJSON(t, srv, http.MethodPost, "/api/sync/cancel", map[string]string{"config_id": "c1", "file": "ghost.mkv"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("不在复制的文件应 404，got %d", resp.StatusCode)
	}

	// 停止该配置全部：2 个在途文件被标记
	alistsync.SetCopyProgress("c1", "a.mkv", 10, 0)
	alistsync.SetCopyProgress("c1", "b.mkv", 20, 0)
	t.Cleanup(func() {
		alistsync.ClearCopyProgress("c1", "a.mkv")
		alistsync.ClearCopyProgress("c1", "b.mkv")
		alistsync.ClearConfigCancelAll("c1")
	})
	resp = doJSON(t, srv, http.MethodPost, "/api/sync/cancel", map[string]string{"config_id": "c1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("停止全部应 200，got %d", resp.StatusCode)
	}
	var out struct {
		Success  bool `json:"success"`
		Canceled int  `json:"canceled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.Success || out.Canceled != 2 {
		t.Fatalf("应标记 2 个在途文件，got %+v", out)
	}
	if !alistsync.IsCopyCanceled("c1", "a.mkv") || !alistsync.IsCopyCanceled("c1", "b.mkv") {
		t.Fatal("在途文件应收到停止标记")
	}
	if !alistsync.IsConfigCancelAll("c1") {
		t.Fatal("应置配置级停止标记")
	}
}

// TestCancelSyncTaskEndpoint 队列任务取消：failed → canceled（停止后续重试）、
// canceled 可删除、succeeded 拒绝取消（409）、running 取消后 DB=canceled
// 且守护内存表同步清空（handler → CancelTaskFromDaemons 真实接线）。
func TestCancelSyncTaskEndpoint(t *testing.T) {
	srv, store := newSyncTestServer(t)

	// 守护需要可用的 alist 客户端（取消时尽力调服务端，此处全 404 免退避）
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"base_path":"/","id":1}}`))
		default:
			w.Write([]byte(`{"code":404,"message":"task not found"}`))
		}
	}))
	t.Cleanup(stub.Close)
	client, err := alist.GetClient(stub.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)
	d := alistsync.NewRetryDaemon(client, nil, "c1", &alistsync.RetryConfig{MaxAttempts: 3}, true, logger)
	t.Cleanup(d.Stop)

	mkTask := func(t *testing.T, dst, state string, nextRetry *time.Time) *storage.SyncTaskRow {
		t.Helper()
		row := &storage.SyncTaskRow{
			ConfigUID: "c1", SrcPath: "/src/" + dst, DstPath: "/dst/" + dst,
			State: state, Attempts: 1, NextRetryAt: nextRetry,
		}
		id, err := store.CreateSyncTask(row)
		if err != nil {
			t.Fatalf("CreateSyncTask: %v", err)
		}
		row.ID = id // CreateSyncTask 只返回 id，不回写行
		return row
	}

	// failed → 取消 → canceled、NextRetryAt 清空
	failed := mkTask(t, "f.mkv", "failed", ptrTime(time.Now().Add(time.Hour)))
	if resp := doJSON(t, srv, http.MethodPost, "/api/sync/queue/cancel/"+itoa64(failed.ID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("failed 取消应 200，got %d", resp.StatusCode)
	}
	got, err := store.GetSyncTaskByDstPath(failed.DstPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "canceled" {
		t.Fatalf("状态应为 canceled，got %s", got.State)
	}
	if got.NextRetryAt != nil {
		t.Fatalf("取消后 NextRetryAt 应为空，got %v", got.NextRetryAt)
	}

	// canceled 可删除（原删除语义不受影响）
	if resp := doJSON(t, srv, http.MethodDelete, "/api/sync/queue/"+itoa64(failed.ID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("canceled 应可删除，got %d", resp.StatusCode)
	}

	// succeeded → 拒绝取消 409
	done := mkTask(t, "d.mkv", "succeeded", nil)
	if resp := doJSON(t, srv, http.MethodPost, "/api/sync/queue/cancel/"+itoa64(done.ID), nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("succeeded 取消应 409，got %d", resp.StatusCode)
	}

	// running → 取消后 DB=canceled 且守护内存表同步清空
	running := mkTask(t, "r.mkv", "running", nil)
	running.AlistTaskID = "srv-1"
	if err := store.UpdateSyncTask(running); err != nil {
		t.Fatal(err)
	}
	d.AddTask(&alistsync.SyncTask{ID: running.DstPath, State: "running", AlistTaskID: "srv-1"})
	if resp := doJSON(t, srv, http.MethodPost, "/api/sync/queue/cancel/"+itoa64(running.ID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("running 取消应 200，got %d", resp.StatusCode)
	}
	got, err = store.GetSyncTaskByDstPath(running.DstPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "canceled" {
		t.Fatalf("running 取消后应为 canceled，got %s", got.State)
	}
	if d.HasTask(running.DstPath) {
		t.Fatal("取消后应同步移出守护内存表（不再重排）")
	}
}

func ptrTime(v time.Time) *time.Time { return &v }

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
