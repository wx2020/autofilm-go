package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akimio/autofilm/internal/core"
	"github.com/akimio/autofilm/internal/extensions"
	"github.com/akimio/autofilm/internal/modules/alist2strm"
	"github.com/akimio/autofilm/internal/modules/alistsync"
	"github.com/akimio/autofilm/internal/modules/ani2alist"
	"github.com/akimio/autofilm/internal/modules/filemove"
	"github.com/akimio/autofilm/internal/modules/libraryposter"
	"github.com/akimio/autofilm/internal/storage"
	"github.com/akimio/autofilm/internal/web"
	"github.com/robfig/cron/v3"
	"github.com/sirupsen/logrus"
)

var logger = core.GetLogger()

// alistsync 守护协程注册表：按配置 ID 去重，并发安全地注册与停止。
var (
	daemonsMu   sync.Mutex
	daemonTable = make(map[string]*alistsync.RetryDaemon)
)

// 全局数据库存储
var dbStore *storage.Store

func registerDaemon(configID string, d *alistsync.RetryDaemon) {
	daemonsMu.Lock()
	defer daemonsMu.Unlock()
	// 同一配置换新实例（热重载/再次运行）前先停旧的，避免旧轮询协程残留
	if old, ok := daemonTable[configID]; ok && old != d {
		old.Stop()
	}
	daemonTable[configID] = d
}

func stopAllDaemons() {
	daemonsMu.Lock()
	defer daemonsMu.Unlock()
	for _, d := range daemonTable {
		d.Stop()
	}
}

// drainDisabledAlistSyncRetries 清理「enable 关闭或失败重试关闭」配置的重试队列。
// enable 由 true 改 false（或 retry.enabled 关闭）并热重载后调用：队列任务被删除，
// 配合 stopAllDaemons 停掉旧守护实例，已提交的重试任务即被终止、不再重排。
func drainDisabledAlistSyncRetries() {
	for _, s := range getAlistSyncList() {
		id := getString(s, "id")
		if id == "" {
			continue
		}
		enable := getEnable(s, "enable")
		retryEnabled := false
		if retryRaw, ok := s["retry"].(map[string]interface{}); ok {
			retryEnabled = getBool(retryRaw, "enabled")
		}
		if enable && retryEnabled {
			continue
		}
		queue := alistsync.NewQueueManager(filepath.Join(core.GetSettings().GetConfigDir(), "sync_queue"), logger)
		removed, err := queue.DeleteByConfigID(id)
		if err != nil {
			logger.Errorf("清理 AlistSync %s 重试队列失败: %v", id, err)
			continue
		}
		if removed > 0 {
			logger.Infof("AlistSync %s 已禁用重试（或整体停用），清理重试任务 %d 个", id, removed)
		}
	}
}

// cronLogAdapter 将 logrus 适配为 robfig/cron 的日志接口
type cronLogAdapter struct{ logger *logrus.Logger }

func (a cronLogAdapter) Info(msg string, keysAndValues ...interface{}) {
	a.logger.Infof("%s %v", msg, keysAndValues)
}

func (a cronLogAdapter) Error(err error, msg string, keysAndValues ...interface{}) {
	a.logger.Errorf("%s %v: %v", msg, keysAndValues, err)
}

func newScheduler() *cron.Cron {
	return cron.New(
		// 使用与注册表、WebUI 校验同一份解析器，保证“校验通过即能排期、
		// 排期成功即能算出下次运行”，支持 5/6 段表达式与 @daily 等描述符
		cron.WithParser(web.SharedCronParser()),
		// 捕获任务 panic，避免单个模块异常导致整个进程退出
		cron.WithChain(cron.Recover(cronLogAdapter{logger})),
	)
}

// safeRun 包装模块执行函数：运行前检查启用状态，统一 recover panic
func safeRun(moduleType web.ModuleType, configID string, fn func()) func() {
	return func() {
		if !web.GetModuleRegistry().IsEnabled(moduleType, configID) {
			return
		}
		defer func() {
			if r := recover(); r != nil {
				logger.Errorf("模块 %s/%s 发生panic: %v\n%s", moduleType, configID, r, debug.Stack())
			}
		}()
		fn()
	}
}

