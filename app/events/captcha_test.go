package events

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tbapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/tg-spam/app/events/mocks"
)

const testGroupID = int64(-100123)

func testCaptchaConfig() CaptchaConfig {
	return CaptchaConfig{Enabled: true, Question: "What is 2+2?", Options: []string{"3", "4", "5"}, Answer: 2,
		Timeout: time.Minute, FailAction: CaptchaFailKick, Intro: "Hi {name}, {seconds}s", PassMsg: "ok",
		FailMsg: "bad", NotYours: "not yours"}
}

// captchaAPI returns a mock where sends to the chats in noDM fail, like Telegram does for users who never started the bot
func captchaAPI(noDM ...int64) *mocks.TbAPIMock {
	var msgID int
	return &mocks.TbAPIMock{
		SendFunc: func(c tbapi.Chattable) (tbapi.Message, error) {
			if m, ok := c.(tbapi.MessageConfig); ok {
				for _, id := range noDM {
					if m.ChatID == id {
						return tbapi.Message{}, errors.New("Forbidden: bot can't initiate conversation with a user")
					}
				}
			}
			msgID++
			return tbapi.Message{MessageID: msgID}, nil
		},
		RequestFunc: func(c tbapi.Chattable) (*tbapi.APIResponse, error) { return &tbapi.APIResponse{Ok: true}, nil },
	}
}

func newTestCaptcha(api *mocks.TbAPIMock, cfg CaptchaConfig) *captcha {
	c := newCaptcha(api, cfg)
	c.setChat(testGroupID, "Group")
	return c
}

// buttonData returns the callback data of the button with the given text in the last question sent
func buttonData(t *testing.T, api *mocks.TbAPIMock, text string) string {
	t.Helper()
	calls := api.SendCalls()
	require.NotEmpty(t, calls)
	msg, ok := calls[len(calls)-1].C.(tbapi.MessageConfig)
	require.True(t, ok)
	kb, ok := msg.ReplyMarkup.(tbapi.InlineKeyboardMarkup)
	require.True(t, ok)
	for _, row := range kb.InlineKeyboard {
		if row[0].Text == text {
			return *row[0].CallbackData
		}
	}
	t.Fatalf("no button %q", text)
	return ""
}

func requestsOf[T any](api *mocks.TbAPIMock) []T {
	var res []T
	for _, c := range api.RequestCalls() {
		if v, ok := c.C.(T); ok {
			res = append(res, v)
		}
	}
	return res
}

func TestCaptcha_NewMemberInDM(t *testing.T) {
	api := captchaAPI()
	c := newTestCaptcha(api, testCaptchaConfig())
	c.OnNewMember(&tbapi.User{ID: 42, FirstName: "Ann"})

	mutes := requestsOf[tbapi.RestrictChatMemberConfig](api)
	require.Len(t, mutes, 1)
	assert.False(t, mutes[0].Permissions.CanSendMessages)
	assert.NotZero(t, mutes[0].UntilDate, "mute ends by itself")

	sent := api.SendCalls()[0].C.(tbapi.MessageConfig)
	assert.Equal(t, int64(42), sent.ChatID, "asked in DM")
	assert.Contains(t, sent.Text, `<a href="tg://user?id=42">Ann</a>`)
	assert.Contains(t, sent.Text, "60s")
	assert.Contains(t, sent.Text, "What is 2+2?")

	data := buttonData(t, api, "4")
	require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: data}))

	mutes = requestsOf[tbapi.RestrictChatMemberConfig](api)
	require.Len(t, mutes, 2)
	assert.True(t, mutes[1].Permissions.CanSendMessages, "mute lifted")
	assert.Empty(t, requestsOf[tbapi.BanChatMemberConfig](api))
	edit, ok := api.SendCalls()[1].C.(tbapi.EditMessageTextConfig)
	require.True(t, ok, "DM question replaced by the result")
	assert.Equal(t, "ok", edit.Text)
	assert.Empty(t, c.pending)
}

