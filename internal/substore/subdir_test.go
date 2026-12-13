package substore

import (
	"strings"
	"testing"
	"unicode"

	"github.com/QC3284/BBDown-Go/internal/util"
)

// withTempStoreRoot 把映射/清单指到临时目录：PlanSubDirs 会落盘，不能碰包目录。
func withTempStoreRoot(t *testing.T) {
	t.Helper()
	prev := StoreRoot
	StoreRoot = t.TempDir()
	t.Cleanup(func() { StoreRoot = prev })
}

// mustPlanSubDirs 调 PlanSubDirs 并把错误转成当场失败。
func mustPlanSubDirs(t *testing.T, subs []Subscription) map[string]string {
	t.Helper()
	plan, err := PlanSubDirs(subs)
	if err != nil {
		t.Fatalf("PlanSubDirs: %v", err)
	}
	return plan
}

// ---- t47 ① --per-sub-dir 的目录规划 ----

// TestSubDirNamePrecedenceAndSanitize 钉住目录名的取值顺序与净化：
// --name 显示名优先、缺省 target；分隔符/控制字符/单个点/两个点 一律净化
// （净化结果必须能当单层目录名用：不含路径分隔符与控制字符、非空、不是点目录）。
//
// 净化统一走 util.GetValidFileName（上游 PathUtil.GetValidFileName 同口径）：
// 默认的 target-only 名「mid:1」派生为「mid_1」，不再把 Windows 非法名写进持久化映射
// （qa task-48 F2-1：旧实现在 Windows 上 <work-dir>\mid:1 建不出目录）。
func TestSubDirNamePrecedenceAndSanitize(t *testing.T) {
	exact := []struct {
		name string
		sub  Subscription
		want string
	}{
		{"显示名优先", Subscription{Target: "mid:123", Name: "某UP"}, "某UP"},
		{"缺省用 target", Subscription{Target: "mid:123"}, "mid_123"},
		{"显示名只有空白算缺省", Subscription{Target: "mid:123", Name: "   "}, "mid_123"},
		{"单点被净化", Subscription{Target: "mid:1", Name: "."}, "_"},
		{"双点被净化", Subscription{Target: "..", Name: ".."}, "_"},
	}
	for _, c := range exact {
		if got := SubDirName(c.sub); got != c.want {
			t.Errorf("%s: SubDirName(%+v) = %q, want %q", c.name, c.sub, got, c.want)
		}
	}

	// 危险输入只看性质：不含分隔符/控制字符、非空、不是点目录（替换成哪个字符是实现细节）。
	dirty := []Subscription{
		{Target: "mid:1", Name: "a/b"},
		{Target: "mid:2", Name: "x\\y"},
		{Target: "mid:3", Name: "a\x01b"},
		{Target: "mid:4", Name: "  ..  "},
	}
	for _, sub := range dirty {
		got := SubDirName(sub)
		if got == "" || got == "." || got == ".." {
			t.Errorf("净化结果不能是空/点目录：输入 %q 得到 %q", sub.Name, got)
		}
		if strings.ContainsAny(got, "/\\") {
			t.Errorf("净化结果不能含路径分隔符：输入 %q 得到 %q", sub.Name, got)
		}
		for _, r := range got {
			if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
				t.Errorf("净化结果不能含控制字符：输入 %q 得到 %q", sub.Name, got)
			}
		}
	}
}