// withSingleFlight 保证同一任务同时只跑一个。
// 定时触发（cron/run_on_start）经此包装抢占执行锁；手动触发由
// handleRunModule 在响应前抢占。抢占失败说明上次运行尚未结束，
// 直接跳过，避免多次点击运行导致任务累加。
func withSingleFlight(moduleType web.ModuleType, configID string, fn func()) func() {
	return func() {
		if !web.GetModuleRegistry().TryAcquireRun(moduleType, configID) {
			logger.Warnf("模块 %s/%s 上次运行尚未结束，跳过本次触发", moduleType, configID)
			return
		}
		defer web.GetModuleRegistry().ReleaseRun(moduleType, configID)
		fn()
	}
}

// schedulerHolder 并发安全的调度器容器，
// 主协程与配置重载协程通过它共享 cron 实例，消除变量级数据竞争。
type schedulerHolder struct {
	mu        sync.Mutex
	scheduler *cron.Cron
}

func (h *schedulerHolder) set(c *cron.Cron) {
	h.mu.Lock()
	h.scheduler = c
	h.mu.Unlock()
}

func (h *schedulerHolder) current() *cron.Cron {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.scheduler
}

func (h *schedulerHolder) stopActive() {
	h.mu.Lock()
	c := h.scheduler
	h.mu.Unlock()
	if c != nil {
		<-c.Stop().Done()
	}
}

