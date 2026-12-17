package alistsync

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
)

// daemonPollInterval 守护轮询间隔（var 仅为测试可缩短；生产 15s）
var daemonPollInterval = 15 * time.Second

// RetryDaemon 守护重试协程
type RetryDaemon struct {
	client       *alist.AlistClient
	queue        *QueueManager
	configID     string
	config       *RetryConfig
	retryEnabled bool
	logger       *logrus.Logger
	stopCh       chan struct{}
	startOnce    sync.Once
	stopOnce     sync.Once
	wg           sync.WaitGroup
	activeTasks  map[string]*SyncTask
	activeMu     sync.RWMutex
}

// liveDaemons 存活守护协程表：Web 删除队列任务时需同步移出内存表，
// 否则下轮 poll 会把已删行重新写活。
var (
	liveDaemonsMu sync.Mutex
	liveDaemons   = map[*RetryDaemon]struct{}{}
)

// DropTaskFromDaemons 从所有存活守护协程的内存表中移除任务（Web 删除队列任务时调用）
func DropTaskFromDaemons(taskID string) {
	liveDaemonsMu.Lock()
	daemons := make([]*RetryDaemon, 0, len(liveDaemons))
	for d := range liveDaemons {
		daemons = append(daemons, d)
	}
	liveDaemonsMu.Unlock()
	for _, d := range daemons {
		d.RemoveTask(taskID)
	}
}

// CancelTaskFromDaemons Web 取消队列任务时调用：所有存活守护协程移除任务
// （不再重排，防下轮 poll 写活），并尽力取消服务端任务（AlistTaskID 非空时）。
func CancelTaskFromDaemons(taskID, alistTaskID string) {
	liveDaemonsMu.Lock()
	daemons := make([]*RetryDaemon, 0, len(liveDaemons))
	for d := range liveDaemons {
		daemons = append(daemons, d)
	}
	liveDaemonsMu.Unlock()
	for _, d := range daemons {
		d.CancelTask(taskID, alistTaskID)
	}
}

// NewRetryDaemon 创建守护重试协程。retryEnabled=false 时不重排失败任务
// （热重载后由调用方负责清空该配置的队列任务）
func NewRetryDaemon(client *alist.AlistClient, queue *QueueManager, configID string, config *RetryConfig, retryEnabled bool, logger *logrus.Logger) *RetryDaemon {
	d := &RetryDaemon{
		client:       client,
		queue:        queue,
		configID:     configID,
		config:       config,
		retryEnabled: retryEnabled,
		logger:       logger,
		stopCh:       make(chan struct{}),
		activeTasks:  make(map[string]*SyncTask),
	}
	liveDaemonsMu.Lock()
	liveDaemons[d] = struct{}{}
	liveDaemonsMu.Unlock()
	return d
}

// Start 启动守护协程（幂等：重复调用不会启动第二个轮询循环）
func (d *RetryDaemon) Start(ctx context.Context) {
	d.startOnce.Do(func() {
		d.wg.Add(1)
		go d.loop(ctx)
	})
}

// Stop 停止守护协程（幂等，可安全多次调用）
func (d *RetryDaemon) Stop() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
	d.wg.Wait()
	liveDaemonsMu.Lock()
	delete(liveDaemons, d)
	liveDaemonsMu.Unlock()
}

// AddTask 添加任务到守护协程跟踪
func (d *RetryDaemon) AddTask(task *SyncTask) {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	d.activeTasks[task.ID] = task
}

// RemoveTask 从守护协程移除任务
func (d *RetryDaemon) RemoveTask(taskID string) {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	delete(d.activeTasks, taskID)
}

// HasTask 查询任务是否仍在守护内存表（外部核对取消是否生效）
func (d *RetryDaemon) HasTask(taskID string) bool {
	d.activeMu.RLock()
	defer d.activeMu.RUnlock()
	_, ok := d.activeTasks[taskID]
	return ok
}