func TestCaptcha_GroupFallbackWrongAnswer(t *testing.T) {
	api := captchaAPI(42)
	c := newTestCaptcha(api, testCaptchaConfig())
	c.OnNewMember(&tbapi.User{ID: 42, FirstName: "Ann"})

	calls := api.SendCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, testGroupID, calls[1].C.(tbapi.MessageConfig).ChatID, "asked in the group")

	data := buttonData(t, api, "3")
	// another member can't answer
	require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "x", From: &tbapi.User{ID: 7}, Data: data}))
	cbs := requestsOf[tbapi.CallbackConfig](api)
	require.Len(t, cbs, 1)
	assert.True(t, cbs[0].ShowAlert)
	assert.Equal(t, "not yours", cbs[0].Text)
	assert.Len(t, c.pending, 1)

	require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "y", From: &tbapi.User{ID: 42}, Data: data}))
	assert.Len(t, requestsOf[tbapi.DeleteMessageConfig](api), 1, "group question deleted")
	assert.Len(t, requestsOf[tbapi.BanChatMemberConfig](api), 1, "kicked")
	unban := requestsOf[tbapi.UnbanChatMemberConfig](api)
	require.Len(t, unban, 1, "kick lets them join again")
	assert.True(t, unban[0].OnlyIfBanned)
	assert.Empty(t, c.pending)
}

func TestCaptcha_Timeout(t *testing.T) {
	for _, tc := range []struct {
		action              string
		bans, unbans, mutes int
	}{
		{action: CaptchaFailKick, bans: 1, unbans: 1, mutes: 1},
		{action: CaptchaFailBan, bans: 1, mutes: 1},
		{action: CaptchaFailMute, mutes: 2},
	} {
		t.Run(tc.action, func(t *testing.T) {
			api := captchaAPI(42)
			cfg := testCaptchaConfig()
			cfg.FailAction = tc.action
			c := newTestCaptcha(api, cfg)
			c.OnNewMember(&tbapi.User{ID: 42, FirstName: "Ann"})
			ch := c.pending[42]
			require.NotNil(t, ch)
			ch.timer.Stop()
			c.onTimeout(42, ch.seq)
			assert.Len(t, requestsOf[tbapi.DeleteMessageConfig](api), 1)
			assert.Len(t, requestsOf[tbapi.BanChatMemberConfig](api), tc.bans)
			assert.Len(t, requestsOf[tbapi.UnbanChatMemberConfig](api), tc.unbans)
			mutes := requestsOf[tbapi.RestrictChatMemberConfig](api)
			assert.Len(t, mutes, tc.mutes)
			if tc.action == CaptchaFailMute {
				assert.Zero(t, mutes[1].UntilDate, "muted for good")
			}
			assert.Empty(t, c.pending)
		})
	}
}

func TestCaptcha_JoinRequest(t *testing.T) {
	t.Run("correct answer approves and skips the group question", func(t *testing.T) {
		api := captchaAPI()
		c := newTestCaptcha(api, testCaptchaConfig())
		req := &tbapi.ChatJoinRequest{Chat: tbapi.Chat{ID: testGroupID}, From: tbapi.User{ID: 42, FirstName: "Ann"}, UserChatID: 42}
		c.OnJoinRequest(req)
		assert.Empty(t, requestsOf[tbapi.RestrictChatMemberConfig](api), "not a member yet")
		require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "4")}))
		assert.Len(t, requestsOf[tbapi.ApproveChatJoinRequestConfig](api), 1)

		sends := len(api.SendCalls())
		c.OnNewMember(&tbapi.User{ID: 42, FirstName: "Ann"})
		assert.Len(t, api.SendCalls(), sends, "no second question")
		assert.Empty(t, requestsOf[tbapi.RestrictChatMemberConfig](api))
	})

	t.Run("wrong answer declines", func(t *testing.T) {
		api := captchaAPI()
		c := newTestCaptcha(api, testCaptchaConfig())
		c.OnJoinRequest(&tbapi.ChatJoinRequest{Chat: tbapi.Chat{ID: testGroupID}, From: tbapi.User{ID: 42}, UserChatID: 42})
		require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "5")}))
		assert.Len(t, requestsOf[tbapi.DeclineChatJoinRequest](api), 1)
		assert.Empty(t, requestsOf[tbapi.ApproveChatJoinRequestConfig](api))
	})

	t.Run("no DM approves for a group question", func(t *testing.T) {
		api := captchaAPI(42)
		c := newTestCaptcha(api, testCaptchaConfig())
		c.OnJoinRequest(&tbapi.ChatJoinRequest{Chat: tbapi.Chat{ID: testGroupID}, From: tbapi.User{ID: 42}, UserChatID: 42})
		assert.Len(t, requestsOf[tbapi.ApproveChatJoinRequestConfig](api), 1)
		assert.Empty(t, c.pending)
	})

	t.Run("other chat ignored", func(t *testing.T) {
		api := captchaAPI()
		c := newTestCaptcha(api, testCaptchaConfig())
		c.OnJoinRequest(&tbapi.ChatJoinRequest{Chat: tbapi.Chat{ID: -5}, From: tbapi.User{ID: 42}, UserChatID: 42})
		assert.Empty(t, api.SendCalls())
		assert.Empty(t, api.RequestCalls())
	})
}

