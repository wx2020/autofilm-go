package alistsync

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/akimio/autofilm/internal/core"
	"github.com/akimio/autofilm/pkg/alist"
	"github.com/sirupsen/logrus"
)

// PairConfig 同步对配置
type PairConfig struct {
	Src       string `yaml:"src"`
	Dst       string `yaml:"dst"`
	DeleteSrc bool   `yaml:"delete_src"`
	Overwrite string `yaml:"overwrite"` // never, always, if_newer
}

// RetryConfig 重试配置
type RetryConfig struct {
	MaxAttempts int     `yaml:"max_attempts"`
	Backoff     string  `yaml:"backoff"` // expo
	Jitter      float64 `yaml:"jitter"`
}

// Config AlistSync 配置
type Config struct {
	ID           string
	Enable       bool
	RunOnStart   bool
	URL          string
	Username     string
	Password     string
	Token        string
	Pairs        []PairConfig
	RetryEnabled bool // 失败重试总开关：关闭时失败任务不入重试队列（缺省视为关闭，向前兼容）
	Retry        RetryConfig
	WaitTime     float64
	QPSLimit     int // 对 OpenList API 的限流（次/秒），0 表示不限流
	MaxWorkers   int // 同步 worker 数（并发复制数）；0 表示跟随后端 copy_task_threads_num
	Cron         string
}

// AlistSync Alist 同步器
type AlistSync struct {
	config *Config
	client *alist.AlistClient
	queue  *QueueManager
	daemon *RetryDaemon
	logger *logrus.Logger
}

// New 创建 AlistSync 实例
func New(cfg *Config) (*AlistSync, error) {
	client, err := alist.GetClient(cfg.URL, cfg.Username, cfg.Password, cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("创建Alist客户端失败: %w", err)
	}

	// 声明本任务的限流策略（0 表示不限流）。
	// 共享同一服务器+凭据的多个任务共用一个限流器，后启动者的配置生效。
	client.SetRateLimit(cfg.QPSLimit)

	settings := core.GetSettings()
	syncQueueDir := filepath.Join(settings.GetConfigDir(), "sync_queue")
	queue := NewQueueManager(syncQueueDir, core.GetLogger())

	if cfg.RetryEnabled {
		if cfg.Retry.MaxAttempts <= 0 {
			cfg.Retry.MaxAttempts = 10
		}
		if cfg.Retry.Backoff == "" {
			cfg.Retry.Backoff = "expo"
		}
	}

	as := &AlistSync{
		config: cfg,
		client: client,
		queue:  queue,
		logger: core.GetLogger(),
	}

	as.daemon = NewRetryDaemon(client, queue, cfg.ID, &cfg.Retry, cfg.RetryEnabled, as.logger)

	return as, nil
}

// fallbackWorkers 后端不可读时的默认 worker 数
const fallbackWorkers = 3

// resolveWorkers 确定同步 worker 数：显式配置优先，否则跟随后端
// copy_task_threads_num，后端不可读（无管理员权限等）回退默认值。
func (as *AlistSync) resolveWorkers(ctx context.Context) int {
	if as.config.MaxWorkers > 0 {
		return as.config.MaxWorkers
	}
	if n, err := as.client.GetCopyTaskThreads(ctx); err != nil {
		as.logger.Warnf("读取后端 copy_task_threads_num 失败（%v），使用默认 worker 数 %d", err, fallbackWorkers)
		return fallbackWorkers
	} else if n > 0 {
		as.logger.Infof("后端 copy_task_threads_num=%d，启动 %d 个同步 worker", n, n)
		return n
	}
	as.logger.Warnf("后端 copy_task_threads_num 非法，使用默认 worker 数 %d", fallbackWorkers)
	return fallbackWorkers
}

// Run 执行同步（服务端直拷，同步完成即真实落盘，不再提交离线任务）
func (as *AlistSync) Run(ctx context.Context) error {
	// 新一轮开始：清掉上轮残留的配置级停止标记——停止只作用于当轮，
	// 不影响下个排期/手动触发的同步
	ClearConfigCancelAll(as.config.ID)

	as.logger.Infof("开始 AlistSync 同步: %s", as.config.ID)

	// 启动守护重试协程（幂等）：worker 失败的任务入队后由它按退避重试
	as.daemon.Start(ctx)

	// 同步每个 pair
	for _, pair := range as.config.Pairs {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err := as.syncPair(ctx, pair); err != nil {
			as.logger.Errorf("同步 pair 失败 %s -> %s: %v", pair.Src, pair.Dst, err)
		}
	}

	as.logger.Infof("AlistSync 同步完成: %s", as.config.ID)
	return nil
}

// Daemon 返回守护协程（供外部调用 Start/Stop）
func (as *AlistSync) Daemon() *RetryDaemon {
	return as.daemon
}
