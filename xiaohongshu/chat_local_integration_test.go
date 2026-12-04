//go:build integration

package xiaohongshu

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
)

// chatFixtureHTML 聊天消息页：初始 fetch 一页私信历史，并渲染可滚动的 .xhs-im-msg-list。
func chatFixtureHTML(chatID, extra string) string {
	return `<html><body>` +
		`<div class="xhs-im-msg-list" style="width:400px;height:400px;overflow:auto">` +
		strings.Repeat(`<div style="height:100px">msg</div>`, 10) +
		`</div>` +
		`<script>fetch("/api/im/web/messages/history?chat_user_id=` + chatID + `")</script>` +
		extra + `</body></html>`
}

// TestChatMessagesDeadline 读取消息时渲染进程不响应输入，Messages 也必须在截止时间后返回。
//
// 回归的是同一类问题：rod 的 Mouse 绑定在建页时的 *rod.Page 上，humanize.Hover 和
// page.Mouse.Scroll 在渲染进程卡住时会无视截止时间一直等。
func TestChatMessagesDeadline(t *testing.T) {
	humanize.SetProvider(feedDetailFixtureTiming{})
	t.Cleanup(func() { humanize.SetProvider(humanize.DefaultProvider{}) })
	b := newSearchFixtureBrowser(t)

	const chatID = "0123456789abcdef"
	// 第一页只有 1 条且 store_id > 1，确保 loadOlder 会进入 Hover + Scroll 翻页循环。
	historyMore := `{"code":0,"success":true,"data":{"out_message_list":[{"store_id":10,"sender_id":"u1","created_at":1700000000000,"content":"{\"content\":\"hi\",\"nickname\":\"u1\"}"}]}}`
	// store_id == 1 表示已到最早一条，用于 normal 用例快速结束。
	historyDone := `{"code":0,"success":true,"data":{"out_message_list":[{"store_id":1,"sender_id":"u1","created_at":1700000000000,"content":"{\"content\":\"hello\",\"nickname\":\"u1\"}"}]}}`

	cases := []struct {
		name     string
		body     string
		history  string
		deadline time.Duration
		wantText string
	}{
		{
			name:     "wheel_hang",
			body:     chatFixtureHTML(chatID, hangOnInput("wheel")),
			history:  historyMore,
			deadline: 6 * time.Second,
		},
		{
			name:     "mousemove_hang",
			body:     chatFixtureHTML(chatID, hangOnInput("mousemove")),
			history:  historyMore,
			deadline: 6 * time.Second,
		},
		{
			name:     "normal",
			body:     chatFixtureHTML(chatID, ""),
			history:  historyDone,
			deadline: 15 * time.Second,
			wantText: "hello",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hung := make(chan struct{})
			var hungOnce sync.Once

			page := b.MustPage()
			router := page.HijackRequests()
			router.MustAdd("*", func(h *rod.Hijack) {
				h.OnError = func(error) {}
				switch h.Request.URL().Path {
				case "/hang-start":
					hungOnce.Do(func() { close(hung) })
					h.Response.SetHeader("Content-Type", "text/plain")
					h.Response.SetBody("")
				case "/api/im/web/messages/history":
					h.Response.SetHeader("Content-Type", "application/json")
					h.Response.SetBody(tc.history)
				default:
					h.Response.SetHeader("Content-Type", "text/html; charset=utf-8")
					h.Response.SetBody(tc.body)
				}
			})
			go router.Run()
			t.Cleanup(func() { _ = router.Stop() })

			ctx, cancel := context.WithTimeout(context.Background(), tc.deadline)
			defer cancel()

			var (
				res      *ChatHistory
				err      error
				panicked any
			)
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { panicked = recover() }()
				res, err = NewChatAction(page).Messages(ctx, chatID, 20)
			}()

			select {
			case <-done:
			case <-time.After(tc.deadline + 5*time.Second):
				t.Fatalf("截止时间 %v 过后 5s 仍未返回", tc.deadline)
			}

			if tc.wantText == "" {
				select {
				case <-hung:
				default:
					t.Fatal("页面没有卡住，用例没覆盖到输入卡死")
				}
				require.True(t, err != nil || panicked != nil, "卡住的页面不该取到消息")
				return
			}
			require.Nil(t, panicked)
			require.NoError(t, err)
			require.Len(t, res.Messages, 1)
			require.Equal(t, tc.wantText, res.Messages[0].Text)
		})
	}
}
