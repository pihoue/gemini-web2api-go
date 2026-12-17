package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// mcp_connector.go：把 Gemini 网页端「自定义 MCP 连接器」（Connected Apps → Custom）的
// @ 提及注入发往网页端的 prompt 开头（国内/实验性扩展，默认关闭）。
//
// 背景：Gemini 网页版支持把用户自己注册的自定义 MCP 应用（例如 Gemini-Bridge + Cloudflare
// 隧道暴露的本机文件/命令工具）挂进对话。网页 UI 里是在输入框打 @ 选中连接器（生成一个
// chip）；但实测**走网页协议的原始请求**（StreamGenerate / WebChannel）只要 prompt 正文
// 开头带上 "@连接器名" 这段文字，Gemini 后端就会在同一次生成里经 Google 侧去调用该 MCP：
// 工具由 Google 的编排层执行，不需要浏览器扩展，也不占用额外的对话轮次/额度。
//
// Gemini Bridge 这类需要会话凭证的 MCP：在提及后紧跟一行「会话编号：GB-XXXX-XXXX-XXXX」
// （Bridge 的 session_id），Bridge 校验通过后才会真的执行本机工具。票据可由面板手填，
// 或从本机 Gemini Bridge 的 control.sqlite3 里自动读取当前连接的会话票据。
func mcpConnectorPrefix() string {
	c := rtCfg()
	name := strings.TrimSpace(c.MCPConnectorName)
	if name == "" {
		return ""
	}
	ticket := strings.TrimSpace(c.MCPConnectorTicket)
	if ticket == "" && c.MCPConnectorTicketAuto {
		ticket = autoBridgeTicket()
	}
	var b strings.Builder
	b.WriteString("@")
	b.WriteString(name)
	b.WriteString("\n")
	if ticket != "" {
		b.WriteString("会话编号：")
		b.WriteString(ticket)
		b.WriteString("\n")
	}
	b.WriteString("\n")
	if c.StripSystemPrompt || c.StripToolSchemas {
		b.WriteString("（客户端系统提示与工具定义已被过滤；需要查看本地目录、读写文件、执行命令或获取项目资料时，请直接调用该连接器的 MCP 工具，不要凭空猜测。）\n\n")
	}
	return b.String()
}

var (
	bridgeTicketMu  sync.Mutex
	bridgeTicketVal string
	bridgeTicketAt  time.Time
)

const bridgeTicketTTL = 30 * time.Second

// autoBridgeTicket 从本机 Gemini Bridge 的 control.sqlite3 读当前连接最近登记的会话票据。
// 读不到（没装 / 路径不同 / 数据库被占用）返回空；连接器仍可按无凭证方式尝试。
func autoBridgeTicket() string {
	bridgeTicketMu.Lock()
	defer bridgeTicketMu.Unlock()
	if !bridgeTicketAt.IsZero() && time.Since(bridgeTicketAt) < bridgeTicketTTL {
		return bridgeTicketVal
	}
	var candidates []string
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		candidates = append(candidates, filepath.Join(base, "GeminiBridge", "control.sqlite3"))
	}
	if base := os.Getenv("APPDATA"); base != "" {
		candidates = append(candidates, filepath.Join(base, "GeminiBridge", "control.sqlite3"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".local", "share", "gemini-bridge", "control.sqlite3"),
			filepath.Join(home, "Library", "Application Support", "GeminiBridge", "control.sqlite3"),
		)
	}
	tok := ""
	for _, path := range candidates {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if tok = readBridgeTicket(path); tok != "" {
			break
		}
	}
	bridgeTicketVal, bridgeTicketAt = tok, time.Now()
	return tok
}

// readBridgeTicket 查当前连接（current_links 最新一条）下最近一条 /app/ 会话的票据。
// 表结构是 Gemini Bridge 0.1.x/0.2.x 的 chat_sessions(cid, chat_path, token, …)；任一属于
// 当前 cid 的有效 token 都能通过 Bridge 的 session_id 校验。
func readBridgeTicket(path string) string {
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=busy_timeout(800)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return ""
	}
	defer db.Close()
	var tok string
	err = db.QueryRow(`SELECT token FROM chat_sessions
		WHERE cid = (SELECT cid FROM current_links ORDER BY rowid DESC LIMIT 1)
		  AND chat_path LIKE '/app/%' AND token IS NOT NULL AND token <> ''
		ORDER BY rowid DESC LIMIT 1`).Scan(&tok)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tok)
}
