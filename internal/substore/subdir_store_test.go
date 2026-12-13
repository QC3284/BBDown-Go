package substore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/util"
)

// ---- 持久化目录映射（上游 v1.7.9 ResolveDirectoriesAsync / 25 文档 2d+2g）----
//
// 判据全部落在公开行为上：首次分配写盘、未变化不重写、移除订阅保留槽位、
// 大小写不敏感去重、损坏映射隔离后硬失败（不退回每轮重算）。

// writeDirectoryMap 直接写映射文件（模拟手改/历史版本/损坏内容）。
func writeDirectoryMap(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(directoriesFile(), []byte(content), 0o644); err != nil {
		t.Fatalf("写映射文件: %v", err)
	}
}

// readDirectoryMapBytes 读回映射文件原始字节。
func readDirectoryMapBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(directoriesFile())
	if err != nil {
		t.Fatalf("读映射文件: %v", err)
	}
	return data
}

// corruptCopies 返回映射文件的隔离副本（<name>.corrupt-*）文件名。
func corruptCopies(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(StoreRoot)
	if err != nil {
		t.Fatalf("读 StoreRoot: %v", err)
	}
	prefix := filepath.Base(directoriesFile()) + ".corrupt-"
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// TestPlanSubDirsPersistsAndKeepsUnchangedMap 钉住「首次分配写盘、内容稳定」：
// 同输入再跑一次必须逐字相同且不重写——映射里可能有用户手写的空白/顺序，
// 每轮重写会把它格式化掉，也让「未变化」变成多余的落盘。
func TestPlanSubDirsPersistsAndKeepsUnchangedMap(t *testing.T) {
	withTempStoreRoot(t)
	subs := []Subscription{
		{Target: "mid:1", Name: "同名"},
		{Target: "mid:2", Name: "同名"},
		{Target: "mid:3", Name: "独立"},
	}

	plan := mustPlanSubDirs(t, subs)
	want := map[string]string{"mid:1": "同名", "mid:2": "同名-2", "mid:3": "独立"}
	for target, name := range want {
		if plan[target] != name {
			t.Errorf("PlanSubDirs[%s] = %q, want %q（完整：%v）", target, plan[target], name, plan)
		}
	}

	// 文件内容 = 规划结果的 JSON（map 序列化键有序，逐字可断言）。
	var persisted map[string]string
	data := readDirectoryMapBytes(t)
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("映射文件不是合法 JSON: %v（内容 %q）", err, data)
	}
	if len(persisted) != len(want) {
		t.Errorf("持久化条目数 = %d, want %d（%v）", len(persisted), len(want), persisted)
	}
	for target, name := range want {
		if persisted[target] != name {
			t.Errorf("持久化[%s] = %q, want %q", target, persisted[target], name)
		}
	}

	// 手工在末尾加空白（仍是合法 JSON）：未变化时不重写 → 空白必须原样保留。
	tampered := append(append([]byte(nil), data...), []byte("  \n")...)
	if err := os.WriteFile(directoriesFile(), tampered, 0o644); err != nil {
		t.Fatalf("写回带空白映射: %v", err)
	}
	again := mustPlanSubDirs(t, subs)
	if again["mid:2"] != "同名-2" {
		t.Errorf("二次规划 mid:2 = %q, want 同名-2", again["mid:2"])
	}
	if got := readDirectoryMapBytes(t); string(got) != string(tampered) {
		t.Errorf("未变化的映射被重写了：\n got  %q\n want %q", got, tampered)
	}

	// 新增订阅 → 必须写回（且内容回到规范格式，不再保留手写空白）。
	changed := mustPlanSubDirs(t, append(subs, Subscription{Target: "mid:4", Name: "新增"}))
	if changed["mid:4"] != "新增" {
		t.Errorf("新增订阅的目录 = %q, want 新增", changed["mid:4"])
	}
	var rewritten map[string]string
	data = readDirectoryMapBytes(t)
	if err := json.Unmarshal(data, &rewritten); err != nil {
		t.Fatalf("重写后的映射不是合法 JSON: %v", err)
	}
	if len(rewritten) != 4 || rewritten["mid:4"] != "新增" {
		t.Errorf("新增订阅后映射应当落盘 4 条，实际 %v", rewritten)
	}
	if strings.HasSuffix(string(data), "  \n") {
		t.Errorf("新增条目后应当按规范格式重写，实际仍保留手写空白：%q", data)
	}
}

