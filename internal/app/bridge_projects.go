package app

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// bridge_projects.go：把管理面板「MCP 允许目录」同步到本机 Gemini Bridge 的
// projects.json（%LOCALAPPDATA%\GeminiBridge\projects.json）。
//
// Gemini Bridge 启动时把 projects.json 读进内存，MCP 工具只接受已登记项目的根目录；
// 面板保存后会更新该文件（保留已有项目的 instructions/tasks），但**运行中的隧道
// 进程需要重启后才会加载新列表**。
//
// 面板字段格式：每行一个 `name=完整路径`（也可只写路径，name 取目录名）；以 #
// 开头的行是注释；留空 = 不改动现有登记。字段一旦非空，就按列表整体替换 projects
//（列表里没有的项目会被移除），default 若不在列表里则改成第一项。

func bridgeProjectsPath() string {
	var candidates []string
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		candidates = append(candidates, filepath.Join(base, "GeminiBridge", "projects.json"))
	}
	if base := os.Getenv("APPDATA"); base != "" {
		candidates = append(candidates, filepath.Join(base, "GeminiBridge", "projects.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".local", "share", "gemini-bridge", "projects.json"),
			filepath.Join(home, "Library", "Application Support", "GeminiBridge", "projects.json"),
		)
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if len(candidates) > 0 {
		// 目录可能存在但文件还没生成：返回首选路径，后续创建
		if _, err := os.Stat(filepath.Dir(candidates[0])); err == nil {
			return candidates[0]
		}
	}
	return ""
}

// parseBridgeAllowedDirs 解析面板里的多行配置。返回保持输入顺序的 (name, path) 与错误；
// 单独写 `*=*` 表示不限制（自动登记所有本地磁盘根目录）。
func parseBridgeAllowedDirs(text string) ([]string, []string, bool, error) {
	var names, paths []string
	unrestricted := false
	seen := map[string]bool{}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for idx, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, path := "", line
		if i := strings.Index(line, "="); i > 0 {
			name = strings.TrimSpace(line[:i])
			path = strings.TrimSpace(line[i+1:])
		}
		if name == "*" && path == "*" {
			unrestricted = true
			continue
		}
		if path == "" {
			return nil, nil, false, fmt.Errorf("第 %d 行缺少目录路径", idx+1)
		}
		path = strings.Trim(path, `"`)
		// 支持 %USERPROFILE% 这类 Windows 环境变量（os.ExpandEnv 的 $VAR 风格也一并支持）
		if strings.Contains(path, "%") {
			parts := strings.Split(path, "%")
			if len(parts) >= 3 && parts[1] != "" {
				if v, ok := os.LookupEnv(parts[1]); ok {
					path = v + strings.Join(parts[2:], "%")
				}
			}
		}
		if !filepath.IsAbs(path) {
			return nil, nil, false, fmt.Errorf("第 %d 行路径必须是完整绝对路径: %s", idx+1, path)
		}
		path = filepath.Clean(path)
		st, err := os.Stat(path)
		if err != nil || !st.IsDir() {
			return nil, nil, false, fmt.Errorf("第 %d 行目录不存在或不是目录: %s", idx+1, path)
		}
		if name == "" {
			name = filepath.Base(path)
			if name == "" || name == "." || name == `\` {
				return nil, nil, false, fmt.Errorf("第 %d 行无法从路径推导项目名，请写成 名称=路径", idx+1)
			}
		}
		if strings.ContainsAny(name, `/\:*?"<>|`) {
			return nil, nil, false, fmt.Errorf("第 %d 行项目名含非法字符: %s", idx+1, name)
		}
		if seen[name] {
			return nil, nil, false, fmt.Errorf("项目名重复: %s", name)
		}
		seen[name] = true
		names, paths = append(names, name), append(paths, path)
	}
	return names, paths, unrestricted, nil
}

