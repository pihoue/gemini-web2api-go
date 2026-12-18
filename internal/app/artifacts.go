package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// artifacts.go：把模型生成的图片/音频等媒体产物落盘成文件，通过本机 HTTP 端点
// （http://127.0.0.1:8083/artifacts/<hash>.<ext>）返回给客户端渲染。
//
// 以前是直接把 base64 data URL 写进回复 markdown：
//   - WorkBuddy 聊天界面显示不了超长 data URL 图片；
//   - 这段几 MB 的 base64 还会被客户端作为 assistant 历史原样回传，下一轮拼成
//     2 MB+ 的 prompt，上游直接 502 "Request contains an invalid argument"。
// 改成短 URL 后，历史里只留一行链接；真正图片由本机端点按文件返回（支持缓存/range），
// 也顺带让旧历史里残留的 data URL 在发往上游前被 stripDataURLs 压成短占位。

func artifactDir() string {
	base := filepath.Dir(cfg.DBPath)
	if base == "" || base == "." {
		base = "data"
	}
	return filepath.Join(base, "artifacts")
}

func artifactBaseURL() string {
	host := "127.0.0.1"
	if cfg.Host != "" && cfg.Host != "0.0.0.0" && cfg.Host != "::" {
		host = cfg.Host
	}
	port := cfg.Port
	if port <= 0 {
		port = 8083
	}
	return fmt.Sprintf("http://%s:%d", host, port)
}

func artifactExt(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/ogg":
		return ".ogg"
	case "audio/mp4", "audio/m4a":
		return ".m4a"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	}
	return ".bin"
}

func artifactMime(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	}
	return "application/octet-stream"
}

// saveArtifact 把产物字节写到 artifacts 目录（按内容哈希命名幂等），返回可访问 URL。
func saveArtifact(data []byte, mime string) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("empty artifact")
	}
	name := ""
	ext := artifactExt(mime)
	sum := sha256.Sum256(data)
	name = hex.EncodeToString(sum[:12]) + ext
	dir := artifactDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err != nil {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
	}
	return artifactBaseURL() + "/artifacts/" + name, nil
}

// handleArtifact 提供 /artifacts/<hash>.<ext> 的静态文件访问（本机聊天客户端加载图片用）。
func handleArtifact(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/artifacts/")
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(artifactDir(), name)
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", artifactMime(name))
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.ServeContent(w, r, name, st.ModTime(), f)
}
