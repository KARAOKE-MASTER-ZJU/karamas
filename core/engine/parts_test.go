package engine

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"karamas/core/playlist"
)

// 选择分 P 期间房间可能已切到没有分 P 的歌，此时要提示歌曲已切换，而不是不支持。
func TestSelectingPartOfPreviousSongReportsSwitch(t *testing.T) {
	room := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"changed":true,"hash":"H","list":{"singing":{"id":"B","url":"https://example.com/b.mp4","title":"B"}}}`)
	}))
	defer room.Close()
	e := newTestEngine(t, newFake(true), room.URL)
	_, err := e.SelectPart(t.Context(), "A", 1)
	if failed, ok := errors.AsType[*playlist.Error](err); !ok || failed.Code != "STALE_CONTEXT" {
		t.Fatalf("返回 %v，应为 STALE_CONTEXT", err)
	}
}
