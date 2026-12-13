package substore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/QC3284/BBDown-Go/internal/util"
)

// ---- --per-sub-dir 的目录规划（t47 ①，吸收上游 1.6.21 + v1.7.9 的持久化映射）----
//
// 默认关闭：不传 --per-sub-dir 时所有订阅共用 work-dir，产物平铺（与 2.15.2 逐字一致）。
// 打开后每条订阅下到 <work-dir>/<订阅名>/，订阅名取 --name 显示名、缺省 target、经净化；
// 净化后重名的按订阅顺序追加 -2/-3——否则两条订阅会互相覆盖产物（比不分子目录更糟）。
//
// 目录名一旦分配就写进 BBDownSubscriptions.directories.json（target → 目录名，上游
// v1.7.9 的 ResolveDirectoriesAsync / 25 文档 2d/2g）：已分配的槽位即便订阅被移除也保留，
// 否则删掉一条同名订阅会让后面所有订阅的编号整体前移，历史产物散落在旧目录里再也认不回来。

// directoriesFile 是持久化的 target → 目录名映射。与订阅清单分开存：清单可以被
// 手改/重建，目录分配必须稳定；文件缺失但存在隔离副本时同样硬失败（与清单/历史一致）。
func directoriesFile() string {
	return filepath.Join(StoreRoot, "BBDownSubscriptions.directories.json")
}

// SubDirName 是单条订阅的目录名（未去重）：--name 显示名优先，缺省 target。
//
// 派生用 util.GetValidFileName（与上游 PathUtil.GetValidFileName 同一口径）：除了路径分隔符
// 与控制字符，还要挡掉 Windows 非法字符（: * ? " < > |）、保留设备名（CON/PRN/NUL/COM1…）
// 与尾随点/空格。此前用 util.SanitizePathSegment 是错的——它有快路径直接放行这些名字，
// 默认的 target-only 名「mid:1」会被持久化，Windows 上 <work-dir>\mid:1 根本建不出来
// （qa task-48 F2-1：--per-sub-dir 的默认形态即坏）。
func SubDirName(sub Subscription) string {
	name := strings.TrimSpace(sub.Name)
	if name == "" {
		name = strings.TrimSpace(sub.Target)
	}
	dir := util.GetValidFileName(name, "_", true)
	if dir == "" {
		dir = "sub"
	}
	return dir
}

// directoryMapCorruptError 组装损坏映射的用户可见错误。隔离失败（isolated == ""）时
// 绝不能拼出「已隔离为 」（空路径）——那既不是事实也让用户无从着手；改为明确要求手检。
func directoryMapCorruptError(reason, isolated string) error {
	if isolated == "" {
		return &CorruptError{fmt.Sprintf(
			"订阅目录映射损坏（%s），且隔离失败；请手动检查并移走 %s 后重试", reason, directoriesFile())}
	}
	return &CorruptError{fmt.Sprintf("订阅目录映射损坏（%s），已隔离为 %s，请检查后恢复", reason, isolated)}
}

// directoryMapCorrupt 把损坏的映射隔离掉并返回 CorruptError（中止整批而不是
// 当成空表重算——重算会让所有订阅都拿到「第一次分配」的目录名，产物散落）。
// 原因写进返回值：手改文件的人需要知道是哪条不对，只报「损坏」排查不了。
func directoryMapCorrupt(reason string) error {
	corrupt := isolateCorruptFile(directoriesFile())
	if corrupt == "" {
		util.LogError("订阅目录映射损坏（%s），且隔离失败，中止操作以避免目录错配", reason)
	} else {
		util.LogError("订阅目录映射损坏（%s），已隔离为 %s，中止操作以避免目录错配", reason, corrupt)
	}
	return directoryMapCorruptError(reason, corrupt)
}

