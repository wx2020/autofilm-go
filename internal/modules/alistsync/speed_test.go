package alistsync

import (
	"context"
	"encoding/json"
	"math"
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
			if first && s.infoFirst != nil {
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
// 绑定轮快照 10% → 首个 info 11% 作为 progress 变化轮，按 OpenList 前端公式
// speed=(Δprogress%×total)/Δt 产出非 0 速度且量级正确。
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

// speedTotal1Pct1MiB = 1% 恰好等于 8 MiB（OpenList WoPan 上传 progress 的实测步长）
const speedTotal1Pct1MiB = int64(8_388_608 * 100)

// waitSpeed 轮询进度表直到 cond 满足（1ms 粒度，便于捕捉 tick 间读数）
func waitSpeed(t *testing.T, cfgID, file string, timeout time.Duration, cond func(*CopyProgress) bool) *CopyProgress {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p := findProgress(cfgID, file); p != nil && cond(p) {
			return p
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待速度条件超时 (%v)，末次进度项: %+v", timeout, findProgress(cfgID, file))
	return nil
}

// TestSpeedStaircaseMatchesOpenListFormula 8 MiB 阶梯序列：progress 每 3 个
// 轮询 tick 跳 +1%（8 MiB），复刻 OpenList 前端（Tasks.tsx/Task.tsx）读数形态：
// 变化轮 = 8MiB/pollInterval（重置峰值）→ 未变轮 8MiB/(2·poll) → 8MiB/(3·poll)
// （随时间衰减）→ 下一次变化再重置。断言读数会变化、会衰减、会重置，不是锁死常量。
func TestSpeedStaircaseMatchesOpenListFormula(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })

	// 绑定轮 undone=10%；之后 info 序列：11(变化) 11 11 12(变化) 12 12 13 ...
	var seq []float64
	for v := 11.0; v <= 20; v++ {
		seq = append(seq, v, v, v)
	}
	stub := &speedStub{total: speedTotal1Pct1MiB, infoSeq: seq}
	client, logger := newSpeedStubClient(t, stub)

	const cfgID, file = "spd-stair", "a.mkv"
	defer ClearCopyProgress(cfgID, file)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitCopyDoneWith(ctx, client, logger, cfgID, "/src/a.mkv", "/dst/a.mkv", file, 1, "", nil)

	const peak = float64(8_388_608) / 0.05 // 变化轮理论值：8MiB / 50ms

	// 首个变化轮（11%）读数≈峰值
	p1 := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.Progress == 11 && p.SpeedBps > 0
	})
	v1 := p1.SpeedBps
	if v1 < peak*0.3 || v1 > peak*3 {
		t.Fatalf("变化轮速度应≈8MiB/poll（%.2g），got %.2g", peak, v1)
	}
	// 未变轮：同一 chunk 的读数应衰减（不是 hold 也有别于锁死常量）
	pDecay := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.Progress == 11 && p.SpeedBps > 0 && p.SpeedBps < v1*0.75
	})
	vDecay := pDecay.SpeedBps
	if vDecay <= 0 || vDecay >= v1 {
		t.Fatalf("未变轮应衰减：v1=%.2g vDecay=%.2g", v1, vDecay)
	}
	if vDecay < v1*0.2 {
		t.Fatalf("未变轮衰减过快（预期≈v1/2 或 v1/3）：v1=%.2g vDecay=%.2g", v1, vDecay)
	}
	// 下一次变化（12%）：读数重置回峰值量级（> 衰减值）
	pReset := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.Progress == 12 && p.SpeedBps > vDecay*1.3
	})
	vReset := pReset.SpeedBps
	if vReset < peak*0.3 || vReset > peak*3 {
		t.Fatalf("变化轮重置读数应≈8MiB/poll（%.2g），got %.2g", peak, vReset)
	}
	cancel()
}