// TestSubDirNameProducesWindowsSafeNames 是 Windows 非法名的全矩阵（qa task-48 F2-1 回归面）：
// 派生结果必须能被 Windows 当目录名创建。判据跨平台可验——只查字符集/保留名/尾随点空格
// 与 GetValidFileName 幂等性，不依赖本机文件系统。
func TestSubDirNameProducesWindowsSafeNames(t *testing.T) {
	exact := []struct {
		name string
		sub  Subscription
		want string
	}{
		{"默认 target 名带冒号", Subscription{Target: "mid:1"}, "mid_1"},
		{"显示名带冒号", Subscription{Target: "mid:2", Name: "UP:主号"}, "UP_主号"},
		{"多类非法字符", Subscription{Target: "mid:3", Name: `a:b*c?d"e<f>g|h`}, "a_b_c_d_e_f_g_h"},
		{"保留设备名", Subscription{Target: "mid:4", Name: "CON"}, "_CON"},
		{"保留设备名小写", Subscription{Target: "mid:5", Name: "con"}, "_con"},
		{"保留名带扩展名", Subscription{Target: "mid:6", Name: "NUL.txt"}, "_NUL.txt"},
		{"COM 端口名", Subscription{Target: "mid:7", Name: "COM1"}, "_COM1"},
		{"LPT 端口名", Subscription{Target: "mid:8", Name: "LPT9"}, "_LPT9"},
		{"尾随点被裁掉", Subscription{Target: "mid:9", Name: "trailing."}, "trailing"},
		{"纯点退化为下划线", Subscription{Target: "mid:10", Name: "..."}, "_"},
	}
	for _, c := range exact {
		if got := SubDirName(c.sub); got != c.want {
			t.Errorf("%s: SubDirName(%+v) = %q, want %q", c.name, c.sub, got, c.want)
		}
	}

	hostile := []Subscription{
		{Target: "mid:1"},
		{Target: "mid:2", Name: "a:b*c?d\"e<f>g|h"},
		{Target: "mid:3", Name: "CON"},
		{Target: "mid:4", Name: "NUL.txt"},
		{Target: "mid:5", Name: "COM1"},
		{Target: "mid:6", Name: "LPT9"},
		{Target: "mid:7", Name: "trailing."},
		{Target: "mid:8", Name: "trailing "},
		{Target: "mid:9", Name: "..."},
		{Target: "mid:10", Name: "a/b\\c"},
		{Target: "mid:11", Name: "a\x01b"},
	}
	for _, sub := range hostile {
		got := SubDirName(sub)
		if got == "" || got == "." || got == ".." {
			t.Errorf("目录名不能为空/点目录：输入 %q 得到 %q", sub.Name, got)
		}
		if strings.ContainsAny(got, `<>:"/\|?*`) {
			t.Errorf("目录名不能含 Windows 非法字符：输入 %q 得到 %q", sub.Name, got)
		}
		if strings.HasSuffix(got, ".") || strings.HasSuffix(got, " ") {
			t.Errorf("目录名不能以点/空格结尾：输入 %q 得到 %q", sub.Name, got)
		}
		if strings.TrimSpace(got) != got {
			t.Errorf("目录名不能带首尾空白：输入 %q 得到 %q", sub.Name, got)
		}
		for _, r := range got {
			if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
				t.Errorf("目录名不能含控制字符：输入 %q 得到 %q", sub.Name, got)
			}
		}
		// 与 loadDirectoryMap 的校验同一判据：合法名必须被 GetValidFileName 原样返回
		// （非法字符、保留名、尾随点空格任何一项残留都会让它变化）。
		if again := util.GetValidFileName(got, "_", true); again != got {
			t.Errorf("目录名必须是 GetValidFileName 的不动点：输入 %q 得到 %q，再净化变为 %q", sub.Name, got, again)
		}
	}
}

// TestPlanSubDirsDedupesSameName 钉住重名序号：第一条不带序号，后面按订阅顺序加 -2/-3；
// 并且会绕开真名就叫 x-2 的目录（否则两条订阅仍然会撞在一起）。
func TestPlanSubDirsDedupesSameName(t *testing.T) {
	subs := []Subscription{
		{Target: "mid:1", Name: "同一个UP"},
		{Target: "mid:2", Name: "同一个UP"},
		{Target: "mid:3", Name: "同一个UP"},
		{Target: "mid:4", Name: "独一份"},
	}
	withTempStoreRoot(t)
	plan := mustPlanSubDirs(t, subs)
	want := map[string]string{
		"mid:1": "同一个UP",
		"mid:2": "同一个UP-2",
		"mid:3": "同一个UP-3",
		"mid:4": "独一份",
	}
	for target, name := range want {
		if got := plan[target]; got != name {
			t.Errorf("PlanSubDirs[%s] = %q, want %q（完整：%v）", target, got, name, plan)
		}
	}
	if len(plan) != len(want) {
		t.Errorf("规划结果条数 = %d, want %d", len(plan), len(want))
	}

	// 换一个空映射：持久化映射会跨调用累积已分配槽位（正是下面新用例要钉的语义）。
	withTempStoreRoot(t)
	collide := mustPlanSubDirs(t, []Subscription{
		{Target: "t1", Name: "x"},
		{Target: "t2", Name: "x"},
		{Target: "t3", Name: "x-2"},
	})
	if collide["t1"] != "x" || collide["t2"] != "x-2" || collide["t3"] != "x-2-2" {
		t.Errorf("与真名 x-2 撞车时应当继续让开，实际 %v", collide)
	}

	withTempStoreRoot(t)
	dup := mustPlanSubDirs(t, []Subscription{{Target: "t", Name: "n"}, {Target: "t", Name: "别的"}})
	if len(dup) != 1 || dup["t"] != "n" {
		t.Errorf("同一 target 应当只规划一次并保留先出现的名字，实际 %v", dup)
	}
	withTempStoreRoot(t)
	if got := mustPlanSubDirs(t, nil); len(got) != 0 {
		t.Errorf("空输入应当返回空表，实际 %v", got)
	}
}
