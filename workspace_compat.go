package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
)

// 兼容处理：0.4.0-alpha 起 @deepseek-ai/dsh-workspace 把 workspace.json 的
// unit.version 升到 3，而 <=0.3.0-rc.5 的 dsh-workspace 只接受 version 2
// （dsh-storage-json 对不接受的历史版本直接抛 version-mismatch）。因此从
// 0.4.0-alpha 回退到 rc.5 时，必须在启动 DSH 前把存储降级成 v3 之前的结构。
//
// 降级规则（全有或全无，任何一项不满足就放弃并保留原文件只记告警）：
//   - unit.name=workspace 且 unit.version=3
//   - tables.global 原样保留
//   - 每条 workpace 的 defaultEnvironmentId 必须能在 tables.environments 找到，
//     且该环境有 kind=dir 的资源并带 path
//   - v2 的 tables 只保留 workspaces（path/title/sessionIds/createdAt/updatedAt）
//   - 原文件先备份为 workspace.json.v3.bak，再原子替换

type workspaceStorageV3 struct {
	Unit struct {
		Name    string `json:"name"`
		Version int    `json:"version"`
	} `json:"unit"`
	Global json.RawMessage            `json:"global"`
	Tables map[string]json.RawMessage `json:"tables"`
}

type workspaceV3Record struct {
	Title                string   `json:"title"`
	DefaultEnvironmentID string   `json:"defaultEnvironmentId"`
	SessionIDs           []string `json:"sessionIds"`
	CreatedAt            string   `json:"createdAt"`
	UpdatedAt            string   `json:"updatedAt"`
}

type workspaceEnvironmentRecord struct {
	Resources []struct {
		Kind string `json:"kind"`
		Path string `json:"path"`
	} `json:"resources"`
}

type workspaceStorageV2 struct {
	Unit struct {
		Name    string `json:"name"`
		Version int    `json:"version"`
	} `json:"unit"`
	Global json.RawMessage `json:"global"`
	Tables struct {
		Workspaces map[string]workspaceFileRecord `json:"workspaces"`
	} `json:"tables"`
}

// runtimeSupportsWorkspaceV3 判断当前运行时里的 dsh-workspace 是否支持 v3 存储。
// 0.4.0 起支持；读不到时按不支持处理（降级成 v2 对两个版本都安全）。
func runtimeSupportsWorkspaceV3() bool {
	raw, err := os.ReadFile(filepath.Join(runtimeDir, "node_modules", "@deepseek-ai", "dsh-workspace", "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return false
	}
	v, ok := parseSemver(pkg.Version)
	if !ok {
		return false
	}
	return v.Major > 0 || v.Minor >= 4
}

func downgradeWorkspaceStorageIfNeeded() {
	if runtimeSupportsWorkspaceV3() {
		return
	}
	storagePath := filepath.Join(globalDshHome, "storages", "workspace.json")
	raw, err := os.ReadFile(storagePath)
	if err != nil {
		return
	}
	var src workspaceStorageV3
	if err := json.Unmarshal(raw, &src); err != nil {
		LogWarning("[工作区] 解析 workspace.json 失败，跳过 v3→v2 降级: %s", err)
		return
	}
	if src.Unit.Name != "workspace" || src.Unit.Version != 3 {
		return
	}

	var workspaces map[string]workspaceV3Record
	if err := json.Unmarshal(src.Tables["workspaces"], &workspaces); err != nil {
		LogWarning("[工作区] 解析 v3 工作区记录失败，跳过 v3→v2 降级: %s", err)
		return
	}
	var environments map[string]workspaceEnvironmentRecord
	if err := json.Unmarshal(src.Tables["environments"], &environments); err != nil {
		LogWarning("[工作区] 解析 v3 环境记录失败，跳过 v3→v2 降级: %s", err)
		return
	}

	dst := workspaceStorageV2{Global: src.Global}
	dst.Unit.Name = "workspace"
	dst.Unit.Version = 2
	dst.Tables.Workspaces = make(map[string]workspaceFileRecord, len(workspaces))
	for id, rec := range workspaces {
		env, ok := environments[rec.DefaultEnvironmentID]
		if !ok {
			LogWarning("[工作区] v3 工作区 %s 的默认环境 %s 不存在，跳过 v3→v2 降级", id, rec.DefaultEnvironmentID)
			return
		}
		dirPath := ""
		for _, res := range env.Resources {
			if res.Kind == "dir" && res.Path != "" {
				dirPath = res.Path
				break
			}
		}
		if dirPath == "" {
			LogWarning("[工作区] v3 工作区 %s 的默认环境没有目录资源，跳过 v3→v2 降级", id)
			return
		}
		dst.Tables.Workspaces[id] = workspaceFileRecord{
			Path:       dirPath,
			Title:      rec.Title,
			SessionIDs: rec.SessionIDs,
			CreatedAt:  rec.CreatedAt,
			UpdatedAt:  rec.UpdatedAt,
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(dst); err != nil {
		LogWarning("[工作区] 生成 v2 存储失败，跳过降级: %s", err)
		return
	}

	mode := os.FileMode(0644)
	if st, err := os.Stat(storagePath); err == nil {
		mode = st.Mode().Perm()
	}

	if err := os.WriteFile(storagePath+".v3.bak", raw, mode); err != nil {
		LogWarning("[工作区] 备份 v3 存储失败，跳过降级: %s", err)
		return
	}
	tmpPath := storagePath + ".v2.tmp"
	if err := os.WriteFile(tmpPath, buf.Bytes(), mode); err != nil {
		LogWarning("[工作区] 写入 v2 存储失败，跳过降级: %s", err)
		return
	}
	if err := os.Rename(tmpPath, storagePath); err != nil {
		_ = os.Remove(tmpPath)
		LogWarning("[工作区] 替换 workspace.json 失败，跳过降级: %s", err)
		return
	}
	LogInfo("[工作区] 当前运行时 dsh-workspace 不支持 v3 存储，已将 workspace.json 降级为 v2（原文件备份为 workspace.json.v3.bak）")
}
