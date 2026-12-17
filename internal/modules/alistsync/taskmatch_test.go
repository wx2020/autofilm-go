package alistsync

import (
	"testing"

	"github.com/akimio/autofilm/pkg/alist"
)

// TestParseCopyTaskNameForms 覆盖本地真实样本的目标目录形态与仓库历史样本的完整目标文件形态。
func TestParseCopyTaskNameForms(t *testing.T) {
	cases := []struct {
		name                           string
		mount, actual, dmount, dactual string
		ok                             bool
	}{
		{
			// 本地 OpenList v4.2.10-wx.2 实测形态：目标侧是目标目录
			name:  "copy [/local](/tv_series/无声的回响.S01E04.mkv) to [/wo](/电视剧/无声的回响)",
			mount: "/local", actual: "/tv_series/无声的回响.S01E04.mkv",
			dmount: "/wo", dactual: "/电视剧/无声的回响", ok: true,
		},
		{
			// 仓库历史样本形态：目标侧是完整目标文件路径
			name:  "copy [/src](/src/a.mkv) to [/dst](/dst/a.mkv)",
			mount: "/src", actual: "/src/a.mkv",
			dmount: "/dst", dactual: "/dst/a.mkv", ok: true,
		},
		{
			// 路径含方括号与括号（真实剧名）
			name:  "copy [/local](/tv_series/[现在不是出轨的问题].The.Affair(2026).S01E04.mp4) to [/wo](/电视剧/[现在不是出轨的问题].The.Affair(2026))",
			mount: "/local", actual: "/tv_series/[现在不是出轨的问题].The.Affair(2026).S01E04.mp4",
			dmount: "/wo", dactual: "/电视剧/[现在不是出轨的问题].The.Affair(2026)", ok: true,
		},
		{name: "move [/src](/src/a.mkv) to [/dst](/dst/a.mkv)", ok: false},
		{name: "copy /src/a.mkv to /dst/a.mkv", ok: false},
		{name: "", ok: false},
	}
	for _, c := range cases {
		got, ok := parseCopyTaskName(c.name)
		if ok != c.ok {
			t.Errorf("parseCopyTaskName(%q) ok=%v, want %v", c.name, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if got.SrcMount != c.mount || got.SrcActual != c.actual || got.DstMount != c.dmount || got.DstActual != c.dactual {
			t.Errorf("parseCopyTaskName(%q) = %+v", c.name, got)
		}
	}
}

// TestMatchCopyTaskExactPaths 精确匹配源完整路径 + 目标文件/目标目录；绝不按 basename 子串误匹配。
func TestMatchCopyTaskExactPaths(t *testing.T) {
	const (
		srcFull = "/local/tv_series/A.S01E04.mkv"
		dstFull = "/wo/电视剧/A.S01E04.mkv"
	)
	cases := []struct {
		name  string
		task  string
		state string
		want  bool
	}{
		{
			name:  "目标侧目录形态命中",
			task:  "copy [/local](/tv_series/A.S01E04.mkv) to [/wo](/电视剧)",
			state: "1", want: true,
		},
		{
			name:  "目标侧完整文件形态命中",
			task:  "copy [/local](/tv_series/A.S01E04.mkv) to [/wo](/电视剧/A.S01E04.mkv)",
			state: "1", want: true,
		},
		{
			name:  "同 basename 不同源目录不命中",
			task:  "copy [/local](/tv_series/other/A.S01E04.mkv) to [/wo](/电视剧)",
			state: "1", want: false,
		},
		{
			name:  "同 basename 不同目标目录不命中",
			task:  "copy [/local](/tv_series/A.S01E04.mkv) to [/wo](/电视剧/other)",
			state: "1", want: false,
		},
		{
			name:  "文件名子串不命中",
			task:  "copy [/local](/tv_series/A.S01E04.mkv.bak) to [/wo](/电视剧)",
			state: "1", want: false,
		},
		{
			name:  "源路径前缀相似不命中",
			task:  "copy [/local](/tv_series2/A.S01E04.mkv) to [/wo](/电视剧)",
			state: "1", want: false,
		},
		{
			name:  "终态任务不被视为在途",
			task:  "copy [/local](/tv_series/A.S01E04.mkv) to [/wo](/电视剧)",
			state: "2", want: false,
		},
		{
			name:  "本地实测 state=3（取消中）不被视为在途",
			task:  "copy [/local](/tv_series/A.S01E04.mkv) to [/wo](/电视剧)",
			state: "3", want: false,
		},
	}
	for _, c := range cases {
		got := matchCopyTask([]alist.TaskInfoData{{ID: "t1", Name: c.task, State: c.state}}, srcFull, dstFull, true)
		if (got != nil) != c.want {
			t.Errorf("%s: match=%v want %v", c.name, got != nil, c.want)
		}
	}
	// 仓库历史样本：目标侧是完整目标文件路径
	if !copyTaskMatches(alist.TaskInfoData{Name: "copy [/src](/src/a.mkv) to [/dst](/dst/a.mkv)"}, "/src/a.mkv", "/dst/a.mkv") {
		t.Error("完整文件目标形态应命中")
	}
}

// TestIfNewerSizeMismatchNeedsSync 目标大小与源不同（半截残留且 mtime 更新）必须视为需同步。
func TestIfNewerSizeMismatchNeedsSync(t *testing.T) {
	src := &alist.AlistPath{Modified: "2026-09-08T23:19:04+08:00", Size: 101}
	existing := &alist.AlistPath{Modified: "2026-09-08T23:28:50+08:00", Size: 100}
	if !ShouldOverwrite(OverwriteIfNewer, src, existing) {
		t.Fatal("大小不一致的半截目标应重新同步")
	}
	sameSizeOlder := &alist.AlistPath{Modified: "2026-09-08T23:28:50+08:00", Size: 101}
	if ShouldOverwrite(OverwriteIfNewer, src, sameSizeOlder) {
		t.Fatal("大小一致且源较旧应跳过")
	}
}