// loadDirectoryMap 读取并校验持久化映射。
//
// 校验口径对齐上游 ResolveDirectoriesAsync：根节点必须是对象、值必须是字符串、
// 目录名必须是可直接落盘的合法单层名字、大小写不敏感去重。这里用 GetValidFileName
// 的幂等性表达「合法」——映射里的名字都是它生成的；手改成 Windows 非法名（mid:1、CON、x.）
// 时对不上就按损坏隔离并硬失败，绝不静默重分配。
func loadDirectoryMap() (map[string]string, error) {
	data, err := os.ReadFile(directoriesFile())
	if err != nil {
		if os.IsNotExist(err) {
			if isolated := isolatedCopyOf(directoriesFile()); isolated != "" {
				return nil, &CorruptError{fmt.Sprintf(
					"订阅目录映射 %s 缺失，但发现隔离副本 %s（上次读取失败时已隔离）。请恢复映射文件，或确认放弃数据后把隔离副本移出目录再重试",
					directoriesFile(), isolated)}
			}
			return make(map[string]string), nil
		}
		return nil, &CorruptError{fmt.Sprintf("读取订阅目录映射失败: %v", err)}
	}

	var root interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, directoryMapCorrupt(fmt.Sprintf("解析失败: %v", err))
	}
	// 先按通用 JSON 形状取值：JSON null 与数组都会让 map 目标静默变成 nil/报错，
	// 分不清「值不是字符串」还是「根节点不是对象」，而这两种提示对用户意义不同。
	obj, ok := root.(map[string]interface{})
	if !ok {
		return nil, directoryMapCorrupt("根节点不是对象")
	}
	raw := make(map[string]string, len(obj))
	for target, value := range obj {
		name, ok := value.(string)
		if !ok {
			return nil, directoryMapCorrupt(fmt.Sprintf("target %s 的值不是字符串", target))
		}
		raw[target] = name
	}

	seen := make(map[string]string, len(raw)) // 小写目录名 → 占用它的 target
	for target, name := range raw {
		if strings.TrimSpace(target) == "" {
			return nil, directoryMapCorrupt("存在空的订阅目标")
		}
		if name == "" || strings.TrimSpace(name) != name || name != util.GetValidFileName(name, "_", true) {
			return nil, directoryMapCorrupt(fmt.Sprintf("目录名 %q 无效", name))
		}
		key := strings.ToLower(name)
		if prev, ok := seen[key]; ok {
			return nil, directoryMapCorrupt(fmt.Sprintf(
				"目录名 %q（target %s）与 %q（target %s）仅大小写不同",
				name, target, raw[prev], prev))
		}
		seen[key] = target
	}
	return raw, nil
}

// resolveSubDirName 给一条还没有目录的订阅分配名字：净化后的基名，被占用时按
// -2/-3 递增（上游 ResolveSubDirName 的同一循环；used 以小写为键，大小写不敏感）。
func resolveSubDirName(sub Subscription, used map[string]struct{}) string {
	base := SubDirName(sub)
	name := base
	for suffix := 2; ; suffix++ {
		key := strings.ToLower(name)
		if _, taken := used[key]; !taken {
			used[key] = struct{}{}
			return name
		}
		name = fmt.Sprintf("%s-%d", base, suffix)
	}
}

// PlanSubDirs 给出 target → 目录名的完整映射（含已移除订阅保留的历史槽位）。
//
// 已存在的 target 直接沿用持久化结果（重命名显示名/手改清单都不会换目录）；
// 新 target 按订阅顺序分配空闲槽位；只有真的新增了条目才原子写回——
// 每轮无条件重写会把用户手改的文件格式化，也会让「未变化」变成一次多余的落盘。
//
// 同一 target 只规划一次（调用方在进入调度前已按 target 去重，这里再兜一层）。
func PlanSubDirs(subs []Subscription) (map[string]string, error) {
	ioLock.Lock()
	defer ioLock.Unlock()

	mapping, err := loadDirectoryMap()
	if err != nil {
		return nil, err
	}
	used := make(map[string]struct{}, len(mapping))
	for _, name := range mapping {
		used[strings.ToLower(name)] = struct{}{}
	}

	changed := false
	for _, sub := range subs {
		if _, ok := mapping[sub.Target]; ok {
			continue
		}
		mapping[sub.Target] = resolveSubDirName(sub, used)
		changed = true
	}
	if changed {
		if err := atomicWrite(directoriesFile(), mapping); err != nil {
			return nil, fmt.Errorf("写入订阅目录映射失败: %w", err)
		}
	}
	return mapping, nil
}