func main() {
	// 打印启动横幅
	extensions.PrintBanner(core.AppVersion())

	// 初始化配置
	settings := core.GetSettings()

	// 初始化 SQLite 数据库（P3）
	dataDir := settings.GetDataDir()
	dbCfg := storage.DefaultConfig(dataDir)
	database, err := storage.InitDB(dbCfg)
	if err != nil {
		fmt.Printf("初始化数据库失败: %v\n", err)
		os.Exit(1)
	}

	// 执行数据库迁移
	if err := storage.RunMigrations(database); err != nil {
		fmt.Printf("数据库迁移失败: %v\n", err)
		os.Exit(1)
	}

	// 加载/生成加密密钥
	key, err := storage.LoadOrCreateKey(dataDir)
	if err != nil {
		fmt.Printf("初始化加密密钥失败: %v\n", err)
		os.Exit(1)
	}

	dbStore = storage.NewStore(database, key)
	storage.SetGlobalStore(dbStore)
	// 收敛上次退出时残留的 running 记录（运行中状态只活在内存，重启后不再有效）
	if n, err := dbStore.MarkInterruptedTaskRuns(); err != nil {
		fmt.Printf("收敛中断的运行记录失败: %v\n", err)
	} else if n > 0 {
		fmt.Printf("已将 %d 条中断的运行记录标记为 interrupted\n", n)
	}
	if err := dbStore.MigrateModuleType("alissync", "alistsync"); err != nil {
		fmt.Printf("模块类型迁移失败: %v\n", err)
		os.Exit(1)
	}
	if appSettings, err := dbStore.GetAppSettings(); err == nil {
		settings.ApplyRuntimeSettings(appSettings.Debug, appSettings.Timezone)
	}
	if imported, err := storage.ImportLegacyYAML(dbStore, settings.GetConfigFile()); err != nil {
		fmt.Printf("旧 YAML 配置迁移失败: %v\n", err)
	} else if imported > 0 {
		fmt.Printf("已将 %d 条旧 YAML 模块配置迁移到 SQLite\n", imported)
	}

	// SQLite 设置加载完成后初始化日志，使调试模式立即生效。
	core.InitLogger()
	logger = core.GetLogger()
	// 接通日志到 WebSocket 直播的钩子：InitLogger 重建了 logger 实例，
	// 必须在此之后挂载，否则 /api/logs/stream 永远收不到日志。
	core.AddLogHook(web.GetLogHook())
	logger.Infof("AutoFilm %s 启动中...", core.AppVersion())
	logger.Debugf("是否开启DEBUG模式: %v", settings.IsDebug())
	if dbStore != nil {
		logger.Info("数据库初始化完成")
	}

	// 创建上下文
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 启动 Web 服务
	webCfg := &web.WebConfig{
		Enabled: settings.GetWebEnabled(),
		Host:    settings.GetWebHost(),
		Port:    settings.GetWebPort(),
		Token:   settings.GetWebToken(),
	}
	if dbStore != nil {
		if appSettings, err := dbStore.GetAppSettings(); err == nil {
			webCfg.Enabled = appSettings.WebEnabled
			webCfg.Host = appSettings.WebHost
			webCfg.Port = appSettings.WebPort
			webCfg.Token = appSettings.WebToken
		}
	}
	if value, ok := os.LookupEnv("AUTOFILM_WEB_HOST"); ok {
		webCfg.Host = value
	}
	if value, ok := os.LookupEnv("AUTOFILM_WEB_TOKEN"); ok {
		webCfg.Token = value
	}
	if value, ok := os.LookupEnv("AUTOFILM_WEB_PORT"); ok {
		if port, err := strconv.Atoi(value); err == nil {
			webCfg.Port = port
		}
	}
	if value, ok := os.LookupEnv("AUTOFILM_WEB_ENABLED"); ok {
		if enabled, err := strconv.ParseBool(value); err == nil {
			webCfg.Enabled = enabled
		}
	}
	webServer := web.NewServer(webCfg)
	if err := webServer.Start(); err != nil {
		logger.Errorf("Web服务启动失败: %v", err)
	}

	// 创建cron调度器
	scheduler := &schedulerHolder{}
	cronScheduler := newScheduler()

	// 添加Alist2Strm任务
	if err := addAlist2StrmJobs(cronScheduler, true); err != nil {
		logger.Errorf("添加Alist2Strm任务失败: %v", err)
	} else {
		logger.Info("Alist2Strm任务添加完成")
	}

	// 添加Ani2Alist任务
	if err := addAni2AlistJobs(cronScheduler, true); err != nil {
		logger.Errorf("添加Ani2Alist任务失败: %v", err)
	} else {
		logger.Info("Ani2Alist任务添加完成")
	}

	// 添加LibraryPoster任务
	if err := addLibraryPosterJobs(cronScheduler, true); err != nil {
		logger.Errorf("添加LibraryPoster任务失败: %v", err)
	} else {
		logger.Info("LibraryPoster任务添加完成")
	}

	// 添加FileMove任务
	if err := addFileMoveJobs(cronScheduler, true); err != nil {
		logger.Errorf("添加 FileMove 任务失败: %v", err)
	}

	// 添加AlistSync任务
	if err := addAlistSyncJobs(cronScheduler, true); err != nil {
		logger.Errorf("添加AlistSync任务失败: %v", err)
	} else {
		logger.Info("AlistSync任务添加完成")
	}

	// 启动即清理已停用/已关闭重试配置的历史队列任务，防止守护恢复执行它们
	drainDisabledAlistSyncRetries()

	// 启动调度器
	scheduler.set(cronScheduler)
	cronScheduler.Start()
	logger.Info("AutoFilm启动完成")

	// 监听配置重载信号（热重载）
	go func() {
		reloadCh := core.ReloadCh()
		for {
			select {
			case <-reloadCh:
				logger.Info("检测到配置变更，正在重建定时任务...")
				// 停止当前调度器并清空模块注册表
				scheduler.stopActive()
				web.GetModuleRegistry().Clear()

				// 停掉旧 alistsync 守护实例并清理已停用/已关闭重试配置的队列任务：
				// enable true→false 或 retry.enabled 关闭后，旧实例不再重排、已提交任务被清除
				stopAllDaemons()
				drainDisabledAlistSyncRetries()

				// 重建 cron 调度器（热重载不触发 run_on_start，只在进程启动时触发一次）
				newSched := newScheduler()
				addAlist2StrmJobs(newSched, false)
				addAni2AlistJobs(newSched, false)
				addLibraryPosterJobs(newSched, false)
				addAlistSyncJobs(newSched, false)
				addFileMoveJobs(newSched, false)

				scheduler.set(newSched)
				newSched.Start()
				logger.Info("定时任务重建完成")
			case <-ctx.Done():
				return
			}
		}
	}()

	// 等待退出信号
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	<-sigCh
	logger.Info("接收到退出信号，正在关闭...")

	// 停止调度器
	scheduler.stopActive()

	// 停止 alistsync 守护协程
	stopAllDaemons()

	// 关闭 Web 服务
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	webServer.Shutdown(shutdownCtx)

	logger.Info("AutoFilm程序退出！")

	// 打印退出横幅
	extensions.PrintBanner(core.AppVersion())
}

