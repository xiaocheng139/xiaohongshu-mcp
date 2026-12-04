package xiaohongshu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	Kind ChatKind `json:"kind"`
	// HasMore 表示平台返回的总会话数超过本次返回的条数（仅读取首屏列表，不自动翻页）。
	HasMore bool          `json:"has_more"`
	Chats   []ChatSummary `json:"chats"`
}

// ChatMessage 一条聊天消息。
type ChatMessage struct {
	ID       int64  `json:"id"`   // 会话内递增序号（store_id）
	Time     int64  `json:"time"` // 毫秒时间戳
	SenderID string `json:"sender_id"`
	Nickname string `json:"nickname,omitempty"` // 仅群聊消息带发送者昵称
	// FromMe 为 nil 表示未能从页面获取到当前登录账号 ID，无法判定是否为自己发送。
	FromMe *bool `json:"from_me,omitempty"`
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

// chatIDPattern 群聊 id 是十进制数字（可能很短），用户 id 是十六进制。
var chatIDPattern = regexp.MustCompile(`^(?:[0-9]{1,32}|[0-9a-f]{8,32})$`)

// ParseChatID 校验并规范化会话 ID。
func ParseChatID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if !chatIDPattern.MatchString(id) {
		return "", fmt.Errorf("无效的 chat_id %q，应取自 list_chats", id)
	}
	return id, nil
}

// List 读取会话列表（首屏），按最近消息时间倒序。
func (c *ChatAction) List(ctx context.Context, kind ChatKind, limit int) (*ChatList, error) {
	if limit <= 0 {
		limit = 50
	}

	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	page := c.page.Context(ctx)
	capture, stop := watchIM(page, kind, "")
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
	var total int
	if kind != ChatKindPrivate {
		chats = append(chats, snap.groups...)
		total += max(snap.groupTotal, len(snap.groups))
	}
	if kind != ChatKindGroup {
		chats = append(chats, snap.privates...)
		total += max(snap.privateTotal, len(snap.privates))
	}
	sorted := sortChats(chats, limit)
	return &ChatList{
		Kind:    kind,
		HasMore: total > len(sorted),
		Chats:   sorted,
	}, nil
}

