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
}

var (
	progressMu  sync.Mutex
	progressMap = map[string]*CopyProgress{}
	// progressTTL 停更超时的进度视为过期（任务崩溃未清理时兜底）
	progressTTL = 60 * time.Second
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