// CancelTask 取消任务：移出内存表（pollTasks 不再看到、不重排）；仅当本守护
// 确实在跟踪该任务时尽力请求服务端取消（AlistTaskID 非空），失败仅记日志——
// 本地结论已由调用方落库为 canceled，服务端即使继续跑完也只影响其自身任务表。
func (d *RetryDaemon) CancelTask(taskID, alistTaskID string) {
	tracked := d.HasTask(taskID)
	d.RemoveTask(taskID)
	if !tracked || alistTaskID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := d.client.TaskCancel(ctx, alistTaskID); err != nil {
		d.logger.Warnf("取消服务端任务 %s 失败（忽略）: %v", alistTaskID, err)
		return
	}
	d.logger.Infof("已请求服务端取消任务 %s（%s）", alistTaskID, taskID)
}

func (d *RetryDaemon) loop(ctx context.Context) {
	defer d.wg.Done()

	d.logger.Info("同步守护协程已启动")

	// 启动时加载磁盘上本配置未完成的任务
	d.loadPendingTasks()

	// stopCh 关闭时取消本轮 poll 使用的子 ctx：waitCopyDoneWith 可感知停止及时退出，
	// 避免守护替换/热重载时 Stop() 阻塞在 wg.Wait()。
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-d.stopCh:
			cancel()
		case <-loopCtx.Done():
		}
	}()

	ticker := time.NewTicker(daemonPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-d.stopCh:
			d.logger.Info("同步守护协程已停止")
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.pollTasks(loopCtx)
		}
	}
}

func (d *RetryDaemon) loadPendingTasks() {
	tasks, err := d.queue.LoadByConfigID(d.configID)
	if err != nil {
		d.logger.Errorf("加载队列任务失败: %v", err)
		return
	}

	d.activeMu.Lock()
	for _, task := range tasks {
		// succeeded 终态无需恢复；canceled 是手动停止结论，恢复会被守护复活
		if task.State == "succeeded" || task.State == "canceled" {
			continue
		}
		d.activeTasks[task.ID] = task
	}
	restored := len(d.activeTasks)
	d.activeMu.Unlock()

	d.logger.Infof("已从磁盘恢复 %d 个同步任务", restored)
}

func (d *RetryDaemon) pollTasks(ctx context.Context) {
	d.activeMu.RLock()
	tasks := make([]*SyncTask, 0, len(d.activeTasks))
	for _, t := range d.activeTasks {
		tasks = append(tasks, t)
	}
	d.activeMu.RUnlock()

	for _, task := range tasks {
		select {
		case <-d.stopCh:
			return
		default:
		}

		switch task.State {
		case "pending", "running":
			d.checkPendingTask(ctx, task)
		case "failed":
			// 失败重试已关闭：不再重排（队列任务由热重载路径统一清理）
			if !d.retryEnabled {
				continue
			}
			d.checkRetryTask(ctx, task)
		case "canceled":
			// 手动停止：不重排不跟踪（内存表本应已清，此处兜底防御）
			continue
		}
	}
}

