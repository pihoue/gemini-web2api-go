package app

import (
	"encoding/json"
	"sort"
	"time"
)

// conv_persist.go：把 multi_turn 的会话续接状态落到本地数据库（kv 表）。
//
// 原先 convStore 只在内存里：进程一重启续接就断，客户端下一轮只能重新新开会话、
// 把整段历史再当附件发一次。现在 convPut / convTake 都会把映射快照写进 kv 的
// conv_state_v1，启动时 loadConvState() 读回内存，续接跨重启依然命中。
//
// 落盘的只有哈希指纹键 + 会话标识（cid/rid/rcid/tok26）/账号 id/代理 id，不存消息
// 正文。登录态账号的 cookie 不写进这里，恢复时从账号池取最新值（运行期间它可能被
// 保活/续期过）；只有匿名会话的 session cookie 随状态保存。
const (
	convPersistKV  = "conv_state_v1"
	convPersistMax = 100
)

var convPersistOn bool

type convStatePersist struct {
	Cid       string `json:"cid"`
	Rid       string `json:"rid"`
	Rcid      string `json:"rcid"`
	Tok26     string `json:"tok26"`
	Turn      int    `json:"turn"`
	Cookie    string `json:"cookie,omitempty"`
	Sapisid   string `json:"sapisid,omitempty"`
	IsLogin   bool   `json:"is_login"`
	AccountID int64  `json:"account_id,omitempty"`
	Authuser  int    `json:"authuser,omitempty"`
	ProxyID   int64  `json:"proxy_id,omitempty"`
	ProxyURL  string `json:"proxy_url,omitempty"`
	Updated   int64  `json:"updated"`
}

// convPersistLocked 把当前 convStore 快照写进 kv（调用方必须持有 convMu）。
func convPersistLocked() {
	if !convPersistOn {
		return
	}
	keys := make([]string, 0, len(convStore))
	items := make([]convStatePersist, 0, len(convStore))
	for k, st := range convStore {
		p := convStatePersist{
			Cid: st.cid, Rid: st.rid, Rcid: st.rcid, Tok26: st.tok26, Turn: st.turn,
			IsLogin: st.isLogin, AccountID: st.accountID, Authuser: st.authuser,
			ProxyID: st.proxyID, ProxyURL: st.proxyURL, Updated: st.updated.UnixMilli(),
		}
		if !st.isLogin {
			p.Cookie, p.Sapisid = st.cookie, st.sapisid
		}
		keys = append(keys, k)
		items = append(items, p)
	}

	m := make(map[string]convStatePersist, len(items))
	if len(items) > convPersistMax {
		// 只落最新的 convPersistMax 个，避免快照无限涨大
		idx := make([]int, len(items))
		for i := range idx {
			idx[i] = i
		}
		sort.Slice(idx, func(a, b int) bool { return items[idx[a]].Updated > items[idx[b]].Updated })
		for _, i := range idx[:convPersistMax] {
			m[keys[i]] = items[i]
		}
	} else {
		for i, p := range items {
			m[keys[i]] = p
		}
	}

	b, err := json.Marshal(m)
	if err != nil {
		logf("[conv] 本地会话状态序列化失败: %v", err)
		return
	}
	if err := kvSet(convPersistKV, string(b)); err != nil {
		logf("[conv] 本地会话状态写盘失败: %v", err)
	}
}

// loadConvState 在服务启动时恢复上次落盘的续接状态。
func loadConvState() {
	convPersistOn = true
	raw := kvGet(convPersistKV)
	if raw == "" {
		return
	}
	var m map[string]convStatePersist
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		logf("[conv] 本地会话状态损坏，已忽略: %v", err)
		return
	}
	now := time.Now()
	restored, dropped := 0, 0
	convMu.Lock()
	for k, p := range m {
		updated := time.UnixMilli(p.Updated)
		if p.Updated == 0 || now.Sub(updated) > convTTL {
			dropped++
			continue
		}
		st := &convState{
			cid: p.Cid, rid: p.Rid, rcid: p.Rcid, tok26: p.Tok26, turn: p.Turn,
			isLogin: p.IsLogin, accountID: p.AccountID, authuser: p.Authuser,
			proxyID: p.ProxyID, proxyURL: p.ProxyURL, updated: updated,
		}
		if p.IsLogin && p.AccountID > 0 {
			a := accountByID(p.AccountID)
			if a == nil || a.Status != "enabled" || a.Cookie == "" {
				dropped++
				continue
			}
			// 账号 cookie 可能已被保活/续期，恢复时用账号池里最新的一份
			st.cookie = a.Cookie
			st.sapisid = extractSAPISID(a.Cookie)
			st.authuser = a.AuthUser
		} else {
			st.cookie, st.sapisid = p.Cookie, p.Sapisid
		}
		convStore[k] = st
		restored++
	}
	convMu.Unlock()
	if restored > 0 || dropped > 0 {
		// 顺手把已过期/失效的条目从快照里清掉
		convMu.Lock()
		convPersistLocked()
		convMu.Unlock()
	}
	logf("[conv] 从本地会话状态恢复 %d 个（丢弃过期/失效 %d 个）", restored, dropped)
}