func getAlist2StrmList() []map[string]interface{} {
	return getModuleConfigs("alist2strm")
}

func getAni2AlistList() []map[string]interface{} {
	return getModuleConfigs("ani2alist")
}

func getAlistSyncList() []map[string]interface{} {
	return getModuleConfigs("alistsync")
}

func getFileMoveList() []map[string]interface{} {
	return getModuleConfigs("filemove")
}

func getModuleConfigs(moduleType string) []map[string]interface{} {
	if s := storage.GlobalStore(); s != nil {
		if list, err := s.ListModuleConfigs(moduleType); err == nil {
			return list
		}
	}
	return []map[string]interface{}{}
}

// addAlist2StrmJobs 添加Alist2Strm定时任务
// fireRunOnStart 为 true 时才会触发 run_on_start 任务：进程启动传 true，配置热重载传 false
func addAlist2StrmJobs(c *cron.Cron, fireRunOnStart bool) error {
	serverList := getAlist2StrmList()

	if len(serverList) == 0 {
		logger := core.GetLogger()
		logger.Warn("未检测到Alist2Strm模块配置")
		return nil
	}

	logger := core.GetLogger()
	logger.Info("检测到Alist2Strm模块配置，正在添加至后台任务")

	for _, server := range serverList {
		config, err := parseAlist2StrmConfig(server)
		if err != nil {
			logger.Errorf("解析Alist2Strm配置失败: %v", err)
			continue
		}

		if config.Cron == "" {
			logger.Warnf("%s 未设置cron表达式", config.ID)
			continue
		}

		entry := &web.ModuleEntry{
			Type:    web.ModuleAlist2Strm,
			ID:      config.ID,
			Enabled: config.Enable,
			Cron:    config.Cron,
		}
		entry.RunFunc = safeRun(web.ModuleAlist2Strm, config.ID, func() {
			err := web.TrackRun(string(web.ModuleAlist2Strm), config.ID, func() error {
				a2s, err := alist2strm.New(config)
				if err != nil {
					return err
				}
				return a2s.Run(context.Background())
			})
			if err != nil {
				logger.Errorf("Alist2Strm运行失败: %v", err)
			}
		})
		web.GetModuleRegistry().Register(entry)

		runA2S := withSingleFlight(web.ModuleAlist2Strm, config.ID, entry.RunFunc)

		_, err = c.AddFunc(config.Cron, runA2S)

		if err != nil {
			logger.Errorf("添加定时任务失败 %s: %v", config.ID, err)
		} else {
			logger.Infof("%s 已被添加至后台任务 (cron: %s)", config.ID, config.Cron)
		}

		// run_on_start 仅在进程启动时触发，配置热重载不再重复触发
		if fireRunOnStart && config.RunOnStart && config.Enable {
			logger.Infof("%s 已配置 run_on_start，启动时立即执行一次", config.ID)
			go runA2S()
		}
	}

	return nil
}

// addAni2AlistJobs 添加Ani2Alist定时任务
// fireRunOnStart 为 true 时才会触发 run_on_start 任务：进程启动传 true，配置热重载传 false
func addAni2AlistJobs(c *cron.Cron, fireRunOnStart bool) error {
	list := getAni2AlistList()

	if len(list) == 0 {
		logger := core.GetLogger()
		logger.Warn("未检测到Ani2Alist模块配置")
		return nil
	}

	logger := core.GetLogger()
	logger.Info("检测到Ani2Alist模块配置，正在添加至后台任务")

	for _, server := range list {
		config, err := parseAni2AlistConfig(server)
		if err != nil {
			logger.Errorf("解析Ani2Alist配置失败: %v", err)
			continue
		}

		if config.Cron == "" {
			logger.Warnf("%s 未设置cron表达式", config.ID)
			continue
		}

		entry := &web.ModuleEntry{
			Type:    web.ModuleAni2Alist,
			ID:      config.ID,
			Enabled: config.Enable,
			Cron:    config.Cron,
		}
		entry.RunFunc = safeRun(web.ModuleAni2Alist, config.ID, func() {
			err := web.TrackRun(string(web.ModuleAni2Alist), config.ID, func() error {
				a2a, err := ani2alist.New(config)
				if err != nil {
					return err
				}
				return a2a.Run(context.Background())
			})
			if err != nil {
				logger.Errorf("Ani2Alist运行失败: %v", err)
			}
		})
		web.GetModuleRegistry().Register(entry)

		runA2A := withSingleFlight(web.ModuleAni2Alist, config.ID, entry.RunFunc)

		_, err = c.AddFunc(config.Cron, runA2A)

		if err != nil {
			logger.Errorf("添加定时任务失败 %s: %v", config.ID, err)
		} else {
			logger.Infof("%s 已被添加至后台任务 (cron: %s)", config.ID, config.Cron)
		}

		// run_on_start 仅在进程启动时触发，配置热重载不再重复触发
		if fireRunOnStart && config.RunOnStart && config.Enable {
			logger.Infof("%s 已配置 run_on_start，启动时立即执行一次", config.ID)
			go runA2A()
		}
	}

	return nil
}

