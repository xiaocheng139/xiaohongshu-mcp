package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSelfID  = "5808cd6b6a6a694dbd706cff"
	testGroupID = "138104998267790867"
)

// 结构取自真实响应，内容已脱敏。
const groupListBody = `{"code":0,"success":true,"msg":"成功","data":{"chats":[
	{"group_id":"138104998267790867","user_id":"5808cd6b6a6a694dbd706cff","last_msg_content":"欢迎","last_msg_time":1795810999165,
	 "info":{"group_name":"澳洲HPGE群","group_remark":"","user_num":104}},
	{"group_id":"200","user_id":"5808cd6b6a6a694dbd706cff","last_msg_content":"旧消息","last_msg_time":1000,
	 "info":{"group_name":"原名","group_remark":"备注名","user_num":3}}
],"page":0,"total":2}}`

const privateListBody = `{"code":0,"success":true,"msg":"成功","data":{"chats":[
	{"chat_user_id":"616df7f60000000002023e77","user_id":"5808cd6b6a6a694dbd706cff","last_msg_content":"[笔记] 标题","last_msg_time":1795837181000,
	 "info":{"nickname":"SunSun"}}
],"page":0,"total":1}}`

const groupHistoryBody = `{"code":0,"success":true,"msg":"成功","data":{"result":{"success":true,"code":0},"out_message_list":[
	{"store_id":12,"sender_id":"59b478f850c4b4632da369ab","created_at":1795810999110,"revoked":false,
	 "content":"{\"content\":\"{\\\"content\\\":\\\"@wspc Hi\\\"}\",\"nickname\":\"群友A\",\"content_type\":14,\"front_chain\":\"@wspc Hi\"}"},
	{"store_id":11,"sender_id":"5808cd6b6a6a694dbd706cff","created_at":1795810990000,"revoked":false,
	 "content":"{\"content\":\"大家好\",\"nickname\":\"wspc\",\"content_type\":1,\"front_chain\":\"\"}"},
	{"store_id":10,"sender_id":"138104998267790867","created_at":1795810980000,"revoked":true,
	 "content":"{\"content\":\"\",\"content_type\":2,\"front_chain\":\"[图片]\"}"}
]}}`

