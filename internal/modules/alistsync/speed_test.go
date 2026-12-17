package alistsync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
)

// speedStub OpenList 任务桩：undone/info 返回仿真实测的 11 字段任务对象，
// info 按 infoSeq 序列推进 progress（超出取末值），fs/get 按 fsVisible 门控
// 目标可见性（模拟云驱动复制中目标不可见）。
type speedStub struct {
	mu        sync.Mutex
	total     int64
	infoSeq   []float64
	infoHits  int
	fsVisible bool
	infoFirst chan struct{} // info 首次被调后关闭
	onceClose sync.Once
}

func (s *speedStub) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"base_path":"/","id":1}}`))
		case "/api/fs/get":
			s.mu.Lock()
			visible := s.fsVisible
			s.mu.Unlock()
			if !visible {
				w.Write([]byte(`{"code":404,"message":"object not found"}`))
				return
			}
			// fsVisible 后按请求路径返回目标（checkDest 按 wantSize 校验）
			var req struct {
				Path string `json:"path"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			w.Write([]byte(`{"code":200,"message":"ok","data":{"name":"a.mkv","size":` +
				itoa(stubWantSize(req.Path)) + `,"is_dir":false}}`))
		case "/api/fs/copy":
			w.Write([]byte(`{"code":200,"message":"ok","data":{"task":[1]}}`))
		case "/api/fs/remove":
			w.Write([]byte(`{"code":200,"message":"ok","data":{}}`))
		case "/api/admin/task/copy/undone":
			s.mu.Lock()
			total := s.total
			s.mu.Unlock()
			w.Write([]byte(`{"code":200,"message":"ok","data":[{"id":"srv-1","name":"copy [/src](/src/a.mkv) to [/dst](/dst/a.mkv)","creator":"wx2020","creator_role":2,"state":"RUNNING","status":"uploading","progress":10,"start_time":"2026-12-17T00:00:00Z","end_time":null,"total_bytes":` + itoa(total) + `,"error":""}]}`))
		case "/api/admin/task/copy/info":
			s.mu.Lock()
			i := s.infoHits
			if i >= len(s.infoSeq) {
				i = len(s.infoSeq) - 1
			}
			progress := s.infoSeq[i]
			s.infoHits++
			first := s.infoHits == 1
			total := s.total
			s.mu.Unlock()
			if first {
				s.onceClose.Do(func() { close(s.infoFirst) })
			}
			w.Write([]byte(`{"code":200,"message":"ok","data":[{"id":"srv-1","name":"copy [/src](/src/a.mkv) to [/dst](/dst/a.mkv)","creator":"wx2020","creator_role":2,"state":"RUNNING","status":"uploading","progress":` +
				jsonNum(progress) + `,"start_time":"2026-12-17T00:00:00Z","end_time":null,"total_bytes":` + itoa(total) + `,"error":""}]}`))
		case "/api/admin/task/offline_download/cancel", "/api/admin/task/upload/cancel":
			w.Write([]byte(`{"code":404,"message":"task not found"}`))
		case "/api/admin/task/copy/cancel":
			w.Write([]byte(`{"code":200,"message":"ok","data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}
}

// stubWantSize fs/get 放行后返回的目标大小（与 wantSize 对齐，checkDest 判完成）
var stubWantSize = func(string) int64 { return 0 }

func jsonNum(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

// newSpeedStubClient 建 httptest 桩 + 已连接 client + logger
func newSpeedStubClient(t *testing.T, stub *speedStub) (*alist.AlistClient, *logrus.Logger) {
	t.Helper()
	srv := httptest.NewServer(stub.handler())
	t.Cleanup(srv.Close)
	client, err := alist.GetClient(srv.URL, "", "", "tk")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	logger := logrus.New()
	logger.SetLevel(logrus.ErrorLevel)
	return client, logger
}

// findProgress 从进度表找指定项
func findProgress(configID, file string) *CopyProgress {
	for _, p := range ListCopyProgress() {
		if p.ConfigID == configID && p.File == file {
			cp := p
			return &cp
		}
	}
	return nil
}

// waitProgressCond 轮询进度表直到 cond 满足（progress.go 的内存表无推送，只能轮询）
func waitProgressCond(t *testing.T, configID, file string, timeout time.Duration, cond func(*CopyProgress) bool) *CopyProgress {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p := findProgress(configID, file); p != nil && cond(p) {
			return p
		}
		time.Sleep(5 * time.Millisecond)
	}
	p := findProgress(configID, file)
	t.Fatalf("等待进度条件超时 (%v)，末次进度项: %+v", timeout, p)
	return nil
}

// TestWorkerCopyOneReportsSpeedFromTaskBytes worker 路径（copyOne → waitCopyDone）：
// 任务字节数差分产生非 0 速度且量级正确（total=4GB，10%→11% = 40MB/tick）。
func TestWorkerCopyOneReportsSpeedFromTaskBytes(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })

	const (
		total    = int64(4_000_000_000)
		wantSize = int64(400_000_000) // 10%
	)
	stub := &speedStub{
		total:     total,
		infoSeq:   []float64{11, 12}, // 首次 info 即 11%（绑定轮 undone 是 10%）
		infoFirst: make(chan struct{}),
	}
	stubWantSize = func(string) int64 { return wantSize }
	t.Cleanup(func() { stubWantSize = func(string) int64 { return 0 } })

	client, logger := newSpeedStubClient(t, stub)
	as := &AlistSync{config: &Config{ID: "spd-w"}, client: client, logger: logger}

	const cfgID, file = "spd-w", "a.mkv"
	defer ClearCopyProgress(cfgID, file)

	type result struct {
		ok, skip, stopped bool
		err               error
	}
	doneCh := make(chan result, 1)
	go func() {
		f := alist.AlistPath{FullPath: "/src/a.mkv", Name: "a.mkv", Size: wantSize}
		ok, skip, stopped, err := as.copyOne(context.Background(), PairConfig{Src: "/src", Dst: "/dst"}, f)
		doneCh <- result{ok, skip, stopped, err}
	}()

	// info 首次上报后，进度项应带非 0 速度（跨轮差分 40MB/50ms 窗口）
	<-stub.infoFirst
	p := waitProgressCond(t, cfgID, file, 3*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0
	})
	if p.Progress < 10.5 || p.Progress > 12 {
		t.Fatalf("进度应来自任务 info（10~12%%），got %v", p.Progress)
	}
	// 量级：40MB 每 tick（50ms），dt 抖动按 [10ms, 1s] 宽松界定
	if p.SpeedBps < 4e6 || p.SpeedBps > 4e9 {
		t.Fatalf("速度量级异常（期望 40MB/tick 量级），got %v B/s", p.SpeedBps)
	}

	// 放行目标可见性，copyOne 正常收尾
	stub.mu.Lock()
	stub.fsVisible = true
	stub.mu.Unlock()
	select {
	case r := <-doneCh:
		if !r.ok || r.skip || r.stopped || r.err != nil {
			t.Fatalf("copyOne 应成功收尾，got %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copyOne 未在放行后完成")
	}
	if findProgress(cfgID, file) != nil {
		t.Fatal("copyOne 完成后进度项应被清理")
	}
}

// TestDaemonWaitSpeedHoldsThenDecays daemon 重试路径（直调 waitCopyDoneWith）：
// progress 静止时窗口内沿用上次非 0 速度，超窗归零。
func TestDaemonWaitSpeedHoldsThenDecays(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })
	oldHold := speedHoldWindow
	speedHoldWindow = 300 * time.Millisecond
	t.Cleanup(func() { speedHoldWindow = oldHold })

	stub := &speedStub{
		total:     2_000_000_000,
		infoSeq:   []float64{12}, // 绑定轮 undone=10%，之后 info 恒 12%：一轮增长后静止
		infoFirst: make(chan struct{}),
	}
	client, logger := newSpeedStubClient(t, stub)

	const cfgID, file = "spd-hold", "a.mkv"
	defer ClearCopyProgress(cfgID, file)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitCopyDoneWith(ctx, client, logger, cfgID, "/src/a.mkv", "/dst/a.mkv", file, 200_000_000, "", nil)

	// 速度出现（10%→12%，40MB/tick）
	waitProgressCond(t, cfgID, file, 3*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0
	})

	// 静止期窗口内：再过 2 个 tick（~100ms < 300ms 窗口），速度应沿用非 0
	time.Sleep(2 * copyPollInterval)
	if p := findProgress(cfgID, file); p == nil || p.SpeedBps <= 0 {
		t.Fatalf("静止窗口内应沿用上次非 0 速度，got %+v", p)
	}

	// 超窗（>300ms）：速度应归零（进度项仍在，任务未终态）
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := findProgress(cfgID, file); p != nil && p.SpeedBps == 0 {
			if p.Progress != 12 {
				t.Fatalf("归零时进度应保持任务值 12，got %v", p.Progress)
			}
			cancel() // 断言完成即收尾
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("超窗后速度应归零，末次进度项: %+v", findProgress(cfgID, file))
}

// TestDaemonWaitSkipsSpeedWhenTotalBytesZero daemon 路径：total_bytes=0（驱动不报
// 大小）时 progress 照常上报，速度恒 0 不产出假值。
func TestDaemonWaitSkipsSpeedWhenTotalBytesZero(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })

	stub := &speedStub{
		total:     0,
		infoSeq:   []float64{10, 20, 30},
		infoFirst: make(chan struct{}),
	}
	client, logger := newSpeedStubClient(t, stub)

	const cfgID, file = "spd-zb", "a.mkv"
	defer ClearCopyProgress(cfgID, file)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitCopyDoneWith(ctx, client, logger, cfgID, "/src/a.mkv", "/dst/a.mkv", file, 100, "", nil)

	// 跨 3 个 info 轮（progress 10→20→30），速度必须始终为 0
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := findProgress(cfgID, file); p != nil && p.Progress >= 30 {
			if p.SpeedBps != 0 {
				t.Fatalf("total_bytes=0 不得产出速度，got %v B/s", p.SpeedBps)
			}
			cancel()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	p := findProgress(cfgID, file)
	t.Fatalf("3 个 info 轮内进度应推进到 30%%，got %+v", p)
}