// wildcardDriveProjects 把 `*=*`（不限制目录）展开成各本地磁盘根目录的登记项：
// 每个磁盘一个项目（disk-c、disk-d、disk-f…），根为 X:\，由 Gemini Bridge 的路径归属
// 规则按文件所在盘选中对应项目；这样不会出现「两个项目根互相包含」导致归属冲突。
// 注意 Gemini Bridge 自身仍会拒绝 AppData、Program Files、SystemRoot、.ssh 等敏感目录。
func wildcardDriveProjects() ([]string, []string) {
	if runtime.GOOS != "windows" {
		return []string{"root"}, []string{"/"}
	}
	var names, paths []string
	for c := byte('C'); c <= 'Z'; c++ {
		root := string(c) + ":\\"
		if st, err := os.Stat(root); err == nil && st.IsDir() {
			names = append(names, "disk-"+strings.ToLower(string(c)))
			paths = append(paths, root)
		}
	}
	if len(names) == 0 {
		names, paths = []string{"root"}, []string{`C:\`}
	}
	return names, paths
}

// syncBridgeAllowedDirs 把面板文本写入 Gemini Bridge 的 projects.json。
// 空文本直接返回 nil（不改动）。写入采用临时文件 + rename 原子替换。
func syncBridgeAllowedDirs(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	names, paths, unrestricted, err := parseBridgeAllowedDirs(text)
	if err != nil {
		return err
	}
	if unrestricted {
		names, paths = wildcardDriveProjects()
	}
	if len(names) == 0 {
		return fmt.Errorf("允许目录列表为空；留空表示不修改，若要清空请保留至少一个项目")
	}
	p := bridgeProjectsPath()
	if p == "" {
		return fmt.Errorf("找不到 Gemini Bridge 的 projects.json（请确认已安装 Gemini Bridge）")
	}
	doc := map[string]interface{}{}
	if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("读取 %s 失败: %w", p, err)
		}
	}
	oldProjects, _ := doc["projects"].(map[string]interface{})
	if oldProjects == nil {
		oldProjects = map[string]interface{}{}
	}
	newProjects := make(map[string]interface{}, len(names))
	for i, name := range names {
		entry := map[string]interface{}{}
		if prev, ok := oldProjects[name].(map[string]interface{}); ok {
			for k, v := range prev {
				entry[k] = v // 保留 instructions / tasks 等字段
			}
		} else {
			entry["instructions"] = []interface{}{}
			entry["tasks"] = map[string]interface{}{}
		}
		entry["root"] = paths[i]
		newProjects[name] = entry
	}
	doc["projects"] = newProjects
	if def, _ := doc["default"].(string); def == "" {
		doc["default"] = names[0]
	} else if _, ok := newProjects[def]; !ok {
		doc["default"] = names[0]
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("写 %s 失败: %w", tmp, err)
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换 %s 失败: %w", p, err)
	}
	// 光登记 projects.json 还不够：Gemini Bridge 的 MCP 调用按 control.sqlite3 的
	// policies 表校验每个连接对项目的权限，新项目没有策略会报「当前连接没有该项目的
	// 访问权限」。给当前连接补一份与已有项目相同（全 allow）的策略，免去浏览器扩展里
	// 逐个点批准；已有策略一律不动。
	if err := syncBridgePolicies(names); err != nil {
		logf("[mcp] 同步 Gemini Bridge 项目权限策略失败（不影响目录已写入）: %v", err)
	}
	// 保存顺序便于日志查看
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	logf("[mcp] 已更新 Gemini Bridge 允许目录（%d 个项目: %s）→ %s；正在运行的隧道需重启后生效",
		len(names), strings.Join(sorted, ", "), p)
	return nil
}

// syncBridgePolicies 给 current_links 里的当前连接补上新项目的 allow 策略。
// 模板取该连接已有策略（保留 commandAllowPrefixes/plugins 等字段约定），没有则用
// 与现有面板一致的默认全 allow。已有项目的策略不覆盖，避免改掉用户单独收紧的权限。
func syncBridgePolicies(projectNames []string) error {
	projectsPath := bridgeProjectsPath()
	if projectsPath == "" {
		return nil
	}
	dbPath := filepath.Join(filepath.Dir(projectsPath), "control.sqlite3")
	if _, err := os.Stat(dbPath); err != nil {
		return nil // 还没初始化过 Bridge 数据库，无需处理
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=rw&_pragma=busy_timeout(3000)")
	if err != nil {
		return err
	}
	defer db.Close()

	cids, err := func() ([]string, error) {
		rows, err := db.Query(`SELECT cid FROM current_links`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				return nil, err
			}
			if cid != "" {
				out = append(out, cid)
			}
		}
		return out, rows.Err()
	}()
	if err != nil || len(cids) == 0 {
		return err
	}

	for _, cid := range cids {
		existing := map[string]bool{}
		maxRev := 0
		rows, err := db.Query(`SELECT project, COALESCE(revision, 0) FROM policies WHERE cid = ?`, cid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var proj string
			var rev int
			if err := rows.Scan(&proj, &rev); err == nil {
				existing[proj] = true
				if rev > maxRev {
					maxRev = rev
				}
			}
		}
		rows.Close()

		// 模板：该连接最近一条已有策略的 data；没有则用默认全 allow 结构。
		template := map[string]interface{}{
			"connectionId":         cid,
			"read":                 "allow",
			"write":                "allow",
			"delete":               "allow",
			"push":                 "allow",
			"power":                "allow",
			"command":              "allow",
			"commandAllowPrefixes": []interface{}{},
			"tasks":                map[string]interface{}{},
			"plugins":              map[string]interface{}{},
		}
		var tplData string
		if err := db.QueryRow(`SELECT data FROM policies WHERE cid = ? ORDER BY revision DESC LIMIT 1`, cid).Scan(&tplData); err == nil && tplData != "" {
			var parsed map[string]interface{}
			if json.Unmarshal([]byte(tplData), &parsed) == nil && parsed != nil {
				template = parsed
			}
		}
		created := 0
		for _, name := range projectNames {
			if existing[name] {
				continue
			}
			dataMap := make(map[string]interface{}, len(template))
			for k, v := range template {
				dataMap[k] = v
			}
			dataMap["connectionId"] = cid
			b, err := json.Marshal(dataMap)
			if err != nil {
				return err
			}
			maxRev++
			if _, err := db.Exec(`INSERT OR REPLACE INTO policies(cid, project, revision, data) VALUES(?,?,?,?)`,
				cid, name, maxRev, string(b)); err != nil {
				return err
			}
			created++
		}
		if created > 0 {
			logf("[mcp] 已为当前连接补 %d 条项目权限策略（全 allow，模板沿用已有策略）", created)
		}
	}
	return nil
}