// addLibraryPosterJobs 添加LibraryPoster定时任务
// fireRunOnStart 为 true 时才会触发 run_on_start 任务：进程启动传 true，配置热重载传 false
func addLibraryPosterJobs(c *cron.Cron, fireRunOnStart bool) error {
	list := getModuleConfigs("libraryposter")

	if len(list) == 0 {
		logger := core.GetLogger()
		logger.Warn("未检测到LibraryPoster模块配置")
		return nil
	}

	logger := core.GetLogger()
	logger.Info("检测到LibraryPoster模块配置，正在添加至后台任务")

	for _, poster := range list {
		config, err := parseLibraryPosterConfig(poster)
		if err != nil {
			logger.Errorf("解析LibraryPoster配置失败: %v", err)
			continue
		}

		if config.Cron == "" {
			logger.Warnf("%s 未设置cron表达式", config.ID)
			continue
		}

		entry := &web.ModuleEntry{
			Type:    web.ModuleLibraryPoster,
			ID:      config.ID,
			Enabled: config.Enable,
			Cron:    config.Cron,
		}
		entry.RunFunc = safeRun(web.ModuleLibraryPoster, config.ID, func() {
			err := web.TrackRun(string(web.ModuleLibraryPoster), config.ID, func() error {
				lp, err := libraryposter.New(config)
				if err != nil {
					return err
				}
				return lp.Run(context.Background())
			})
			if err != nil {
				logger.Errorf("LibraryPoster运行失败: %v", err)
			}
		})
		web.GetModuleRegistry().Register(entry)

		runLP := withSingleFlight(web.ModuleLibraryPoster, config.ID, entry.RunFunc)

		_, err = c.AddFunc(config.Cron, runLP)

		if err != nil {
			logger.Errorf("添加定时任务失败 %s: %v", config.ID, err)
		} else {
			logger.Infof("%s 已被添加至后台任务 (cron: %s)", config.ID, config.Cron)
		}

		// run_on_start 仅在进程启动时触发，配置热重载不再重复触发
		if fireRunOnStart && config.RunOnStart && config.Enable {
			logger.Infof("%s 已配置 run_on_start，启动时立即执行一次", config.ID)
			go runLP()
		}
	}

	return nil
}

// addAlistSyncJobs 添加AlistSync定时任务
// fireRunOnStart 为 true 时才会触发 run_on_start 任务：进程启动传 true，配置热重载传 false
func addAlistSyncJobs(c *cron.Cron, fireRunOnStart bool) error {
	list := getAlistSyncList()

	if len(list) == 0 {
		logger := core.GetLogger()
		logger.Warn("未检测到AlistSync模块配置")
		return nil
	}

	logger := core.GetLogger()
	logger.Info("检测到AlistSync模块配置，正在添加至后台任务")

	for _, s := range list {
		config, err := parseAlistSyncConfig(s)
		if err != nil {
			logger.Errorf("解析AlistSync配置失败: %v", err)
			continue
		}

		if config.Cron == "" {
			logger.Warnf("AlistSync %s 未设置cron表达式", config.ID)
			continue
		}

		entry := &web.ModuleEntry{
			Type:    web.ModuleAlistSync,
			ID:      config.ID,
			Enabled: config.Enable,
			Cron:    config.Cron,
		}
		entry.RunFunc = safeRun(web.ModuleAlistSync, config.ID, func() {
			err := web.TrackRun(string(web.ModuleAlistSync), config.ID, func() error {
				syncer, err := alistsync.New(config)
				if err != nil {
					return err
				}
				registerDaemon(config.ID, syncer.Daemon())
				return syncer.Run(context.Background())
			})
			if err != nil {
				logger.Errorf("AlistSync运行失败: %v", err)
			}
		})
		web.GetModuleRegistry().Register(entry)

		runSync := withSingleFlight(web.ModuleAlistSync, config.ID, entry.RunFunc)

		_, err = c.AddFunc(config.Cron, runSync)

		if err != nil {
			logger.Errorf("添加定时任务失败 %s: %v", config.ID, err)
		} else {
			logger.Infof("AlistSync %s 已被添加至后台任务 (cron: %s)", config.ID, config.Cron)
		}

		// run_on_start 仅在进程启动时触发，配置热重载不再重复触发
		if fireRunOnStart && config.RunOnStart && config.Enable {
			logger.Infof("AlistSync %s 已配置 run_on_start，启动时立即执行一次", config.ID)
			go runSync()
		}
	}

	return nil
}

