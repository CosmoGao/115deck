package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const defaultSSEHeartbeatInterval = 15 * time.Second

// handleEvents 提供受管理员 Session 保护的 SSE 实时事件流（GET /api/v1/events），
// 实时推送传输速率、当前文件进度、批次状态变更、双模认证与风控状态变更，并附带定时心跳。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.opts.Events == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "events_unavailable", "event bus is not initialized")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, http.StatusInternalServerError, "streaming_unsupported", "streaming response is not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// 先行订阅事件总线再输出 connected 握手帧，防止客户端刚连通就丢失紧随其后的首条事件。
	ch, unsub := s.opts.Events.Subscribe(r.Context(), 64)
	defer unsub()

	hello, _ := json.Marshal(map[string]any{
		"type":      "connected",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
	_, _ = fmt.Fprintf(w, "event: connected\ndata: %s\n\n", hello)
	flusher.Flush()

	hbInterval := s.opts.SSEHeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = defaultSSEHeartbeatInterval
	}
	ticker := time.NewTicker(hbInterval)
	defer ticker.Stop()

	var shutdownDone <-chan struct{}
	if s.opts.ShutdownCtx != nil {
		shutdownDone = s.opts.ShutdownCtx.Done()
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-shutdownDone:
			return
		case <-ticker.C:
			hb, _ := json.Marshal(map[string]any{
				"type":      "heartbeat",
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			})
			_, _ = fmt.Fprintf(w, "event: heartbeat\ndata: %s\n\n", hb)
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			evName := sanitizeSSEField(ev.Type)
			if evName == "" {
				evName = "message"
			}
			if ev.ID != "" {
				_, _ = fmt.Fprintf(w, "id: %s\n", sanitizeSSEField(ev.ID))
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evName, data)
			flusher.Flush()
		}
	}
}

func sanitizeSSEField(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return strings.TrimSpace(s)
}
