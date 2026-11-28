package xiaohongshu

import (
	"testing"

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

func TestChatListMergesSortsAndLimits(t *testing.T) {
	groups, selfID, err := parseGroupChats([]byte(groupListBody))
	require.NoError(t, err)
	assert.Equal(t, testSelfID, selfID)
	assert.Equal(t, "备注名", groups[1].Name, "有备注时用备注名")
	assert.Equal(t, 104, groups[0].MemberCount)

	privates, _, err := parsePrivateChats([]byte(privateListBody))
	require.NoError(t, err)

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
	msgs, err := parseHistory([]byte(groupHistoryBody))
	require.NoError(t, err)

	groups, selfID, err := parseGroupChats([]byte(groupListBody))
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

	assert.Equal(t, ChatMessage{ID: 10, Time: 1795810980000, SenderID: testGroupID, Text: "[图片]", Revoked: true}, h.Messages[0])
	assert.Equal(t, "大家好", h.Messages[1].Text, "front_chain 为空时退回 content")
	assert.True(t, h.Messages[1].FromMe)
	assert.Equal(t, "群友A", h.Messages[2].Nickname)
	assert.Equal(t, "@wspc Hi", h.Messages[2].Text)
	assert.False(t, h.Messages[2].FromMe)
}

func TestBuildHistoryKeepsMostRecent(t *testing.T) {
	s := imState{pages: 2, messages: map[int64]rawChatMessage{}}
	for id := int64(1); id <= 5; id++ {
		s.messages[id] = rawChatMessage{StoreID: id}
	}

	all := buildHistory(s, testGroupID, 10)
	assert.False(t, all.HasMore, "已取到序号 1，没有更早的消息")

	h := buildHistory(s, testGroupID, 2)
	require.Len(t, h.Messages, 2)
	assert.Equal(t, int64(4), h.Messages[0].ID)
	assert.Equal(t, int64(5), h.Messages[1].ID)
	assert.True(t, h.HasMore, "截断后还有更早的消息")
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
	_, err := parseHistory([]byte(`{"code":-100,"success":false,"msg":"登录已过期"}`))
	assert.ErrorContains(t, err, "登录已过期")
}
