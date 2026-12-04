package xiaohongshu

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
)

// ChatKind 会话类型。
type ChatKind string

const (
	ChatKindAll     ChatKind = "all"
	ChatKindGroup   ChatKind = "group"   // 群聊
	ChatKindPrivate ChatKind = "private" // 私信
)

// ParseChatKind 解析会话类型，空值默认为 all。
func ParseChatKind(s string) (ChatKind, error) {
	switch k := ChatKind(strings.TrimSpace(strings.ToLower(s))); k {
	case "":
		return ChatKindAll, nil
	case ChatKindAll, ChatKindGroup, ChatKindPrivate:
		return k, nil
	}
	return "", fmt.Errorf("未知的会话类型 %q，可选：all / group / private", s)
}

// ChatSummary 会话列表里的一项。
type ChatSummary struct {
	// ChatID 群聊为 group_id，私信为对方 user_id，可直接传给 get_chat_messages。
	ChatID      string   `json:"chat_id"`
	Kind        ChatKind `json:"kind"`
	Name        string   `json:"name"`
	MemberCount int      `json:"member_count,omitempty"`
	LastMessage string   `json:"last_message"`
	LastTime    int64    `json:"last_time"` // 毫秒时间戳
}

// ChatList 会话列表。
type ChatList struct {
	Kind  ChatKind      `json:"kind"`
	Chats []ChatSummary `json:"chats"`
}

// ChatMessage 一条聊天消息。
type ChatMessage struct {
	ID       int64  `json:"id"`   // 会话内递增序号（store_id）
	Time     int64  `json:"time"` // 毫秒时间戳
	SenderID string `json:"sender_id"`
	Nickname string `json:"nickname,omitempty"` // 仅群聊消息带发送者昵称
	FromMe   bool   `json:"from_me"`
	// Text 是页面上的预览文本：文字原样返回，图片/笔记等为「[图片]」「[笔记] 标题」这类占位。
	Text    string `json:"text"`
	Revoked bool   `json:"revoked,omitempty"`
}

// ChatHistory 一个会话最近的消息，按时间升序。
type ChatHistory struct {
	ChatID string   `json:"chat_id"`
	Kind   ChatKind `json:"kind"`
	Name   string   `json:"name,omitempty"`
	// HasMore 表示更早的消息还没取完。
	HasMore  bool          `json:"has_more"`
	Messages []ChatMessage `json:"messages"`
}

// ChatAction 读私信和群聊。
type ChatAction struct {
	page *rod.Page
}

func NewChatAction(page *rod.Page) *ChatAction {
	return &ChatAction{page: page}
}

const chatURL = "https://www.xiaohongshu.com/chat"

// chatIDPattern 群聊 id 是十进制数字，用户 id 是十六进制。
var chatIDPattern = regexp.MustCompile(`^[0-9a-f]{8,32}$`)

// List 读取会话列表，按最近消息时间倒序。
func (c *ChatAction) List(ctx context.Context, kind ChatKind, limit int) (*ChatList, error) {
	if limit <= 0 {
		limit = 50
	}

	page := c.page.Context(ctx).Timeout(90 * time.Second)
	capture, stop := watchIM(page, "")
	defer stop()

	if err := page.Navigate(chatURL); err != nil {
		return nil, fmt.Errorf("打开消息页失败: %w", err)
	}

	ready := func(s *imState) bool {
		return (kind == ChatKindPrivate || s.groupsLoaded) && (kind == ChatKindGroup || s.privatesLoaded)
	}
	if err := capture.waitFor(ctx, 30*time.Second, ready); err != nil {
		return nil, fmt.Errorf("未等到会话列表，可能未登录或页面结构已变化（当前页面 %s）: %w", currentURL(page), err)
	}

	snap := capture.snapshot()
	var chats []ChatSummary
	if kind != ChatKindPrivate {
		chats = append(chats, snap.groups...)
	}
	if kind != ChatKindGroup {
		chats = append(chats, snap.privates...)
	}
	return &ChatList{Kind: kind, Chats: sortChats(chats, limit)}, nil
}