func TestParseChatKind(t *testing.T) {
	for in, want := range map[string]ChatKind{"": ChatKindAll, " Group ": ChatKindGroup, "private": ChatKindPrivate, "all": ChatKindAll} {
		got, err := ParseChatKind(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	_, err := ParseChatKind("群聊")
	assert.Error(t, err)
}

func TestParseChatID(t *testing.T) {
	id, err := ParseChatID(" 138104998267790867 ")
	require.NoError(t, err)
	assert.Equal(t, testGroupID, id)

	id, err = ParseChatID("200")
	require.NoError(t, err, "短的十进制群 id 应能通过")
	assert.Equal(t, "200", id)

	for _, bad := range []string{"bad-id!", "abc", "../chat", ""} {
		_, err = ParseChatID(bad)
		assert.Error(t, err, bad)
	}
}

func TestChatListMergesSortsAndLimits(t *testing.T) {
	groups, selfID, groupTotal, err := parseGroupChats([]byte(groupListBody))
	require.NoError(t, err)
	assert.Equal(t, testSelfID, selfID)
	assert.Equal(t, 2, groupTotal)
	assert.Equal(t, "备注名", groups[1].Name, "有备注时用备注名")
	assert.Equal(t, 104, groups[0].MemberCount)

	privates, _, privateTotal, err := parsePrivateChats([]byte(privateListBody))
	require.NoError(t, err)
	assert.Equal(t, 1, privateTotal)

	// 页面会重复请求同一页，合并后不应出现重复会话。
	privates = mergeChats(privates, privates)
	require.Len(t, privates, 1)

	chats := sortChats(append(groups, privates...), 2)
	require.Len(t, chats, 2)
	assert.Equal(t, "616df7f60000000002023e77", chats[0].ChatID)
	assert.Equal(t, ChatKindPrivate, chats[0].Kind)
	assert.Equal(t, testGroupID, chats[1].ChatID)
}

func TestBuildHistoryDecodesNestedContent(t *testing.T) {
	msgs, listed, err := parseHistory([]byte(groupHistoryBody))
	require.NoError(t, err)
	require.True(t, listed)

	groups, selfID, _, err := parseGroupChats([]byte(groupListBody))
	require.NoError(t, err)

	s := imState{selfID: selfID, groups: groups, kind: ChatKindGroup, pages: 1, messages: map[int64]rawChatMessage{}}
	for _, m := range msgs {
		s.messages[m.StoreID] = m
	}

	h := buildHistory(s, testGroupID, 50)
	assert.Equal(t, "澳洲HPGE群", h.Name)
	assert.Equal(t, ChatKindGroup, h.Kind)
	assert.True(t, h.HasMore, "最小序号大于 1，还有更早的消息")
	require.Len(t, h.Messages, 3)

	// 按时间升序
	assert.Equal(t, []int64{10, 11, 12}, []int64{h.Messages[0].ID, h.Messages[1].ID, h.Messages[2].ID})

	f, tr := false, true
	assert.Equal(t, ChatMessage{ID: 10, Time: 1795810980000, SenderID: testGroupID, FromMe: &f, Text: "[图片]", Revoked: true}, h.Messages[0])
	assert.Equal(t, "大家好", h.Messages[1].Text, "front_chain 为空时退回 content")
	assert.Equal(t, &tr, h.Messages[1].FromMe)
	assert.Equal(t, "群友A", h.Messages[2].Nickname)
	assert.Equal(t, "@wspc Hi", h.Messages[2].Text)
	assert.Equal(t, &f, h.Messages[2].FromMe)
}

func TestBuildHistoryKeepsMostRecentByCreatedAt(t *testing.T) {
	// 故意让 store_id 和 created_at 顺序不一致，验证按 created_at 排序再截取。
	s := imState{
		pages: 2,
		messages: map[int64]rawChatMessage{
			1: {StoreID: 1, CreatedAt: 300},
			2: {StoreID: 2, CreatedAt: 100},
			3: {StoreID: 3, CreatedAt: 200},
			4: {StoreID: 4, CreatedAt: 200},
		},
	}

	all := buildHistory(s, testGroupID, 10)
	assert.False(t, all.HasMore, "已取到序号 1，没有更早的消息")
	assert.Equal(t, []int64{2, 3, 4, 1}, []int64{all.Messages[0].ID, all.Messages[1].ID, all.Messages[2].ID, all.Messages[3].ID})

	// selfID 为空时 FromMe 应为 nil，而非 false。
	assert.Nil(t, all.Messages[0].FromMe)

	h := buildHistory(s, testGroupID, 2)
	require.Len(t, h.Messages, 2)
	assert.Equal(t, int64(4), h.Messages[0].ID)
	assert.Equal(t, int64(1), h.Messages[1].ID)
	assert.True(t, h.HasMore, "截断后还有更早的消息")
}

func TestHistoryExhaustedStopsPagination(t *testing.T) {
	c := newIMCapture()
	require.NoError(t, c.apply(epPrivateHistory, []byte(`{"code":0,"success":true,"data":{"out_message_list":[{"store_id":50,"created_at":1000}]}}`)))
	snap := c.snapshot()
	assert.True(t, snap.hasMore())

	// 翻页返回空历史页：即使最小 store_id > 1，也应标记为已耗尽。
	require.NoError(t, c.apply(epPrivateHistory, []byte(`{"code":0,"success":true,"data":{"out_message_list":[]}}`)))
	snap = c.snapshot()
	assert.False(t, snap.hasMore())
	h := buildHistory(snap, "0123456789abcdef", 50)
	assert.False(t, h.HasMore)
}

func TestParseHistoryRejectsFailedGroupResult(t *testing.T) {
	_, _, err := parseHistory([]byte(`{"code":0,"success":true,"data":{"result":{"success":false,"code":-1},"out_message_list":[]}}`))
	assert.ErrorContains(t, err, "result.code=-1")

	// 私信历史没有 result，空列表应正常返回。
	msgs, listed, err := parseHistory([]byte(`{"code":0,"success":true,"data":{"out_message_list":[]}}`))
	require.NoError(t, err)
	assert.True(t, listed)
	assert.Empty(t, msgs)
}

func TestClassifyIMURLIgnoresOtherChats(t *testing.T) {
	base := "https://edith.xiaohongshu.com/api/im/web/"
	assert.Equal(t, epGroupHistory, classifyIMURL(base+"red/group/messages/history?group_id="+testGroupID+"&last_id=3787", testGroupID))
	assert.Equal(t, epNone, classifyIMURL(base+"red/group/messages/history?group_id=999&last_id=1", testGroupID))
	assert.Equal(t, epPrivateHistory, classifyIMURL(base+"messages/history?chat_user_id=abc123&last_id=8", "abc123"))
	assert.Equal(t, epNone, classifyIMURL(base+"messages/history?chat_user_id=abc123", ""), "只读列表时不收历史")
	assert.Equal(t, epPrivateList, classifyIMURL(base+"v3/chats?limit=100&page=0", ""))
	assert.Equal(t, epNone, classifyIMURL("https://evil.example.com/api/im/web/v3/chats", ""))
}

func TestDecodeIMRejectsFailure(t *testing.T) {
	_, _, err := parseHistory([]byte(`{"code":-100,"success":false,"msg":"登录已过期"}`))
	assert.ErrorContains(t, err, "登录已过期")
}

func TestDecodeIMRejectsNullData(t *testing.T) {
	for _, body := range []string{
		`{"code":0,"success":true,"data":null}`,
		`{"code":0,"success":true}`,
	} {
		_, _, _, err := parsePrivateChats([]byte(body))
		assert.ErrorContains(t, err, "缺少 data", body)
	}
}

func TestMissingMessageListIsNotEmptyPage(t *testing.T) {
	c := newIMCapture()
	require.NoError(t, c.apply(epPrivateHistory, []byte(`{"code":0,"success":true,"data":{"out_message_list":[{"store_id":50,"created_at":1000}]}}`)))

	// 缺失或为 null 的消息列表无法判断是否到顶，不能标记为已耗尽，也不算翻页进展。
	for _, body := range []string{
		`{"code":0,"success":true,"data":{}}`,
		`{"code":0,"success":true,"data":{"out_message_list":null}}`,
	} {
		require.NoError(t, c.apply(epPrivateHistory, []byte(body)))
		snap := c.snapshot()
		assert.True(t, snap.hasMore(), body)
		assert.Equal(t, 1, snap.progress, body)
	}
}

func TestDuplicateHistoryPageIsNotProgress(t *testing.T) {
	c := newIMCapture()
	page := []byte(`{"code":0,"success":true,"data":{"out_message_list":[{"store_id":50,"created_at":1000}]}}`)
	require.NoError(t, c.apply(epPrivateHistory, page))
	require.NoError(t, c.apply(epPrivateHistory, page))
	snap := c.snapshot()
	assert.Equal(t, 2, snap.pages)
	assert.Equal(t, 1, snap.progress, "重复页不算翻页进展")

	require.NoError(t, c.apply(epPrivateHistory, []byte(`{"code":0,"success":true,"data":{"out_message_list":[{"store_id":49,"created_at":900}]}}`)))
	assert.Equal(t, 2, c.snapshot().progress)
}

func TestEndpointErrorClearedAfterSuccess(t *testing.T) {
	c := newIMCapture()
	c.fail(epPrivateHistory, errors.New("网络错误"))
	ctx := context.Background()
	never := func(*imState) bool { return false }
	assert.ErrorContains(t, c.waitFor(ctx, time.Second, never), "网络错误")

	// 同一接口重试成功后，旧错误不再让等待失败。
	c.clearErr(epPrivateHistory)
	assert.ErrorIs(t, c.waitFor(ctx, 10*time.Millisecond, never), errIMWaitTimeout)
}

func TestChatListAlwaysSerializesHasMore(t *testing.T) {
	b, err := json.Marshal(ChatList{Kind: ChatKindAll, Chats: []ChatSummary{}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"has_more":false`)
}