// TestPlanSubDirsKeepsSlotsOfRemovedSubscriptions 钉住「移除订阅保留其目录」：
// 槽位若随订阅消失而回收，删掉一条同名订阅会让后面所有订阅整体前移
// （B 的产物留在 B 旧目录里、新内容却写进 A 的目录）。
func TestPlanSubDirsKeepsSlotsOfRemovedSubscriptions(t *testing.T) {
	withTempStoreRoot(t)
	first := mustPlanSubDirs(t, []Subscription{
		{Target: "mid:1", Name: "同名"},
		{Target: "mid:2", Name: "同名"},
	})
	if first["mid:2"] != "同名-2" {
		t.Fatalf("第二条同名订阅的目录 = %q, want 同名-2", first["mid:2"])
	}

	// 真正走一次 Remove（它只改订阅清单）：映射文件必须原样保留。
	if err := Remove("mid:2"); err != nil {
		t.Fatalf("Remove(mid:2): %v", err)
	}
	if _, statErr := os.Stat(directoriesFile()); statErr != nil {
		t.Fatalf("删除订阅不应删掉映射文件: %v", statErr)
	}

	// mid:2 被移除；新订阅 mid:3 与 mid:1 重名 → 必须拿到 同名-3，而不是复用 同名-2。
	after := mustPlanSubDirs(t, []Subscription{
		{Target: "mid:1", Name: "同名"},
		{Target: "mid:3", Name: "同名"},
	})
	if after["mid:1"] != "同名" {
		t.Errorf("已分配订阅的目录被改动了：%q", after["mid:1"])
	}
	if after["mid:3"] != "同名-3" {
		t.Errorf("被移除订阅的槽位应保留：mid:3 = %q, want 同名-3", after["mid:3"])
	}
	if after["mid:2"] != "同名-2" {
		t.Errorf("已移除订阅的映射条目应保留（历史产物仍在该目录）：%v", after)
	}

	// 大小写不敏感去重：Up 与 up 是同一个槽位，第二条拿 up-2。
	withTempStoreRoot(t)
	caseInsensitive := mustPlanSubDirs(t, []Subscription{
		{Target: "mid:8", Name: "Up"},
		{Target: "mid:9", Name: "up"},
	})
	if caseInsensitive["mid:8"] != "Up" || caseInsensitive["mid:9"] != "up-2" {
		t.Errorf("大小写不敏感去重失败：%v", caseInsensitive)
	}
}

// TestPlanSubDirsIsolatesCorruptMap 钉住损坏映射的处置：隔离副本 + 硬失败。
// 不能当成空表重算——那会把所有订阅的目录名重置成「第一次分配」，产物散落。
func TestPlanSubDirsIsolatesCorruptMap(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{"非法 JSON", "{not json", "解析失败"},
		{"根节点是数组", `[]`, "根节点不是对象"},
		{"根节点是 null", "null", "根节点不是对象"},
		{"值不是字符串", `{"mid:1": 1}`, "值不是字符串"},
		{"目录名含路径分隔符", `{"mid:1": "a/b"}`, "无效"},
		{"目录名是点目录", `{"mid:1": "."}`, "无效"},
		{"目录名带尾随空格", `{"mid:1": "x "}`, "无效"},
		{"目录名含 Windows 非法字符", `{"mid:1": "mid:1"}`, "无效"},
		{"目录名是 Windows 保留设备名", `{"mid:1": "CON"}`, "无效"},
		{"目录名以点结尾", `{"mid:1": "x."}`, "无效"},
		{"目录名大小写重复", `{"mid:1": "Up", "mid:2": "up"}`, "仅大小写不同"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withTempStoreRoot(t)
			writeDirectoryMap(t, c.content)

			_, err := PlanSubDirs([]Subscription{{Target: "mid:1", Name: "x"}})
			if err == nil {
				t.Fatalf("损坏映射必须硬失败，实际返回 nil")
			}
			var corrupt *CorruptError
			if !errors.As(err, &corrupt) {
				t.Fatalf("错误类型应为 *CorruptError，实际 %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), "已隔离") || !strings.Contains(err.Error(), "请检查后恢复") {
				t.Errorf("错误文案应说明已隔离并要求恢复，实际 %q", err.Error())
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("错误文案应包含 %q，实际 %q", c.wantErr, err.Error())
			}
			if _, statErr := os.Stat(directoriesFile()); !os.IsNotExist(statErr) {
				t.Errorf("损坏映射应当被移走，实际仍存在（stat err=%v）", statErr)
			}
			if copies := corruptCopies(t); len(copies) != 1 {
				t.Errorf("应当恰好留下 1 个隔离副本，实际 %v", copies)
			}
		})
	}
}