func (d *RetryDaemon) checkPendingTask(ctx context.Context, task *SyncTask) {
	// Web 取消会在轮询快照之后移出内存表：已被取消的任务不再改写其状态
	if !d.HasTask(task.ID) {
		return
	}
	if task.AlistTaskID == "" {
		return
	}

	info, err := d.client.TaskInfo(ctx, task.AlistTaskID)
	if err != nil {
		d.logger.Debugf("查询任务状态失败 %s: %v", task.AlistTaskID, err)
		return
	}

	// v4 任务状态为 tache 数字（2=成功），用 TaskTerminal 兼容新旧两种形态
	terminal, success := alist.TaskTerminal(info.State)
	if !terminal {
		return
	}
	if success {
		if _, err := d.client.FSGet(ctx, task.DstPath); err != nil {
			d.logger.Warnf("Alist 报告成功但目标文件不存在: %s, 错误: %v", task.DstPath, err)
			task.Attempts++
			task.LastError = fmt.Sprintf("目标文件验证失败: %v", err)
			if d.retryEnabled {
				task.State = "failed"
				task.NextRetryAt = d.calcNextRetry(task.Attempts)
			} else {
				task.State = "dead_letter"
			}
			if err := d.queue.Save(task); err != nil {
				d.logger.Errorf("保存任务状态失败 %s: %v", task.ID, err)
			}
			return
		}
		task.State = "succeeded"
		task.LastError = ""
		if err := d.queue.Save(task); err != nil {
			d.logger.Errorf("保存任务状态失败 %s: %v", task.ID, err)
		}
		d.logger.Infof("同步任务完成: %s -> %s", task.SrcPath, task.DstPath)
		d.RemoveTask(task.ID)
	} else {
		task.Attempts++
		task.LastError = info.Error
		if task.LastError == "" {
			task.LastError = info.Status
		}
		if d.isMaxAttemptsExceeded(task) || !d.retryEnabled {
			task.State = "dead_letter"
			d.logger.Warnf("同步任务失败不再重试: %s -> %s, 错误: %s",
				task.SrcPath, task.DstPath, info.Status)
		} else {
			task.State = "failed"
			task.NextRetryAt = d.calcNextRetry(task.Attempts)
			d.logger.Infof("同步任务失败，将在 %v 后重试 (第 %d 次): %s",
				time.Until(task.NextRetryAt), task.Attempts, task.SrcPath)
		}
		if err := d.queue.Save(task); err != nil {
			d.logger.Errorf("保存任务状态失败 %s: %v", task.ID, err)
		}
	}
}