// parseAlistSyncConfig 解析AlistSync配置
func addFileMoveJobs(c *cron.Cron, fireRunOnStart bool) error {
	list := getFileMoveList()
	if len(list) == 0 {
		return nil
	}

	logger := core.GetLogger()
	for _, raw := range list {
		config, err := parseFileMoveConfig(raw)
		if err != nil {
			logger.Errorf("解析 FileMove 配置失败: %v", err)
			continue
		}
		if config.Cron == "" {
			logger.Warnf("FileMove %s 未设置 cron 表达式", config.ID)
			continue
		}

		entry := &web.ModuleEntry{
			Type:    web.ModuleFileMove,
			ID:      config.ID,
			Enabled: config.Enable,
			Cron:    config.Cron,
		}
		entry.RunFunc = safeRun(web.ModuleFileMove, config.ID, func() {
			err := web.TrackRun(string(web.ModuleFileMove), config.ID, func() error {
				mover, err := filemove.New(config)
				if err != nil {
					return err
				}
				report, err := mover.Move(context.Background())
				logger.Infof("FileMove %s 完成：扫描=%d 匹配=%d 重命名=%d 移动=%d 删除目录=%d 跳过=%d 错误=%d",
					config.ID, report.Scanned, report.Matched, report.Renamed, report.Moved, report.RemovedDirs, report.Skipped, len(report.Errors))
				return err
			})
			if err != nil {
				logger.Errorf("FileMove 运行失败: %v", err)
			}
		})
		web.GetModuleRegistry().Register(entry)
		runFileMove := withSingleFlight(web.ModuleFileMove, config.ID, entry.RunFunc)
		if _, err := c.AddFunc(config.Cron, runFileMove); err != nil {
			logger.Errorf("添加 FileMove 任务失败 %s: %v", config.ID, err)
		}
		// run_on_start 仅在进程启动时触发，配置热重载不再重复触发
		if fireRunOnStart && config.RunOnStart && config.Enable {
			go runFileMove()
		}
	}
	return nil
}

func parseFileMoveConfig(m map[string]interface{}) (*filemove.Config, error) {
	config := &filemove.Config{
		ID:                getString(m, "id"),
		Enable:            getEnable(m, "enable"),
		RunOnStart:        getBool(m, "run_on_start"),
		SourceDir:         getString(m, "source_dir"),
		TargetDir:         getString(m, "target_dir"),
		Regex:             getString(m, "regex"),
		MinSize:           0,
		MaxSize:           0,
		Overwrite:         getBool(m, "overwrite"),
		Flatten:           getBool(m, "flatten"),
		RenameRegex:       getString(m, "rename_regex"),
		RenameReplacement: getString(m, "rename_replacement"),
		RemoveMatchedDirs: getBool(m, "remove_matched_dirs"),
		Cron:              getString(m, "cron"),
		Backend:           getString(m, "backend"),
		URL:               getString(m, "url"),
		Username:          getString(m, "username"),
		Password:          getString(m, "password"),
		Token:             getString(m, "token"),
		QPSLimit:          getInt(m, "qps_limit"),
	}
	if value, ok := m["size"]; ok && value != nil && strings.TrimSpace(getString(m, "size")) != "" {
		size, err := filemove.ParseSize(value)
		if err != nil {
			return nil, fmt.Errorf("parse filemove size: %w", err)
		}
		config.Size = &size
	}
	for key, target := range map[string]*int64{"min_size": &config.MinSize, "max_size": &config.MaxSize} {
		if value, ok := m[key]; ok && value != nil && strings.TrimSpace(getString(m, key)) != "" {
			size, err := filemove.ParseSize(value)
			if err != nil {
				return nil, fmt.Errorf("parse filemove %s: %w", key, err)
			}
			*target = size
		}
	}
	return config, nil
}