// TestPlanSubDirsFailsWhenMapMissingButIsolatedCopyExists 钉住「缺文件 + 隔离副本」
// 必须硬失败，与订阅清单/历史同一口径：否则下次运行会重新分配目录名，
// 把所有历史产物变成孤儿。
func TestPlanSubDirsFailsWhenMapMissingButIsolatedCopyExists(t *testing.T) {
	withTempStoreRoot(t)
	isolated := directoriesFile() + ".corrupt-20260101120000.000-1"
	if err := os.WriteFile(isolated, []byte(`{}`), 0o644); err != nil {
		t.Fatalf("写隔离副本: %v", err)
	}

	_, err := PlanSubDirs([]Subscription{{Target: "mid:1", Name: "x"}})
	if err == nil {
		t.Fatalf("缺文件但存在隔离副本时必须硬失败")
	}
	var corrupt *CorruptError
	if !errors.As(err, &corrupt) {
		t.Fatalf("错误类型应为 *CorruptError，实际 %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "隔离副本") || !strings.Contains(err.Error(), "缺失") {
		t.Errorf("错误文案应说明缺文件但发现隔离副本，实际 %q", err.Error())
	}
	if _, statErr := os.Stat(directoriesFile()); !os.IsNotExist(statErr) {
		t.Errorf("硬失败时不应新建映射文件（stat err=%v）", statErr)
	}
}

// TestPlanSubDirsDerivesWindowsSafeNames 钉住 Windows 非法名不会进入持久化映射
// （qa task-48 F2-1）：默认名 = target 时旧实现写成「mid:1」，Windows 上根本建不出目录；
// 改名后写盘的值必须是 util.GetValidFileName 的不动点。
func TestPlanSubDirsDerivesWindowsSafeNames(t *testing.T) {
	withTempStoreRoot(t)
	subs := []Subscription{
		{Target: "mid:1"},                // 默认名 = target（旧实现落盘 mid:1）
		{Target: "mid:2", Name: "UP:主号"}, // 显示名里的冒号
		{Target: "mid:3", Name: "CON"},   // Windows 保留设备名
		{Target: "mid:4", Name: "trailing."},
	}
	plan := mustPlanSubDirs(t, subs)
	want := map[string]string{
		"mid:1": "mid_1",
		"mid:2": "UP_主号",
		"mid:3": "_CON",
		"mid:4": "trailing",
	}
	for target, name := range want {
		if plan[target] != name {
			t.Errorf("PlanSubDirs[%s] = %q, want %q（完整：%v）", target, plan[target], name, plan)
		}
	}

	var persisted map[string]string
	data := readDirectoryMapBytes(t)
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("映射文件不是合法 JSON: %v（内容 %q）", err, data)
	}
	for target, name := range want {
		if persisted[target] != name {
			t.Errorf("持久化[%s] = %q, want %q（Windows 建不出这个名字）", target, persisted[target], name)
		}
		if again := util.GetValidFileName(name, "_", true); again != name {
			t.Errorf("持久化目录名必须是 GetValidFileName 的不动点：%q 再净化变为 %q", name, again)
		}
		if strings.ContainsAny(name, `<>:"/\\|?*`) {
			t.Errorf("持久化目录名不能含 Windows 非法字符：%q", name)
		}
	}
	// 反向钉住：映射文件里不能出现旧形态的 target 原名（含冒号）。
	if strings.Contains(string(data), `"mid:1": "mid:1"`) {
		t.Errorf("映射文件仍写入 Windows 非法目录名：%q", data)
	}
}

// TestDirectoryMapCorruptErrorMessageWhenIsolationFails 钉住隔离失败时的文案
// （qa task-48 F3）：不能在「已隔离为 」后面拼空路径——既不是事实，
// 也让用户不知道去动哪个文件；隔离成功时路径必须原样出现。
func TestDirectoryMapCorruptErrorMessageWhenIsolationFails(t *testing.T) {
	withTempStoreRoot(t)

	err := directoryMapCorruptError("手改坏了", "")
	if err == nil {
		t.Fatal("损坏映射必须返回错误")
	}
	var corrupt *CorruptError
	if !errors.As(err, &corrupt) {
		t.Fatalf("错误类型应为 *CorruptError，实际 %T: %v", err, err)
	}
	msg := err.Error()
	if strings.Contains(msg, "已隔离为 ") {
		t.Errorf("隔离失败时不能声称已隔离（空路径）：%q", msg)
	}
	if !strings.Contains(msg, "隔离失败") {
		t.Errorf("隔离失败时文案必须说明隔离失败：%q", msg)
	}
	if !strings.Contains(msg, directoriesFile()) {
		t.Errorf("隔离失败时应告诉用户具体文件 %q，实际 %q", directoriesFile(), msg)
	}

	isolated := directoriesFile() + ".corrupt-20260101120000.000-1"
	if okMsg := directoryMapCorruptError("手改坏了", isolated).Error(); !strings.Contains(okMsg, "已隔离为 "+isolated) {
		t.Errorf("隔离成功时文案应包含已隔离路径，实际 %q", okMsg)
	}
}