func (d *RetryDaemon) checkRetryTask(ctx context.Context, task *SyncTask) {
	// Web 取消会在轮询快照之后移出内存表：已被取消的任务不再改写其状态
	if !d.HasTask(task.ID) {
		return
	}
	if time.Now().Before(task.NextRetryAt) {
		return
	}

	// 直拷任务（无 AlistTaskID、无 RawURL）：先裁决目标与 OpenList 在途任务，再决定是否提交。
	// 禁止在目标存在时盲发 FSCopy（OpenList 会 403 file exists，随后 retryFailed 清理残留
	// 会把已完整的目标删掉）；目标不可见时也不能盲目重提（会重复上传同一文件）。
	if task.AlistTaskID == "" && task.RawURL == "" {
		dstDir := dstDirFromPath(task.DstPath)
		srcDir := dstDirFromPath(task.SrcPath)
		srcName := fileNameFromPath(task.SrcPath)
		fileName := fileNameFromPath(task.DstPath)

		// 源大小用于目标完整性裁决；源已消失视同完成（与 FSCopy 返回 not found 语义一致）
		var wantSize int64
		src, err := d.client.FSGetNoRetry(ctx, task.SrcPath)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if alist.IsNotFound(err) {
				d.logger.Infof("重试源已消失，任务完成（无待同步）: %s", task.SrcPath)
				task.State = "succeeded"
				task.LastError = ""
				d.queue.Save(task)
				d.RemoveTask(task.ID)
				return
			}
			d.logger.Warnf("重试前查询源文件失败，本轮跳过 %s: %v", task.SrcPath, err)
			return
		}
		if src != nil {
			wantSize = src.Size
		}

		// 1) 先判目标：已存在且大小吻合 → 直接成功收尾（不 copy、不 remove）
		existing, ferr := d.client.FSGetNoRetry(ctx, task.DstPath)
		if ferr != nil && !alist.IsNotFound(ferr) {
			if ctx.Err() != nil {
				return
			}
			d.logger.Warnf("重试前检查目标状态失败，本轮跳过 %s: %v", task.DstPath, ferr)
			return
		}
		if ferr == nil && existing != nil && (wantSize <= 0 || existing.Size == wantSize) {
			d.logger.Infof("重试目标已完整，按成功收尾: %s -> %s", task.SrcPath, task.DstPath)
			d.finishRetrySuccess(ctx, task)
			return
		}

		// 2) 目标缺失或不完整：先查 OpenList 在途 copy 任务，命中则接管等待；
		//    查询失败保守跳过本轮，不提交新复制。
		runningTask, lerr := findRunningCopyTask(ctx, d.client, task.SrcPath, task.DstPath)
		if lerr != nil {
			if ctx.Err() != nil {
				return
			}
			d.logger.Warnf("查询服务端在途复制任务失败，跳过重试提交 %s: %v", task.DstPath, lerr)
			return
		}
		initialTaskID := ""
		if runningTask != nil {
			initialTaskID = runningTask.ID
			d.logger.Infof("重试发现目标在途复制任务，接管等待: %s -> %s (task=%s)", task.SrcPath, task.DstPath, runningTask.ID)
		} else {
			// 未命中在途任务才清理不完整残留（安全前提：已确认无匹配运行中任务），再提交
			if existing != nil {
				removePartialWith(ctx, d.client, d.logger, task.DstPath)
			}
			d.logger.Infof("正在重试同步任务: %s -> %s (第 %d 次)", task.SrcPath, task.DstPath, task.Attempts+1)
			if err := d.client.FSCopy(ctx, srcDir, dstDir, []string{srcName}); err != nil {
				if ctx.Err() != nil {
					return
				}
				if alist.IsNotFound(err) {
					d.logger.Infof("重试源已消失，任务完成（无待同步）: %s", task.SrcPath)
					task.State = "succeeded"
					task.LastError = ""
					d.queue.Save(task)
					d.RemoveTask(task.ID)
					return
				}
				d.retryFailed(ctx, task, err)
				return
			}
		}

		// 取消检查：任务被 Web 取消（移出内存表）即视为手动停止——
		// waitCopyDoneWith 内部会尽力服务端取消并清理残留，这里只退出不改状态
		cancelCheck := func() bool { return !d.HasTask(task.ID) }
		done, stopped := waitCopyDoneWith(ctx, d.client, d.logger, task.SyncConfigID, task.SrcPath, task.DstPath, fileName, wantSize, initialTaskID, cancelCheck)
		if stopped {
			d.logger.Infof("重试任务已被手动取消，停止跟踪: %s -> %s", task.SrcPath, task.DstPath)
			return
		}
		if ctx.Err() != nil {
			// 守护停止/热重载：等待被打断，不改状态不记失败
			return
		}
		if done {
			d.finishRetrySuccess(ctx, task)
			return
		}
		d.retryFailed(ctx, task, fmt.Errorf("目标校验不通过"))
		return
	}

	// 失败任务（首次 FSPut 即失败）无 AlistTaskID，直接重新提交离线下载
	if task.AlistTaskID == "" || task.RawURL == "" {
		if task.RawURL == "" {
			task.Attempts++
			task.LastError = "缺少源直链 RawURL，无法重试"
			task.NextRetryAt = d.calcNextRetry(task.Attempts)
			d.queue.Save(task)
			return
		}
		newTaskID, err := d.client.FSPut(ctx, dstDirFromPath(task.DstPath), []alist.FSPutFile{
			{Path: fileNameFromPath(task.DstPath), URL: task.RawURL},
		})
		if err != nil {
			task.Attempts++
			task.LastError = err.Error()
			task.NextRetryAt = d.calcNextRetry(task.Attempts)
			if d.isMaxAttemptsExceeded(task) {
				task.State = "dead_letter"
				d.logger.Errorf("同步任务超过最大重试次数: %s", task.SrcPath)
			}
			d.queue.Save(task)
			return
		}
		task.AlistTaskID = newTaskID
		task.State = "running"
		task.LastError = ""
		if err := d.queue.Save(task); err != nil {
			d.logger.Errorf("保存任务状态失败 %s: %v", task.ID, err)
		}
		return
	}

	if err := d.client.TaskRetry(ctx, task.AlistTaskID); err != nil {
		d.logger.Warnf("TaskRetry 失败 %s, 尝试重新提交: %v", task.AlistTaskID, err)

		newTaskID, err := d.client.FSPut(ctx, dstDirFromPath(task.DstPath), []alist.FSPutFile{
			{Path: fileNameFromPath(task.DstPath), URL: task.RawURL},
		})
		if err != nil {
			task.Attempts++
			task.LastError = err.Error()
			task.NextRetryAt = d.calcNextRetry(task.Attempts)
			if d.isMaxAttemptsExceeded(task) {
				task.State = "dead_letter"
				d.logger.Errorf("同步任务超过最大重试次数: %s", task.SrcPath)
			}
			d.queue.Save(task)
			return
		}
		task.AlistTaskID = newTaskID
	}

	task.State = "running"
	task.LastError = ""
	if err := d.queue.Save(task); err != nil {
		d.logger.Errorf("保存任务状态失败 %s: %v", task.ID, err)
	}
}