func TestCaptcha_Skips(t *testing.T) {
	api := captchaAPI()
	c := newTestCaptcha(api, testCaptchaConfig())
	c.isSuper = func(name string, _ int64) bool { return name == "admin" }
	c.isApproved = func(id int64) bool { return id == 5 }
	c.OnNewMember(&tbapi.User{ID: 1, UserName: "admin"})
	c.OnNewMember(&tbapi.User{ID: 5})
	c.OnNewMember(&tbapi.User{ID: 6, IsBot: true})
	assert.Empty(t, api.SendCalls())
	assert.Empty(t, api.RequestCalls())

	c.SetConfig(CaptchaConfig{})
	c.OnNewMember(&tbapi.User{ID: 9})
	assert.Empty(t, api.SendCalls(), "disabled")
}

func TestCaptcha_ShuffleKeepsAnswer(t *testing.T) {
	cfg := testCaptchaConfig()
	cfg.Shuffle = true
	for i := range 20 {
		api := captchaAPI()
		c := newTestCaptcha(api, cfg)
		id := int64(100 + i)
		c.OnNewMember(&tbapi.User{ID: id})
		require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: id}, Data: buttonData(t, api, "4")}))
		assert.Empty(t, requestsOf[tbapi.BanChatMemberConfig](api))
	}
}

func TestCaptcha_StaleAndBadCallbacks(t *testing.T) {
	api := captchaAPI()
	c := newTestCaptcha(api, testCaptchaConfig())
	c.OnNewMember(&tbapi.User{ID: 42})
	data := buttonData(t, api, "4")
	parts := strings.Split(data, ":")
	stale := fmt.Sprintf("Q:%s:%d:%s", parts[1], 999, parts[3])
	require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: stale}))
	assert.Len(t, c.pending, 1, "stale button ignored")
	require.Error(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: "Q:bad"}))

	c.OnLeft(42)
	assert.Empty(t, c.pending)
	assert.Len(t, requestsOf[tbapi.DeleteMessageConfig](api), 1)
}

func TestCaptcha_PassMute(t *testing.T) {
	api := captchaAPI(42)
	cfg := testCaptchaConfig()
	cfg.PassMute = 15 * time.Minute
	c := newTestCaptcha(api, cfg)
	c.OnNewMember(&tbapi.User{ID: 42, FirstName: "Ann"})
	require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "4")}))

	mutes := requestsOf[tbapi.RestrictChatMemberConfig](api)
	require.Len(t, mutes, 2)
	assert.False(t, mutes[1].Permissions.CanSendMessages, "still muted")
	left := time.Until(time.Unix(mutes[1].UntilDate, 0))
	assert.InDelta(t, (15 * time.Minute).Seconds(), left.Seconds(), 5, "Telegram lifts it after 15 minutes")
	assert.Empty(t, requestsOf[tbapi.BanChatMemberConfig](api))
	assert.Empty(t, c.pending)
}