func parseAlistSyncConfig(m map[string]interface{}) (*alistsync.Config, error) {
	config := &alistsync.Config{
		ID:         getString(m, "id"),
		Enable:     getEnable(m, "enable"),
		RunOnStart: getBool(m, "run_on_start"),
		URL:        getString(m, "url"),
		Username:   getString(m, "username"),
		Password:   getString(m, "password"),
		Token:      getString(m, "token"),
		WaitTime:   getFloat64(m, "wait_time"),
		QPSLimit:   getInt(m, "qps_limit"),
		MaxWorkers: getInt(m, "max_workers"),
		Cron:       getString(m, "cron"),
	}

	// 解析 pairs
	if pairsRaw, ok := m["pairs"].([]interface{}); ok {
		for _, p := range pairsRaw {
			if pairMap, ok := p.(map[string]interface{}); ok {
				pair := alistsync.PairConfig{
					Src:       getString(pairMap, "src"),
					Dst:       getString(pairMap, "dst"),
					DeleteSrc: getBool(pairMap, "delete_src"),
					Overwrite: getString(pairMap, "overwrite"),
				}
				config.Pairs = append(config.Pairs, pair)
			}
		}
	}

	// 解析 retry（enabled 为失败重试总开关，缺省视为关闭，向前兼容旧配置）
	if retryRaw, ok := m["retry"].(map[string]interface{}); ok {
		config.RetryEnabled = getBool(retryRaw, "enabled")
		config.Retry = alistsync.RetryConfig{
			MaxAttempts: getInt(retryRaw, "max_attempts"),
			Backoff:     getString(retryRaw, "backoff"),
			Jitter:      getFloat64(retryRaw, "jitter"),
		}
	}

	// 默认值（仅在重试开启时生效；关闭时保持零值，运行时按关闭处理）
	if config.RetryEnabled {
		if config.Retry.MaxAttempts <= 0 {
			config.Retry.MaxAttempts = 10
		}
		if config.Retry.Backoff == "" {
			config.Retry.Backoff = "expo"
		}
	}

	return config, nil
}

// parseAlist2StrmConfig 解析Alist2Strm配置
func parseAlist2StrmConfig(m map[string]interface{}) (*alist2strm.Config, error) {
	config := &alist2strm.Config{
		ID:             getString(m, "id"),
		Enable:         getEnable(m, "enable"),
		RunOnStart:     getBool(m, "run_on_start"),
		URL:            getString(m, "url"),
		Token:          getString(m, "token"),
		PublicURL:      getString(m, "public_url"),
		SourceDir:      getString(m, "source_dir"),
		TargetDir:      getString(m, "target_dir"),
		FlattenMode:    getBool(m, "flatten_mode"),
		Subtitle:       getBool(m, "subtitle"),
		Image:          getBool(m, "image"),
		NFO:            getBool(m, "nfo"),
		Mode:           getString(m, "mode"),
		Overwrite:      getBool(m, "overwrite"),
		OtherExt:       getString(m, "other_ext"),
		MaxWorkers:     getInt(m, "max_workers"),
		MaxDownloaders: getInt(m, "max_downloaders"),
		WaitTime:       getFloat64(m, "wait_time"),
		SyncServer:     getBool(m, "sync_server"),
		SyncIgnore:     getString(m, "sync_ignore"),
		ScanMode:       getString(m, "scan_mode"),
		QPSLimit:       getInt(m, "qps_limit"),
		Cron:           getString(m, "cron"),
	}

	// 解析智能保护配置
	if sp, ok := m["smart_protection"].(map[string]interface{}); ok {
		config.SmartProtection = &alist2strm.SmartProtectionConfig{
			Enabled:    getBool(sp, "enabled"),
			Threshold:  getInt(sp, "threshold"),
			GraceScans: getInt(sp, "grace_scans"),
		}
	}

	// 设置默认值
	if config.Mode == "" {
		config.Mode = "AlistURL"
	}
	if config.MaxWorkers <= 0 {
		config.MaxWorkers = 50
	}
	if config.MaxDownloaders <= 0 {
		config.MaxDownloaders = 5
	}

	// alist2strm 已移除用户名密码登录，仅支持 Token
	if config.Token == "" {
		return nil, fmt.Errorf("alist2strm[%s] 缺少 token：已移除用户名密码登录，请配置 token", config.ID)
	}

	return config, nil
}