// finishRetrySuccess 直拷重试成功收尾：按需删源、置 succeeded、落库并从内存表移除。
func (d *RetryDaemon) finishRetrySuccess(ctx context.Context, task *SyncTask) {
	d.logger.Infof("重试同步任务完成: %s -> %s", task.SrcPath, task.DstPath)
	// delete_src：成功后删源；删失败不改成功结论，只告警（源残留下轮自然跳过）
	if task.DeleteSrc {
		if err := d.client.FSRemove(ctx, dstDirFromPath(task.SrcPath), []string{fileNameFromPath(task.SrcPath)}); err != nil && !alist.IsNotFound(err) {
			d.logger.Errorf("已复制但删除源 %s 失败: %v", task.SrcPath, err)
		} else {
			d.logger.Infof("已删除源: %s", task.SrcPath)
		}
	}
	task.State = "succeeded"
	task.LastError = ""
	d.queue.Save(task)
	d.RemoveTask(task.ID)
}

// retryFailed 直拷重试失败：清残留、计数、退避，超限进死信
func (d *RetryDaemon) retryFailed(ctx context.Context, task *SyncTask, err error) {
	removePartialWith(ctx, d.client, d.logger, task.DstPath)
	task.Attempts++
	task.LastError = err.Error()
	task.NextRetryAt = d.calcNextRetry(task.Attempts)
	if d.isMaxAttemptsExceeded(task) {
		task.State = "dead_letter"
		d.logger.Errorf("同步任务超过最大重试次数: %s", task.SrcPath)
	} else {
		task.State = "failed"
		d.logger.Infof("同步任务失败，将在 %v 后重试 (第 %d 次): %s",
			time.Until(task.NextRetryAt), task.Attempts, task.SrcPath)
	}
	d.queue.Save(task)
}

func (d *RetryDaemon) isMaxAttemptsExceeded(task *SyncTask) bool {
	maxAttempts := d.config.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 10
	}
	return task.Attempts >= maxAttempts
}

func (d *RetryDaemon) calcNextRetry(attempt int) time.Time {
	if d.config.Backoff != "expo" {
		d.config.Backoff = "expo"
	}

	base := 30 * time.Second
	backoff := time.Duration(float64(base) * math.Pow(2, float64(attempt-1)))

	if d.config.Jitter > 0 {
		jitterRange := time.Duration(float64(backoff) * d.config.Jitter)
		if jitterRange > 0 {
			jitter := time.Duration(rand.Int63n(int64(jitterRange*2))) - jitterRange
			backoff += jitter
		}
	}

	maxBackoff := 30 * time.Minute
	if backoff > maxBackoff {
		backoff = maxBackoff
	}
	if backoff < base {
		backoff = base
	}

	return time.Now().Add(backoff)
}

// 辅助函数
func dstDirFromPath(dstPath string) string {
	for i := len(dstPath) - 1; i >= 0; i-- {
		if dstPath[i] == '/' {
			return dstPath[:i]
		}
	}
	return dstPath
}

func fileNameFromPath(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}
