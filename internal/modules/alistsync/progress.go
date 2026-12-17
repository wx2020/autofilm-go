package alistsync

import (
	"sort"
	"sync"
	"time"
)

// CopyProgress 正在复制的文件进度（内存态，供前端进度条轮询）
type CopyProgress struct {
	ConfigID  string    `json:"config_id"`
	File      string    `json:"file"`
	Progress  float64   `json:"progress"`
	SpeedBps  float64   `json:"speed_bps"`
	StartedAt time.Time `json:"started_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Cancel 手动停止请求标记（不入 JSON，前端经 POST /api/sync/cancel 置位）。
	// 停止请求以进度项为载体：项随文件复制生命周期销毁（完成/失败/跳过即清），
	// 因此取消请求不会残留到下一轮同步。
	Cancel bool `json:"-"`
}

var (
	progressMu  sync.Mutex
	progressMap = map[string]*CopyProgress{}
	// progressTTL 停更超时的进度视为过期（任务崩溃未清理时兜底）
	progressTTL = 60 * time.Second
	// cancelAllConfigs 配置级「停止全部」标记：排队中（尚未提交、无进度项）的
	// 文件由 worker 在提交前检查该标记跳过。新一轮 Run 开始时清除，
	// 停止只作用于当轮，不影响下个排期。
	cancelAllConfigs = map[string]struct{}{}
)

// progressKey 进度键：多 worker 下同一配置可同时拷多个文件
func progressKey(configID, file string) string {
	return configID + "\x00" + file
}

// SetCopyProgress 上报进度与速度；StartedAt 只在首次记录（任务启动顺序），后续更新保留
func SetCopyProgress(configID, file string, progress, speedBps float64) {
	progressMu.Lock()
	defer progressMu.Unlock()
	key := progressKey(configID, file)
	now := time.Now()
	if p, ok := progressMap[key]; ok {
		p.Progress = progress
		p.SpeedBps = speedBps
		p.UpdatedAt = now
		return
	}
	progressMap[key] = &CopyProgress{
		ConfigID:  configID,
		File:      file,
		Progress:  progress,
		SpeedBps:  speedBps,
		StartedAt: now,
		UpdatedAt: now,
	}
}

// ClearCopyProgress 清除进度（文件完成/失败/跳过时调用）
func ClearCopyProgress(configID, file string) {
	progressMu.Lock()
	defer progressMu.Unlock()
	delete(progressMap, progressKey(configID, file))
}

// ListCopyProgress 列出未过期的实时进度，按任务启动顺序（StartedAt）排序，
// 前端刷新不再来回跳转
func ListCopyProgress() []CopyProgress {
	progressMu.Lock()
	defer progressMu.Unlock()
	now := time.Now()
	out := make([]CopyProgress, 0, len(progressMap))
	for id, p := range progressMap {
		if now.Sub(p.UpdatedAt) > progressTTL {
			delete(progressMap, id)
			continue
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].File < out[j].File
		}
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// ==================== 手动停止 ====================

// RequestFileCancel 请求停止某配置正在复制的单个文件（进度卡片「停止」按钮）。
// 仅当该文件仍在复制（进度表在案）时受理；返回是否受理。
func RequestFileCancel(configID, file string) bool {
	progressMu.Lock()
	defer progressMu.Unlock()
	p, ok := progressMap[progressKey(configID, file)]
	if !ok {
		return false
	}
	p.Cancel = true
	return true
}

// CancelConfigAll 停止某配置的全部复制：在途文件逐个置停止标记（worker 在
// 等待循环中检测后走服务端取消），并置配置级标记（排队中文件提交前被跳过）。
// 返回受理的在途文件数；配置级标记保留至新一轮 Run 开始（ClearConfigCancelAll）。
func CancelConfigAll(configID string) int {
	progressMu.Lock()
	defer progressMu.Unlock()
	cancelAllConfigs[configID] = struct{}{}
	marked := 0
	for _, p := range progressMap {
		if p.ConfigID != configID {
			continue
		}
		p.Cancel = true
		marked++
	}
	return marked
}

// IsCopyCanceled 查询单文件是否收到停止请求
func IsCopyCanceled(configID, file string) bool {
	progressMu.Lock()
	defer progressMu.Unlock()
	p, ok := progressMap[progressKey(configID, file)]
	return ok && p.Cancel
}

// IsConfigCancelAll 查询配置级停止标记（排队中文件提交前检查）
func IsConfigCancelAll(configID string) bool {
	progressMu.Lock()
	defer progressMu.Unlock()
	_, ok := cancelAllConfigs[configID]
	return ok
}

// ClearConfigCancelAll 清除配置级停止标记（新一轮 Run 开始时调用）
func ClearConfigCancelAll(configID string) {
	progressMu.Lock()
	defer progressMu.Unlock()
	delete(cancelAllConfigs, configID)
}
