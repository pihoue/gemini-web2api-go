package app

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// client_filter.go：把客户端每次请求都会携带、但与当前问答无关的大块内容在发往
// Gemini 网页端之前自动剔除，改由模型通过已连接的 MCP（默认 Gemini Bridge）按需取数：
//
//   - strip_system_prompt：去掉 role=system/developer 的客户端系统提示（例如 WorkBuddy
//     首轮 3.6 万字符的 "This conversation is powered by ..." 提示）；
//   - strip_tool_schemas：去掉客户端 tools 定义（首轮拼进 prompt 时约 11 万字符的 schema），
//     只在配置了 MCP 连接器名称且开启时生效，避免模型既没工具 schema 又没 MCP 可用。
//
// 两个开关默认关闭；开启后模型只看到用户/助手/工具历史 + 我们的 MCP 提及前缀。

type clientFilterStats struct {
	SystemCount     int
	SystemChars     int
	ToolCount       int
	ToolSchemaBytes int
}

func applyClientContextFilter(messages []map[string]interface{}, tools []map[string]interface{}, toolChoice interface{}) ([]map[string]interface{}, []map[string]interface{}, interface{}, clientFilterStats) {
	c := rtCfg()
	var st clientFilterStats
	// 客户端自动生成标题的小请求靠 system 里的指令（Generate a concise, sentence-case title…）
	// 才会输出标题；把它剥掉模型会当成普通对话回答，还会在网页端多出一条一样的会话。
	// 这类辅助请求保留 system 指令。
	keepSystem := isAuxiliaryTitleRequest(messages)
	if c.StripSystemPrompt && !keepSystem {
		out := make([]map[string]interface{}, 0, len(messages))
		for _, m := range messages {
			role := getStr(m, "role")
			if role == "system" || role == "developer" {
				st.SystemCount++
				st.SystemChars += utf8.RuneCountInString(contentToString(m["content"]))
				continue
			}
			out = append(out, m)
		}
		if st.SystemCount > 0 {
			messages = out
		}
	}
	if c.StripToolSchemas && len(tools) > 0 {
		if strings.TrimSpace(c.MCPConnectorName) == "" {
			// 没配 MCP 连接器就剥掉 tools，模型既不能调客户端工具也不能调 MCP，直接废掉
			logf("[filter] 已开启 strip_tool_schemas，但未配置 mcp_connector_name，保留客户端 tools")
		} else {
			if b, err := json.Marshal(tools); err == nil {
				st.ToolSchemaBytes = len(b)
			}
			st.ToolCount = len(tools)
			tools = nil
			toolChoice = nil
		}
	}
	if st.SystemCount > 0 || st.ToolCount > 0 {
		logf("[filter] 已剔除客户端 system 提示 %d 条（%d 字符）、tools schema %d 个（%d 字节）；剩余消息 %d 条，tools %d 个",
			st.SystemCount, st.SystemChars, st.ToolCount, st.ToolSchemaBytes, len(messages), len(tools))
	}
	return messages, tools, toolChoice, st
}

// isAuxiliaryTitleRequest 识别客户端自动生成会话标题的辅助请求（WorkBuddy 等会在对话
// 开始/更新标题时发一条 instructions 含 "Generate a concise, sentence-case title" 的小请求）。
// 这类请求不是用户对话：不能剥掉它的标题指令，也不能让它和主对话共用续接/落进网页会话列表。
func isAuxiliaryTitleRequest(messages []map[string]interface{}) bool {
	for _, m := range messages {
		role := getStr(m, "role")
		if role != "system" && role != "developer" {
			continue
		}
		s := strings.ToLower(contentToString(m["content"]))
		if strings.Contains(s, "sentence-case title") || strings.Contains(s, "concise title") ||
			(strings.Contains(s, "title") && strings.Contains(s, "3-7 words") && strings.Contains(s, "<session>")) {
			return true
		}
	}
	return false
}