// Messages 读取会话最近的 limit 条消息。打开会话会被小红书标记为已读。
func (c *ChatAction) Messages(ctx context.Context, chatID string, limit int) (*ChatHistory, error) {
	chatID = strings.TrimSpace(chatID)
	if !chatIDPattern.MatchString(chatID) {
		return nil, fmt.Errorf("无效的 chat_id %q，应取自 list_chats", chatID)
	}
	if limit <= 0 {
		limit = 50
	}

	page := c.page.Context(ctx).Timeout(3 * time.Minute)
	defer closeTabWhenDone(page)()
	capture, stop := watchIM(page, chatID)
	defer stop()

	if err := page.Navigate(chatURL + "/" + chatID); err != nil {
		return nil, fmt.Errorf("打开会话失败: %w", err)
	}

	if err := capture.waitFor(ctx, 30*time.Second, func(s *imState) bool { return s.pages > 0 }); err != nil {
		return nil, fmt.Errorf("未等到会话消息，chat_id 可能不存在、未登录或页面结构已变化（当前页面 %s）: %w", currentURL(page), err)
	}
	humanize.Delay(ctx, humanize.AfterNavigate)

	if err := c.loadOlder(ctx, page, capture, limit); err != nil {
		return nil, err
	}

	// 会话名来自列表接口，与历史接口并发加载，多等一会儿；等不到只是缺名字。
	_ = capture.waitFor(ctx, 5*time.Second, func(s *imState) bool { return s.groupsLoaded && s.privatesLoaded })

	return buildHistory(capture.snapshot(), chatID, limit), nil
}

// currentURL 返回页面当前地址，用于报错时判断是否被重定向到登录或验证页。
func currentURL(page *rod.Page) string {
	info, err := page.Info()
	if err != nil {
		return "未知"
	}
	return info.URL
}

