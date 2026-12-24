package api

import (
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

const (
	// announcementURL 顶栏副标题公告源，返回纯文本
	announcementURL    = "https://fndesk.imcq.top/?get=QT"
	announcementMaxLen = 300
)

// 放宽到 15 秒：冷启动时 DNS 解析与首次 TLS 握手在部分环境可能超过 5 秒
var announcementClient = &http.Client{Timeout: 15 * time.Second}

// handleAnnouncement 由后端拉取公告地址并返回纯文本，供顶栏副标题在默认文案后替换。
// 拉取失败或内容为空时返回 502，前端保留默认文案。
func (s *Server) handleAnnouncement(w http.ResponseWriter, r *http.Request) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, announcementURL, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	resp, err := announcementClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeError(w, http.StatusBadGateway, errAnnouncementStatus(resp.StatusCode))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	text := normalizeAnnouncement(string(raw))
	if text == "" {
		writeError(w, http.StatusBadGateway, errAnnouncementEmpty)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"text": text})
}

type announcementError string

func (e announcementError) Error() string { return string(e) }

const errAnnouncementEmpty announcementError = "公告内容为空"

func errAnnouncementStatus(code int) error {
	return announcementError("公告地址返回异常状态 (" + http.StatusText(code) + ")")
}

// normalizeAnnouncement 清理控制字符、折叠空白为单行并限制长度，保证顶栏副标题为一行小字
func normalizeAnnouncement(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	count, space := 0, false
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if count > 0 {
				space = true
			}
			continue
		}
		if space && count < announcementMaxLen {
			b.WriteByte(' ')
			count++
			space = false
		}
		if count >= announcementMaxLen {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}