func TestCaptcha_RandomQuestion(t *testing.T) {
	cfg := testCaptchaConfig()
	cfg.Extra = []CaptchaQuestion{{Question: "Capital of France?", Options: []string{"Paris", "Rome"}, Answer: 1},
		{Question: "broken", Options: []string{"only one"}, Answer: 1}}
	assert.Len(t, cfg.Questions(), 2, "invalid question skipped")
	seen := map[string]bool{}
	for i := range 60 {
		api := captchaAPI()
		c := newTestCaptcha(api, cfg)
		id := int64(500 + i)
		c.OnNewMember(&tbapi.User{ID: id})
		text := api.SendCalls()[0].C.(tbapi.MessageConfig).Text
		right := "4"
		if strings.Contains(text, "Capital of France?") {
			seen["france"], right = true, "Paris"
		} else {
			require.Contains(t, text, "What is 2+2?")
			seen["math"] = true
		}
		require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: id}, Data: buttonData(t, api, right)}))
		assert.Empty(t, requestsOf[tbapi.BanChatMemberConfig](api), "right answer of the asked question passes")
	}
	assert.Len(t, seen, 2, "both questions were asked")
}

func TestCaptcha_DuplicateJoinReport(t *testing.T) {
	api := captchaAPI(42)
	c := newTestCaptcha(api, testCaptchaConfig())
	c.OnNewMember(&tbapi.User{ID: 42})
	require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{ID: "1", From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "4")}))
	sends := len(api.SendCalls())
	c.OnNewMember(&tbapi.User{ID: 42}) // the same join reported by the member update
	assert.Len(t, api.SendCalls(), sends, "no second question for the same join")

	c.OnLeft(42)
	c.OnNewMember(&tbapi.User{ID: 42})
	assert.Greater(t, len(api.SendCalls()), sends, "a new join after leaving is asked again")
}

func TestListener_ProcChatMember(t *testing.T) {
	api := captchaAPI(42)
	l := &TelegramListener{TbAPI: api, Captcha: testCaptchaConfig(), chatID: testGroupID, BotUsername: "mybot"}
	l.captcha().setChat(testGroupID, "Group")
	upd := func(chat int64, user tbapi.User, old, now tbapi.ChatMember) *tbapi.ChatMemberUpdated {
		old.User, now.User = &user, &user
		return &tbapi.ChatMemberUpdated{Chat: tbapi.Chat{ID: chat}, OldChatMember: old, NewChatMember: now}
	}
	left, member := tbapi.ChatMember{Status: "left"}, tbapi.ChatMember{Status: "member"}

	l.procChatMember(upd(-5, tbapi.User{ID: 42}, left, member))
	assert.Empty(t, api.SendCalls(), "other chat ignored")
	l.procChatMember(upd(testGroupID, tbapi.User{ID: 7, UserName: "mybot"}, left, member))
	assert.Empty(t, api.SendCalls(), "the bot itself ignored")
	l.procChatMember(upd(testGroupID, tbapi.User{ID: 42}, member, tbapi.ChatMember{Status: "restricted", IsMember: true}))
	assert.Empty(t, api.SendCalls(), "restricting a member is no join")

	l.procChatMember(upd(testGroupID, tbapi.User{ID: 42, FirstName: "Ann"}, left, member))
	require.Len(t, api.SendCalls(), 2, "DM tried, then asked in the group")
	assert.Len(t, l.captcha().pending, 1)

	l.procChatMember(upd(testGroupID, tbapi.User{ID: 42}, tbapi.ChatMember{Status: "restricted", IsMember: true}, left))
	assert.Empty(t, l.captcha().pending, "leaving drops the question")
}