// Messages 读取会话最近的 limit 条消息。打开会话会被小红书标记为已读。
func (c *ChatAction) Messages(ctx context.Context, chatID string, limit int) (*ChatHistory, error) {
	chatID, err := ParseChatID(chatID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	page := c.page.Context(ctx)
	defer closeTabWhenDone(page)()
	capture, stop := watchIM(page, ChatKindAll, chatID)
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

	// 会话名和账号 ID 来自列表接口，与历史接口并发加载，多等一会儿；拿到所需信息或两类列表都已加载即可返回。
	_ = capture.waitFor(ctx, 5*time.Second, func(s *imState) bool {
		return (s.selfID != "" && s.findChat(chatID) != nil) || (s.groupsLoaded && s.privatesLoaded)
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}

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

	// 首屏已满足 limit 或确认无更早消息时直接返回，不依赖消息区 DOM（例如空会话只渲染空状态）。
	snap := capture.snapshot()
	if len(snap.messages) >= limit || !snap.hasMore() {
		return nil
	}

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

		progress := snap.progress
		if err := page.Mouse.Scroll(0, -1200, 5); err != nil {
			return fmt.Errorf("滚动加载失败: %w", err)
		}
		humanize.Delay(ctx, humanize.BetweenScroll)

		err := capture.waitFor(ctx, 3*time.Second, func(s *imState) bool { return s.progress > progress })
		if err == nil {
			stalled = 0
		} else if errors.Is(err, errIMWaitTimeout) {
			stalled++
		} else {
			return err
		}

		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// errIMWaitTimeout 区分「翻页未触发新请求」和真正的接口/取消错误。
var errIMWaitTimeout = errors.New("等待消息接口响应超时")

// imState 是捕获到的接口数据。
type imState struct {
	selfID           string
	groups           []ChatSummary
	privates         []ChatSummary
	groupTotal       int
	privateTotal     int
	groupsLoaded     bool
	privatesLoaded   bool
	kind             ChatKind
	pages            int
	progress         int // 收到新消息或确认历史耗尽的次数；重复页不计入
	historyExhausted bool
	messages         map[int64]rawChatMessage
}

// hasMore 判断是否还有更早的消息：收到空页、达到最小序号 1、或已确认耗尽时为 false。
func (s *imState) hasMore() bool {
	if s.historyExhausted {
		return false
	}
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

// findChat 在已加载的会话列表里查找会话。
func (s *imState) findChat(chatID string) *ChatSummary {
	for _, list := range [][]ChatSummary{s.groups, s.privates} {
		for i := range list {
			if list[i].ChatID == chatID {
				return &list[i]
			}
		}
	}
	return nil
}

// imCapture 收集页面自己发出的 IM 接口响应，不重放请求、不自己签名。
type imCapture struct {
	mu    sync.Mutex
	state imState
	// errs 按接口记录最近一次错误；同一接口之后成功会清除，重试成功不再影响等待。
	errs    map[imEndpoint]error
	changed chan struct{}
}

func (c *imCapture) update(fn func(s *imState)) {
	c.mu.Lock()
	fn(&c.state)
	c.mu.Unlock()
	c.notify()
}

func (c *imCapture) fail(ep imEndpoint, err error) {
	c.mu.Lock()
	c.errs[ep] = err
	c.mu.Unlock()
	c.notify()
}

// clearErr 在接口成功后清除它之前的错误。
func (c *imCapture) clearErr(ep imEndpoint) {
	c.mu.Lock()
	delete(c.errs, ep)
	c.mu.Unlock()
}

func (c *imCapture) notify() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// firstErr 按接口顺序返回一个错误，调用方需持锁。
func (c *imCapture) firstErr() error {
	for ep := epGroupList; ep <= epPrivateHistory; ep++ {
		if err := c.errs[ep]; err != nil {
			return err
		}
	}
	return nil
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
		ok, err := cond(&c.state), c.firstErr()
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
			return fmt.Errorf("%w（%s）", errIMWaitTimeout, timeout)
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

func newIMCapture() *imCapture {
	return &imCapture{
		state:   imState{messages: map[int64]rawChatMessage{}},
		errs:    map[imEndpoint]error{},
		changed: make(chan struct{}, 1),
	}
}

// watchIM 监听 IM 接口响应。chatID 为空时只收会话列表，且按 kind 过滤要上报错误的列表接口。
func watchIM(page *rod.Page, kind ChatKind, chatID string) (*imCapture, func()) {
	p, cancel := page.WithCancel()
	capture := newIMCapture()
	type pending struct {
		ep     imEndpoint
		status int
	}
	requests := make(map[proto.NetworkRequestID]*pending)

	wantListErr := func(ep imEndpoint) bool {
		switch kind {
		case ChatKindGroup:
			return ep == epGroupList
		case ChatKindPrivate:
			return ep == epPrivateList
		default:
			return ep == epGroupList || ep == epPrivateList
		}
	}
	// reportIMErr 读会话时列表只用来补会话名，列表出错不影响读消息；读列表时只对请求关注的 kind 上报错误。
	reportIMErr := func(ep imEndpoint, err error) {
		if (chatID == "" && wantListErr(ep)) || ep == epGroupHistory || ep == epPrivateHistory {
			capture.fail(ep, err)
		}
	}

	wait := p.EachEvent(func(e *proto.NetworkRequestWillBeSent) {
		// 重定向时 CDP 复用 RequestID，先清掉上一跳的记录，只跟踪当前地址。
		delete(requests, e.RequestID)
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
		report := func(err error) { reportIMErr(r.ep, err) }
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
			return
		}
		capture.clearErr(r.ep)
	}, func(e *proto.NetworkLoadingFailed) {
		r, ok := requests[e.RequestID]
		if !ok {
			return
		}
		delete(requests, e.RequestID)
		// 页面自己取消的请求（导航、重复请求）不算错误。
		if !e.Canceled {
			reportIMErr(r.ep, fmt.Errorf("消息接口网络错误: %s", e.ErrorText))
		}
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
		chats, selfID, total, err := parseGroupChats(body)
		if err != nil {
			return err
		}
		c.update(func(s *imState) {
			s.groups = mergeChats(s.groups, chats)
			if total > s.groupTotal {
				s.groupTotal = total
			}
			s.groupsLoaded = true
			if s.selfID == "" {
				s.selfID = selfID
			}
		})
	case epPrivateList:
		chats, selfID, total, err := parsePrivateChats(body)
		if err != nil {
			return err
		}
		c.update(func(s *imState) {
			s.privates = mergeChats(s.privates, chats)
			if total > s.privateTotal {
				s.privateTotal = total
			}
			s.privatesLoaded = true
			if s.selfID == "" {
				s.selfID = selfID
			}
		})
	case epGroupHistory, epPrivateHistory:
		msgs, listed, err := parseHistory(body)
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
			if !listed {
				return
			}
			if len(msgs) == 0 {
				if !s.historyExhausted {
					s.historyExhausted = true
					s.progress++
				}
				return
			}
			added := false
			for _, m := range msgs {
				if _, ok := s.messages[m.StoreID]; !ok {
					added = true
				}
				s.messages[m.StoreID] = m
			}
			if added {
				s.progress++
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
	if d := bytes.TrimSpace(env.Data); len(d) == 0 || bytes.Equal(d, []byte("null")) {
		return errors.New("消息接口响应缺少 data")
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

func parseGroupChats(body []byte) ([]ChatSummary, string, int, error) {
	var data struct {
		Chats []rawGroupChat `json:"chats"`
		Total int            `json:"total"`
	}
	if err := decodeIM(body, &data); err != nil {
		return nil, "", 0, err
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
	return chats, selfID, data.Total, nil
}

func parsePrivateChats(body []byte) ([]ChatSummary, string, int, error) {
	var data struct {
		Chats []rawPrivateChat `json:"chats"`
		Total int              `json:"total"`
	}
	if err := decodeIM(body, &data); err != nil {
		return nil, "", 0, err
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
	return chats, selfID, data.Total, nil
}

// parseHistory 解析历史页。listed 为 false 表示响应里没有消息列表（缺失或 null），
// 此时不能判断是否到顶，调用方不应把它当作空页。
func parseHistory(body []byte) (msgs []rawChatMessage, listed bool, err error) {
	var data struct {
		// 群聊历史在 data 里还有一层 result；私信历史没有。
		Result *struct {
			Success bool `json:"success"`
			Code    int  `json:"code"`
		} `json:"result"`
		Messages *[]rawChatMessage `json:"out_message_list"`
	}
	if err := decodeIM(body, &data); err != nil {
		return nil, false, err
	}
	if data.Result != nil && !data.Result.Success {
		return nil, false, fmt.Errorf("消息接口返回失败（result.code=%d）", data.Result.Code)
	}
	if data.Messages == nil {
		return nil, false, nil
	}
	return *data.Messages, true, nil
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

// buildHistory 按创建时间升序（时间相同时按 store_id 升序）排序，再截取最近的 limit 条。
func buildHistory(s imState, chatID string, limit int) *ChatHistory {
	msgs := make([]rawChatMessage, 0, len(s.messages))
	for _, m := range s.messages {
		msgs = append(msgs, m)
	}
	sort.Slice(msgs, func(i, j int) bool {
		if msgs[i].CreatedAt != msgs[j].CreatedAt {
			return msgs[i].CreatedAt < msgs[j].CreatedAt
		}
		return msgs[i].StoreID < msgs[j].StoreID
	})
	more := s.hasMore()
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
		more = true
	}

	h := &ChatHistory{ChatID: chatID, Kind: s.kind, HasMore: more, Messages: make([]ChatMessage, 0, len(msgs))}
	if c := s.findChat(chatID); c != nil {
		h.Name = c.Name
	}
	for _, r := range msgs {
		h.Messages = append(h.Messages, convertChatMessage(r, s.selfID))
	}
	return h
}

func convertChatMessage(r rawChatMessage, selfID string) ChatMessage {
	m := ChatMessage{
		ID:       r.StoreID,
		Time:     r.CreatedAt,
		SenderID: r.SenderID,
		Revoked:  r.Revoked,
	}
	if selfID != "" {
		fromMe := r.SenderID == selfID
		m.FromMe = &fromMe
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
