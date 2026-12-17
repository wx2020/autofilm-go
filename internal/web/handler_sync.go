package web

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/akimio/autofilm/internal/modules/alistsync"
	"github.com/akimio/autofilm/internal/storage"
	"github.com/go-chi/chi/v5"
)

// handleSyncActive GET /api/sync/active 正在复制的文件实时进度（内存态，供前端进度条）
func (s *Server) handleSyncActive(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, alistsync.ListCopyProgress())
}

// handleSyncCancel POST /api/sync/cancel 手动停止实时复制任务（内存态）。
// body {"config_id":"x","file":"a.mkv"} 停止单个在途文件（进度卡片按钮）；
// 省略 file 停止该配置全部：在途逐个停止 + 排队中文件提交前被跳过，
// 且不进失败重试队列（不算 failed，防止守护复活）。
func (s *Server) handleSyncCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ConfigID string `json:"config_id"`
		File     string `json:"file"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if req.ConfigID == "" {
		writeJSONError(w, http.StatusBadRequest, "config_id 不能为空")
		return
	}
	if req.File != "" {
		if !alistsync.RequestFileCancel(req.ConfigID, req.File) {
			writeJSONError(w, http.StatusNotFound, "该文件当前不在复制中")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "canceled": 1})
		return
	}
	n := alistsync.CancelConfigAll(req.ConfigID)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "canceled": n})
}

func (s *Server) handleGetSyncQueue(w http.ResponseWriter, _ *http.Request) {
	store := storage.GlobalStore()
	if store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "数据库不可用")
		return
	}
	tasks, err := store.ListAllSyncTasks()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) handleRetrySyncTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "tid"), 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "任务 ID 无效")
		return
	}
	store := storage.GlobalStore()
	task, err := store.GetSyncTaskByID(id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "任务未找到")
		return
	}
	task.State = "failed"
	task.LastError = "手动触发重试"
	now := time.Now()
	task.NextRetryAt = &now
	if err := store.UpdateSyncTask(task); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// handleCancelSyncTask POST /api/sync/queue/cancel/{tid} 取消队列任务。
// failed/pending/dead_letter：停止后续重试并标记 canceled；
// running：停止跟踪 + 尽力取消服务端任务，标记 canceled（与删除不同，
// canceled 行保留在队列中可追溯、可删除）。canceled 行删除走原有 DELETE。
func (s *Server) handleCancelSyncTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "tid"), 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "任务 ID 无效")
		return
	}
	store := storage.GlobalStore()
	if store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "数据库不可用")
		return
	}
	task, err := store.GetSyncTaskByID(id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "任务未找到")
		return
	}
	switch task.State {
	case "succeeded":
		writeJSONError(w, http.StatusConflict, "任务已完成，无需取消")
		return
	case "canceled":
		writeJSONError(w, http.StatusConflict, "任务已取消")
		return
	}
	task.State = "canceled"
	task.LastError = "手动取消"
	task.NextRetryAt = nil
	if err := store.UpdateSyncTask(task); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	alistsync.CancelTaskFromDaemons(task.DstPath, task.AlistTaskID)
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// handleDeleteSyncTask DELETE /api/sync/queue/{tid} 删除同步队列任务。
// 运行中任务不允许删（先等它跑完或先取消）；删除同步清守护协程内存表，防止下轮 poll 写活。
func (s *Server) handleDeleteSyncTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "tid"), 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "任务 ID 无效")
		return
	}
	store := storage.GlobalStore()
	task, err := store.GetSyncTaskByID(id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "任务未找到")
		return
	}
	if task.State == "running" {
		writeJSONError(w, http.StatusConflict, "任务运行中，请稍后再删")
		return
	}
	if err := store.DeleteSyncTaskByDstPath(task.DstPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	alistsync.DropTaskFromDaemons(task.DstPath)
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleTaskRuns(w http.ResponseWriter, _ *http.Request) {
	runs, err := storage.GlobalStore().ListRecentTaskRuns(200)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, runs)
}