// loadOlder 在消息区向上滚动，让页面自己翻页，直到条数够用或没有更早的消息。
func (c *ChatAction) loadOlder(ctx context.Context, page *rod.Page, capture *imCapture, limit int) error {
	const (
		maxRounds  = 60
		maxStalled = 3 // 连续几轮滚动都没有新页就认为到顶
	)

	list, err := page.Element(".xhs-im-msg-list")
	if err != nil {
		return fmt.Errorf("未找到消息区: %w", err)
	}
	if err := humanize.Hover(list); err != nil {
		return fmt.Errorf("移动到消息区失败: %w", err)
	}

	stalled := 0
	for range maxRounds {
		snap := capture.snapshot()
		if len(snap.messages) >= limit || !snap.hasMore() || stalled >= maxStalled {
			return nil
		}

		pages := snap.pages
		if err := page.Mouse.Scroll(0, -1200, 5); err != nil {
			return fmt.Errorf("滚动加载失败: %w", err)
		}
		humanize.Delay(ctx, humanize.BetweenScroll)

		if capture.waitFor(ctx, 3*time.Second, func(s *imState) bool { return s.pages > pages }) == nil {
			stalled = 0
		} else {
			stalled++
		}

		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// imState 是捕获到的接口数据。
type imState struct {
	selfID         string
	groups         []ChatSummary
	privates       []ChatSummary
	groupsLoaded   bool
	privatesLoaded bool
	kind           ChatKind
	pages          int
	messages       map[int64]rawChatMessage
}

// hasMore 按最小序号判断是否还有更早的消息；序号从 1 开始。
func (s *imState) hasMore() bool {
	if s.pages == 0 {
		return true
	}
	for id := range s.messages {
		if id <= 1 {
			return false
		}
	}
	return len(s.messages) > 0
}

// imCapture 收集页面自己发出的 IM 接口响应，不重放请求、不自己签名。
type imCapture struct {
	mu      sync.Mutex
	state   imState
	err     error
	changed chan struct{}
}

func (c *imCapture) update(fn func(s *imState)) {
	c.mu.Lock()
	fn(&c.state)
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *imCapture) fail(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// snapshot 拷贝一份当前状态，调用方无需持锁。
func (c *imCapture) snapshot() imState {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state
	s.groups = slices.Clone(c.state.groups)
	s.privates = slices.Clone(c.state.privates)
	s.messages = maps.Clone(c.state.messages)
	return s
}

// waitFor 等到条件满足、接口报错或超时。
func (c *imCapture) waitFor(ctx context.Context, timeout time.Duration, cond func(*imState) bool) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		ok, err := cond(&c.state), c.err
		c.mu.Unlock()
		if ok {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-c.changed:
		case <-deadline.C:
			return fmt.Errorf("等待超时（%s）", timeout)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// imEndpoint 关心的 IM 接口。
type imEndpoint int

const (
	epNone imEndpoint = iota
	epGroupList
	epPrivateList
	epGroupHistory
	epPrivateHistory
)

// classifyIMURL 识别接口；历史接口只认当前会话，避免混入其他会话的响应。
func classifyIMURL(raw, chatID string) imEndpoint {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasSuffix(u.Hostname(), ".xiaohongshu.com") {
		return epNone
	}
	switch u.Path {
	case "/api/im/web/chats/group":
		return epGroupList
	case "/api/im/web/v3/chats":
		return epPrivateList
	case "/api/im/web/red/group/messages/history":
		if chatID != "" && u.Query().Get("group_id") == chatID {
			return epGroupHistory
		}
	case "/api/im/web/messages/history":
		if chatID != "" && u.Query().Get("chat_user_id") == chatID {
			return epPrivateHistory
		}
	}
	return epNone
}

// watchIM 监听 IM 接口响应。chatID 为空时只收会话列表。
func watchIM(page *rod.Page, chatID string) (*imCapture, func()) {
	p, cancel := page.WithCancel()
	capture := &imCapture{
		state:   imState{messages: map[int64]rawChatMessage{}},
		changed: make(chan struct{}, 1),
	}
	type pending struct {
		ep     imEndpoint
		status int
	}
	requests := make(map[proto.NetworkRequestID]*pending)

	wait := p.EachEvent(func(e *proto.NetworkRequestWillBeSent) {
		if e.Request.Method != "GET" {
			return
		}
		if ep := classifyIMURL(e.Request.URL, chatID); ep != epNone {
			requests[e.RequestID] = &pending{ep: ep}
		}
	}, func(e *proto.NetworkResponseReceived) {
		if r, ok := requests[e.RequestID]; ok {
			r.status = e.Response.Status
		}
	}, func(e *proto.NetworkLoadingFinished) {
		r, ok := requests[e.RequestID]
		if !ok {
			return
		}
		delete(requests, e.RequestID)
		// 读会话时列表只用来补会话名，列表出错不影响读消息。
		report := func(err error) {
			if chatID == "" || r.ep == epGroupHistory || r.ep == epPrivateHistory {
				capture.fail(err)
			}
		}
		if r.status < 200 || r.status >= 300 {
			report(fmt.Errorf("消息接口请求失败（HTTP %d）", r.status))
			return
		}
		body, err := responseBody(p, e.RequestID)
		if err != nil {
			report(err)
			return
		}
		if err := capture.apply(r.ep, body); err != nil {
			report(err)
		}
	}, func(e *proto.NetworkLoadingFailed) {
		delete(requests, e.RequestID)
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		wait()
	}()
	return capture, func() { cancel(); <-done }
}

func responseBody(p *rod.Page, id proto.NetworkRequestID) ([]byte, error) {
	res, err := (proto.NetworkGetResponseBody{RequestID: id}).Call(p)
	if err != nil {
		return nil, fmt.Errorf("读取消息接口响应失败: %w", err)
	}
	if !res.Base64Encoded {
		return []byte(res.Body), nil
	}
	body, err := base64.StdEncoding.DecodeString(res.Body)
	if err != nil {
		return nil, fmt.Errorf("解码消息接口响应失败: %w", err)
	}
	return body, nil
}

// apply 解析一个响应并合并进状态。
func (c *imCapture) apply(ep imEndpoint, body []byte) error {
	switch ep {
	case epGroupList:
		chats, selfID, err := parseGroupChats(body)
		if err != nil {
			return err
		}
		c.update(func(s *imState) {
			s.groups = mergeChats(s.groups, chats)
			s.groupsLoaded = true
			if s.selfID == "" {
				s.selfID = selfID
			}
		})
	case epPrivateList:
		chats, selfID, err := parsePrivateChats(body)
		if err != nil {
			return err
		}
		c.update(func(s *imState) {
			s.privates = mergeChats(s.privates, chats)
			s.privatesLoaded = true
			if s.selfID == "" {
				s.selfID = selfID
			}
		})
	case epGroupHistory, epPrivateHistory:
		msgs, err := parseHistory(body)
		if err != nil {
			return err
		}
		kind := ChatKindGroup
		if ep == epPrivateHistory {
			kind = ChatKindPrivate
		}
		c.update(func(s *imState) {
			s.kind = kind
			s.pages++
			for _, m := range msgs {
				s.messages[m.StoreID] = m
			}
		})
	}
	return nil
}

// 接口外层结构。
type imEnvelope struct {
	Code    int             `json:"code"`
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
}

func decodeIM(body []byte, data any) error {
	var env imEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("解析消息接口响应失败: %w", err)
	}
	if !env.Success || env.Code != 0 {
		return fmt.Errorf("消息接口返回失败（code=%d）: %s", env.Code, env.Msg)
	}
	if err := json.Unmarshal(env.Data, data); err != nil {
		return fmt.Errorf("解析消息接口 data 失败: %w", err)
	}
	return nil
}

// 接口原始结构。字段名与接口一致。
type (
	rawGroupChat struct {
		GroupID     string `json:"group_id"`
		UserID      string `json:"user_id"`
		LastContent string `json:"last_msg_content"`
		LastTime    int64  `json:"last_msg_time"`
		Info        struct {
			Name    string `json:"group_name"`
			Remark  string `json:"group_remark"`
			UserNum int    `json:"user_num"`
		} `json:"info"`
	}

	rawPrivateChat struct {
		ChatUserID  string `json:"chat_user_id"`
		UserID      string `json:"user_id"`
		LastContent string `json:"last_msg_content"`
		LastTime    int64  `json:"last_msg_time"`
		Info        struct {
			Nickname string `json:"nickname"`
		} `json:"info"`
	}

	rawChatMessage struct {
		StoreID   int64  `json:"store_id"`
		SenderID  string `json:"sender_id"`
		CreatedAt int64  `json:"created_at"`
		Revoked   bool   `json:"revoked"`
		// Content 是 JSON 字符串，内含昵称和预览文本。
		Content string `json:"content"`
	}

	rawMessageContent struct {
		Content    string `json:"content"`
		Nickname   string `json:"nickname"`
		FrontChain string `json:"front_chain"`
	}
)

func parseGroupChats(body []byte) ([]ChatSummary, string, error) {
	var data struct {
		Chats []rawGroupChat `json:"chats"`
	}
	if err := decodeIM(body, &data); err != nil {
		return nil, "", err
	}
	var selfID string
	chats := make([]ChatSummary, 0, len(data.Chats))
	for _, r := range data.Chats {
		if r.GroupID == "" {
			continue
		}
		selfID = r.UserID
		name := r.Info.Remark
		if name == "" {
			name = r.Info.Name
		}
		chats = append(chats, ChatSummary{
			ChatID:      r.GroupID,
			Kind:        ChatKindGroup,
			Name:        name,
			MemberCount: r.Info.UserNum,
			LastMessage: r.LastContent,
			LastTime:    r.LastTime,
		})
	}
	return chats, selfID, nil
}

func parsePrivateChats(body []byte) ([]ChatSummary, string, error) {
	var data struct {
		Chats []rawPrivateChat `json:"chats"`
	}
	if err := decodeIM(body, &data); err != nil {
		return nil, "", err
	}
	var selfID string
	chats := make([]ChatSummary, 0, len(data.Chats))
	for _, r := range data.Chats {
		if r.ChatUserID == "" {
			continue
		}
		selfID = r.UserID
		chats = append(chats, ChatSummary{
			ChatID:      r.ChatUserID,
			Kind:        ChatKindPrivate,
			Name:        r.Info.Nickname,
			LastMessage: r.LastContent,
			LastTime:    r.LastTime,
		})
	}
	return chats, selfID, nil
}

func parseHistory(body []byte) ([]rawChatMessage, error) {
	var data struct {
		Messages []rawChatMessage `json:"out_message_list"`
	}
	if err := decodeIM(body, &data); err != nil {
		return nil, err
	}
	return data.Messages, nil
}

// mergeChats 合并分页结果；页面会重复请求同一页，按 ChatID 去重。
func mergeChats(have, add []ChatSummary) []ChatSummary {
	seen := make(map[string]int, len(have))
	for i, c := range have {
		seen[c.ChatID] = i
	}
	for _, c := range add {
		if i, ok := seen[c.ChatID]; ok {
			have[i] = c
			continue
		}
		seen[c.ChatID] = len(have)
		have = append(have, c)
	}
	return have
}

// sortChats 按最近消息时间倒序并截断。
func sortChats(chats []ChatSummary, limit int) []ChatSummary {
	sort.SliceStable(chats, func(i, j int) bool { return chats[i].LastTime > chats[j].LastTime })
	if len(chats) > limit {
		chats = chats[:limit]
	}
	if chats == nil {
		chats = []ChatSummary{}
	}
	return chats
}

// buildHistory 取最近的 limit 条，按时间升序输出。
func buildHistory(s imState, chatID string, limit int) *ChatHistory {
	ids := make([]int64, 0, len(s.messages))
	for id := range s.messages {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	more := s.hasMore()
	if len(ids) > limit {
		ids = ids[len(ids)-limit:]
		more = true
	}

	h := &ChatHistory{ChatID: chatID, Kind: s.kind, HasMore: more, Messages: make([]ChatMessage, 0, len(ids))}
	for _, list := range [][]ChatSummary{s.groups, s.privates} {
		for _, c := range list {
			if c.ChatID == chatID {
				h.Name = c.Name
			}
		}
	}
	for _, id := range ids {
		h.Messages = append(h.Messages, convertChatMessage(s.messages[id], s.selfID))
	}
	return h
}

func convertChatMessage(r rawChatMessage, selfID string) ChatMessage {
	m := ChatMessage{
		ID:       r.StoreID,
		Time:     r.CreatedAt,
		SenderID: r.SenderID,
		FromMe:   selfID != "" && r.SenderID == selfID,
		Revoked:  r.Revoked,
	}
	var c rawMessageContent
	if json.Unmarshal([]byte(r.Content), &c) == nil {
		m.Nickname = c.Nickname
		m.Text = c.FrontChain
		if m.Text == "" {
			m.Text = c.Content
		}
	}
	return m
}