// TestSpeedFirstChunkBoundedByPollInterval 首块尖峰防护：首个 8 MiB chunk 到达时，
// 分母是距上一快照的时间（≈1 个 poll interval，不是接近 0 的 dt），读数有界为
// 8MiB/poll；下一轮未变即衰减。不存在无穷大/离谱尖峰。
func TestSpeedFirstChunkBoundedByPollInterval(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })

	stub := &speedStub{total: speedTotal1Pct1MiB, infoSeq: []float64{11, 11, 11, 11}}
	client, logger := newSpeedStubClient(t, stub)

	const cfgID, file = "spd-first", "a.mkv"
	defer ClearCopyProgress(cfgID, file)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitCopyDoneWith(ctx, client, logger, cfgID, "/src/a.mkv", "/dst/a.mkv", file, 1, "", nil)

	const oneChunkPerPoll = float64(8_388_608) / 0.05
	p1 := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0
	})
	if p1.Progress != 11 {
		t.Fatalf("首块变化应来自 11%% 快照，got %v", p1.Progress)
	}
	// 有界：不放大到 >2× 8MiB/poll，也不小到离谱；无 Inf/NaN
	if math.IsNaN(p1.SpeedBps) || math.IsInf(p1.SpeedBps, 0) || p1.SpeedBps > oneChunkPerPoll*2 || p1.SpeedBps < oneChunkPerPoll*0.3 {
		t.Fatalf("首块读数应≈8MiB/poll（%.2g），got %.2g", oneChunkPerPoll, p1.SpeedBps)
	}
	// 下一轮未变：衰减而非保持原值
	p2 := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0 && p.SpeedBps < p1.SpeedBps*0.75
	})
	if p2.SpeedBps <= 0 || p2.SpeedBps >= p1.SpeedBps {
		t.Fatalf("首块之后未变轮应衰减：v1=%.2g v2=%.2g", p1.SpeedBps, p2.SpeedBps)
	}
	cancel()
}

// TestSpeedStallDecaysWithoutHold 停滞衰减（替代原 30s hold）：progress 不再变化时，
// 同一末次 chunk 的读数按 OpenList 公式随 elapsed 持续衰减（∞→0），不保持恒定也不硬归零；
// 若从未发生过 progress 变化（无 prev 快照），速度恒 0（不产出假值）。
func TestSpeedStallDecaysWithoutHold(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })

	stub := &speedStub{total: speedTotal1Pct1MiB, infoSeq: []float64{11}}
	client, logger := newSpeedStubClient(t, stub)

	const cfgID, file = "spd-stall", "a.mkv"
	defer ClearCopyProgress(cfgID, file)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitCopyDoneWith(ctx, client, logger, cfgID, "/src/a.mkv", "/dst/a.mkv", file, 1, "", nil)

	// 变化轮峰值
	v1 := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0
	}).SpeedBps
	// 衰减到 <60%：中途读数 > 0（无 hold 残留）
	v2 := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0 && p.SpeedBps < v1*0.6
	}).SpeedBps
	if v2 <= 0 || v2 >= v1*0.75 {
		t.Fatalf("停滞期应衰减：v1=%.2g v2=%.2g", v1, v2)
	}
	// 继续衰减到 <25%：仍 >0（OpenList 公式渐近趋 0，不硬归零）
	v3 := waitSpeed(t, cfgID, file, 5*time.Second, func(p *CopyProgress) bool {
		return p.SpeedBps > 0 && p.SpeedBps < v1*0.25
	}).SpeedBps
	if v3 <= 0 || v3 >= v2 {
		t.Fatalf("继续停滞应继续衰减：v2=%.2g v3=%.2g", v2, v3)
	}
	if p := findProgress(cfgID, file); p == nil || p.Progress != 11 {
		t.Fatalf("停滞期进度应保持任务值 11，got %+v", p)
	}
	cancel()
}

// TestSpeedNoProgressStaysZero 从未 progress 变化（只有单快照、无 prev）：
// 按 OpenList 公式（prevProgress/prevFetchTime 未定义时显示 '-'）速度恒 0。
func TestSpeedNoProgressStaysZero(t *testing.T) {
	oldPoll := copyPollInterval
	copyPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { copyPollInterval = oldPoll })

	stub := &speedStub{total: speedTotal1Pct1MiB, infoSeq: []float64{10, 10, 10, 10, 10}}
	client, logger := newSpeedStubClient(t, stub)

	const cfgID, file = "spd-zero", "a.mkv"
	defer ClearCopyProgress(cfgID, file)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitCopyDoneWith(ctx, client, logger, cfgID, "/src/a.mkv", "/dst/a.mkv", file, 1, "", nil)

	// 等 4 个 tick（~200ms），期间速度必须始终 0
	deadline := time.Now().Add(260 * time.Millisecond)
	for time.Now().Before(deadline) {
		if p := findProgress(cfgID, file); p != nil && p.SpeedBps != 0 {
			t.Fatalf("无 progress 变化不得产出速度，got %+v", p)
		}
		time.Sleep(2 * time.Millisecond)
	}
	p := findProgress(cfgID, file)
	if p == nil || p.Progress != 10 {
		t.Fatalf("进度项应存在且 progress=10，got %+v", p)
	}
	cancel()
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
