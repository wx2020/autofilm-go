package alistsync

import (
	"context"
	"path"
	"strings"

	"github.com/akimio/autofilm/pkg/alist"
)

// copyTaskName OpenList copy 任务 name 解析结果。
// 本地 v4.2.10-wx.2 实测格式（与上游 FileTransferTask.GetName 一致）：
//
//	copy [SourceMount](SourceActualPath) to [DstMount](DstActualPath)
//
// 例如：copy [/local](/tv_series/dir/a.mkv) to [/wo](/电视剧/dir)
// 其中目标侧可能是目标目录（上游当前形态），部分版本/样本也可能是完整目标文件路径，
// 匹配时两种形态都兼容。
type copyTaskName struct {
	SrcMount  string
	SrcActual string
	DstMount  string
	DstActual string
}

// parseCopyTaskName 解析任务 name。返回 ok=false 表示不是可识别的 copy 任务名。
func parseCopyTaskName(name string) (copyTaskName, bool) {
	s := strings.TrimSpace(name)
	const prefix = "copy "
	if len(s) <= len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return copyTaskName{}, false
	}
	s = strings.TrimSpace(s[len(prefix):])

	// [srcMount](srcActual) to [dstMount](dstActual)
	if !strings.HasPrefix(s, "[") {
		return copyTaskName{}, false
	}
	idx := strings.Index(s[1:], "](")
	if idx < 0 {
		return copyTaskName{}, false
	}
	srcMount := s[1 : 1+idx]
	rest := s[1+idx+2:]

	sep := strings.Index(rest, ") to [")
	if sep < 0 {
		return copyTaskName{}, false
	}
	srcActual := rest[:sep]
	rest = rest[sep+len(") to ["):]

	idx = strings.Index(rest, "](")
	if idx < 0 {
		return copyTaskName{}, false
	}
	dstMount := rest[:idx]
	rest = rest[idx+2:]
	if !strings.HasSuffix(rest, ")") {
		return copyTaskName{}, false
	}
	dstActual := rest[:len(rest)-1]

	if strings.TrimSpace(srcActual) == "" || strings.TrimSpace(dstActual) == "" {
		return copyTaskName{}, false
	}
	return copyTaskName{
		SrcMount:  strings.TrimSpace(srcMount),
		SrcActual: strings.TrimSpace(srcActual),
		DstMount:  strings.TrimSpace(dstMount),
		DstActual: strings.TrimSpace(dstActual),
	}, true
}

// cleanAbsPath 归一化为以 / 开头的规范路径。
func cleanAbsPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// pathCandidates 把 [mount](actual) 还原为可能对应的完整逻辑路径候选：
//   - 若 actual 已是完整逻辑路径（如样本里 [/src](/src/a.mkv)），actual 本身即候选；
//   - 常规形态（mount=/local, actual=/tv_series/a.mkv），mount+actual 才是完整逻辑路径。
//
// 两种都纳入比较，避免不同版本/样本对 actual 是否含挂载前缀的差异导致漏匹配。
func pathCandidates(mount, actual string) []string {
	a := cleanAbsPath(actual)
	candidates := []string{a}
	joined := cleanAbsPath(path.Join(cleanAbsPath(mount), actual))
	if joined != a {
		candidates = append(candidates, joined)
	}
	return candidates
}

func candidatesEqualAny(candidates []string, target string) bool {
	for _, c := range candidates {
		if c == target {
			return true
		}
	}
	return false
}

// copyTaskMatches 精确判断任务是否对应 (srcFullPath -> dstPath)。
// srcFullPath 为空时只校验目标侧（用于只拿到目标路径的旧轮询场景）。
// 必须同时匹配源完整路径与目标（完整文件路径或目标目录），避免同名不同目录/
// 文件名子串碰撞误接管。
func copyTaskMatches(task alist.TaskInfoData, srcFullPath, dstPath string) bool {
	parsed, ok := parseCopyTaskName(task.Name)
	if !ok {
		return false
	}
	if srcFullPath != "" {
		srcClean := cleanAbsPath(srcFullPath)
		srcCandidates := pathCandidates(parsed.SrcMount, parsed.SrcActual)
		if !candidatesEqualAny(srcCandidates, srcClean) {
			return false
		}
	}
	dstClean := cleanAbsPath(dstPath)
	dstDir := path.Dir(dstClean)
	dstCandidates := pathCandidates(parsed.DstMount, parsed.DstActual)
	// 目标侧可能是完整文件路径，也可能是目标目录；两种样本都接受。
	if candidatesEqualAny(dstCandidates, dstClean) {
		return true
	}
	return candidatesEqualAny(dstCandidates, dstDir)
}

// isActiveCopyTaskState 判断任务是否值得接管/绑定。
// 本地 v4.2.10-wx.2 实测 undone 列表里会出现 state=3（tache StateCanceling，status 空、
// progress=0）的已取消中任务；TaskTerminal 不把它当终态，但接管它会永远等不到结果。
func isActiveCopyTaskState(state string) bool {
	if terminal, _ := alist.TaskTerminal(state); terminal {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "3", "canceling", "cancelling":
		return false
	default:
		return true
	}
}

// matchCopyTask 在任务列表中按精确路径匹配；onlyActive=true 时跳过终态与取消中任务。
func matchCopyTask(tasks []alist.TaskInfoData, srcFullPath, dstPath string, onlyActive bool) *alist.TaskInfoData {
	for i := range tasks {
		if onlyActive && !isActiveCopyTaskState(tasks[i].State) {
			continue
		}
		if copyTaskMatches(tasks[i], srcFullPath, dstPath) {
			return &tasks[i]
		}
	}
	return nil
}

// findRunningCopyTask 查询 OpenList copy/undone 并精确匹配目标文件在途任务。
// 返回 (nil, nil) 表示没有匹配的在途任务；ListTasks 失败时返回 error，调用方须保守处理，
// 不得按“无任务”直接提交新复制。
func findRunningCopyTask(ctx context.Context, client *alist.AlistClient, srcFullPath, dstPath string) (*alist.TaskInfoData, error) {
	tasks, err := client.ListTasks(ctx, "copy", false)
	if err != nil {
		return nil, err
	}
	return matchCopyTask(tasks, srcFullPath, dstPath, true), nil
}