func TestCaptcha_WelcomeMsg(t *testing.T) {
	cfg := testCaptchaConfig()
	cfg.WelcomeMsg = "rules https://t.me/a_b/1"

	for _, tc := range []struct {
		name               string
		failEdit, failSend bool
		wantEdit           bool // delivered by the edit
		wantGroup          bool
	}{
		{name: "put into the question", failSend: true, wantEdit: true},
		{name: "edit fails, new DM", failEdit: true},
		{name: "edit and DM fail, group", failEdit: true, failSend: true, wantGroup: true},
	} {
		t.Run("join request, "+tc.name, func(t *testing.T) {
			api := captchaAPI()
			c := newTestCaptcha(api, cfg)
			base := api.SendFunc
			approved := -1
			api.SendFunc = func(m tbapi.Chattable) (tbapi.Message, error) {
				switch msg := m.(type) {
				case tbapi.EditMessageTextConfig:
					if tc.failEdit {
						return tbapi.Message{}, errors.New("edit refused")
					}
					approved = len(requestsOf[tbapi.ApproveChatJoinRequestConfig](api))
				case tbapi.MessageConfig:
					if tc.failSend && msg.ChatID == 77 && msg.Text == cfg.WelcomeMsg {
						return tbapi.Message{}, errors.New("Forbidden: bot can't initiate conversation with a user")
					}
					if strings.Contains(msg.Text, cfg.WelcomeMsg) {
						approved = len(requestsOf[tbapi.ApproveChatJoinRequestConfig](api))
					}
				}
				return base(m)
			}
			c.OnJoinRequest(&tbapi.ChatJoinRequest{Chat: tbapi.Chat{ID: testGroupID}, From: tbapi.User{ID: 42}, UserChatID: 77})
			require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "4")}))
			calls := api.SendCalls()
			last := calls[len(calls)-1].C
			if tc.wantEdit {
				edit, ok := last.(tbapi.EditMessageTextConfig)
				require.True(t, ok)
				assert.Equal(t, int64(77), edit.ChatID)
				assert.Equal(t, cfg.PassMsg+"\n\n"+cfg.WelcomeMsg, edit.Text)
				assert.Empty(t, edit.ParseMode)
				assert.True(t, edit.LinkPreviewOptions.IsDisabled)
				assert.Equal(t, 0, approved)
			} else {
				msg, ok := last.(tbapi.MessageConfig)
				require.True(t, ok)
				assert.Contains(t, msg.Text, cfg.WelcomeMsg)
				assert.True(t, msg.LinkPreviewOptions.IsDisabled)
				if tc.wantGroup {
					assert.Equal(t, testGroupID, msg.ChatID)
					assert.Equal(t, 1, approved, "group post goes after the approval")
				} else {
					assert.Equal(t, int64(77), msg.ChatID)
					assert.Equal(t, 0, approved)
				}
			}
			assert.Len(t, requestsOf[tbapi.ApproveChatJoinRequestConfig](api), 1)
		})
	}

	t.Run("DM fails, sent in the group with a mention", func(t *testing.T) {
		api := captchaAPI(42)
		c := newTestCaptcha(api, cfg)
		c.OnNewMember(&tbapi.User{ID: 42, FirstName: "A<b"})
		require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "4")}))
		calls := api.SendCalls()
		msg := calls[len(calls)-1].C.(tbapi.MessageConfig)
		assert.Equal(t, testGroupID, msg.ChatID)
		assert.Equal(t, tbapi.ModeHTML, msg.ParseMode)
		assert.Equal(t, `<a href="tg://user?id=42">A&lt;b</a>`+"\n\n"+cfg.WelcomeMsg, msg.Text)
		mutes := requestsOf[tbapi.RestrictChatMemberConfig](api)
		assert.True(t, mutes[len(mutes)-1].Permissions.CanSendMessages)
	})

	t.Run("wrong answer gets nothing", func(t *testing.T) {
		api := captchaAPI()
		c := newTestCaptcha(api, cfg)
		c.OnNewMember(&tbapi.User{ID: 42})
		require.NoError(t, c.OnCallback(&tbapi.CallbackQuery{From: &tbapi.User{ID: 42}, Data: buttonData(t, api, "3")}))
		for _, call := range api.SendCalls() {
			if m, ok := call.C.(tbapi.MessageConfig); ok {
				assert.NotEqual(t, cfg.WelcomeMsg, m.Text)
			}
		}
	})
}

func TestEscapeKeepLinks(t *testing.T) {
	assert.Equal(t, "a\\_b [read rules](https://t.me/x_y/1) c\\*", escapeKeepLinks("a_b [read rules](https://t.me/x_y/1) c*"))
	assert.Equal(t, "\\[x](tg://user?id=1)", escapeKeepLinks("[x](tg://user?id=1)"))
	assert.Equal(t, "plain", escapeKeepLinks("plain"))
}