// parseAni2AlistConfig 解析Ani2Alist配置
func parseAni2AlistConfig(m map[string]interface{}) (*ani2alist.Config, error) {
	config := &ani2alist.Config{
		ID:         getString(m, "id"),
		Enable:     getEnable(m, "enable"),
		RunOnStart: getBool(m, "run_on_start"),
		URL:        getString(m, "url"),
		Username:   getString(m, "username"),
		Password:   getString(m, "password"),
		Token:      getString(m, "token"),
		TargetDir:  getString(m, "target_dir"),
		RSSUpdate:  getBool(m, "rss_update"),
		SrcDomain:  getString(m, "src_domain"),
		RSSDomain:  getString(m, "rss_domain"),
		KeyWord:    getString(m, "key_word"),
		Cron:       getString(m, "cron"),
	}

	// 处理可选的年月参数
	if year, ok := m["year"].(int); ok {
		config.Year = &year
	}
	if month, ok := m["month"].(int); ok {
		config.Month = &month
	}

	return config, nil
}

// parseLibraryPosterConfig 解析LibraryPoster配置
func parseLibraryPosterConfig(m map[string]interface{}) (*libraryposter.Config, error) {
	config := &libraryposter.Config{
		ID:               getString(m, "id"),
		Enable:           getEnable(m, "enable"),
		RunOnStart:       getBool(m, "run_on_start"),
		URL:              getString(m, "url"),
		APIKey:           getString(m, "api_key"),
		TitleFontPath:    getString(m, "title_font_path"),
		SubtitleFontPath: getString(m, "subtitle_font_path"),
		Cron:             getString(m, "cron"),
	}

	// 解析媒体库配置列表
	if cfgs, ok := m["configs"].([]interface{}); ok {
		for _, cfg := range cfgs {
			if cfgMap, ok := cfg.(map[string]interface{}); ok {
				libCfg := libraryposter.LibraryConfig{
					LibraryName: getString(cfgMap, "library_name"),
					Title:       getString(cfgMap, "title"),
					Subtitle:    getString(cfgMap, "subtitle"),
					Limit:       getInt(cfgMap, "limit"),
				}
				config.Configs = append(config.Configs, libCfg)
			}
		}
	}

	return config, nil
}

// 辅助函数：从map中获取值
func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case string:
			return val
		case int:
			return fmt.Sprintf("%d", val)
		case int64:
			return fmt.Sprintf("%d", val)
		case float64:
			// 整数值的 float64 也转成字符串，避免 yaml 把 115 解析为 float 又丢失
			return fmt.Sprintf("%g", val)
		case bool:
			if val {
				return "true"
			}
			return "false"
		}
	}
	return ""
}

func getBool(m map[string]interface{}, key string) bool {
	if v, ok := m[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// getEnable 读取启动开关字段，缺省视为启用
func getEnable(m map[string]interface{}, key string) bool {
	if v, ok := m[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return true
}

func getInt(m map[string]interface{}, key string) int {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case int:
			return val
		case float64:
			return int(val)
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				return n
			}
		}
	}
	return 0
}

func getInt64(m map[string]interface{}, key string) int64 {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case int:
			return int64(val)
		case int8:
			return int64(val)
		case int16:
			return int64(val)
		case int32:
			return int64(val)
		case int64:
			return val
		case uint:
			return int64(val)
		case uint64:
			return int64(val)
		case float64:
			return int64(val)
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

func getFloat64(m map[string]interface{}, key string) float64 {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case float64:
			return val
		case int:
			return float64(val)
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
				return f
			}
		}
	}
	return 0
}
