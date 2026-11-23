package events

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	tbapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/tg-spam/app/events/mocks"
	"github.com/umputun/tg-spam/app/storage"
	"github.com/umputun/tg-spam/app/storage/engine"
)

func TestRestrictKick(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	user := &tbapi.User{ID: 42, UserName: "u"}
	muted := tbapi.ChatMember{User: user, Status: "restricted", IsMember: true}
	timed, partial, gone := muted, muted, muted
	timed.UntilDate = now.Add(time.Hour).Unix()
	partial.CanSendMessages = true
	gone.IsMember = false

	setup := func(t *testing.T, m tbapi.ChatMember, getErr error) (*TelegramListener, *mocks.TbAPIMock) {
		db, err := engine.NewSqlite(filepath.Join(t.TempDir(), "t.db"), "gr1")
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		store, err := storage.NewRestrictions(ctx, db)
		require.NoError(t, err)
		api := &mocks.TbAPIMock{RequestFunc: func(c tbapi.Chattable) (*tbapi.APIResponse, error) {
			if _, ok := c.(tbapi.GetChatMemberConfig); ok {
				if getErr != nil {
					return nil, getErr
				}
				b, err := json.Marshal(m)
				return &tbapi.APIResponse{Ok: true, Result: b}, err
			}
			return &tbapi.APIResponse{Ok: true}, nil
		}}
		return &TelegramListener{TbAPI: api, Restrictions: store, chatID: testGroupID}, api
	}
	count := func(l *TelegramListener) int {
		rs, err := l.Restrictions.Before(ctx, now.Add(time.Hour))
		require.NoError(t, err)
		return len(rs)
	}

	const due = 169 * time.Hour // a bit over 7 days
	tests := []struct {
		name         string
		m            tbapi.ChatMember
		err          error
		age          time.Duration
		days         int
		super, dry   bool
		bans, remain int
	}{
		{name: "due", m: muted, age: due, days: 7, bans: 1},
		{name: "not due", m: muted, age: 160 * time.Hour, days: 7, remain: 1},
		{name: "14 days not due", m: muted, age: due, days: 14, remain: 1},
		{name: "off", m: muted, age: 9000 * time.Hour, remain: 1},
		{name: "dry", m: muted, age: due, days: 7, dry: true, remain: 1},
		{name: "timed mute", m: timed, age: due, days: 7},
		{name: "can write", m: partial, age: due, days: 7},
		{name: "left", m: gone, age: due, days: 7},
		{name: "super user", m: muted, age: due, days: 7, super: true, remain: 1},
		{name: "network error retried", m: muted, err: errors.New("timeout"), age: due, days: 7, remain: 1},
		{name: "not found", err: &tbapi.Error{Code: 400, Message: "Bad Request: member not found"}, age: due, days: 7},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l, api := setup(t, tc.m, tc.err)
			l.SetRestrictKickDays(tc.days)
			l.Dry = tc.dry
			if tc.super {
				l.SuperUsers = SuperUsers{"u"}
			}
			require.NoError(t, l.Restrictions.Add(ctx, 42, "u", now.Add(-tc.age)))
			l.kickRestricted(ctx, now)
			bans := requestsOf[tbapi.BanChatMemberConfig](api)
			require.Len(t, bans, tc.bans)
			if tc.bans > 0 {
				assert.Equal(t, int64(42), bans[0].UserID)
				assert.Equal(t, testGroupID, bans[0].ChatID)
			}
			assert.Equal(t, tc.remain, count(l))
		})
	}

	t.Run("member updates", func(t *testing.T) {
		l, _ := setup(t, muted, nil)
		upd := func(chat int64, m tbapi.ChatMember) {
			l.trackChatMember(ctx, &tbapi.ChatMemberUpdated{Chat: tbapi.Chat{ID: chat}, NewChatMember: m})
		}
		upd(1, muted)
		upd(testGroupID, timed)
		upd(testGroupID, partial)
		assert.Equal(t, 0, count(l))
		upd(testGroupID, muted)
		assert.Equal(t, 1, count(l))
		upd(testGroupID, tbapi.ChatMember{User: user, Status: "member"})
		assert.Equal(t, 0, count(l), "released")
	})

	t.Run("first start time is kept", func(t *testing.T) {
		l, _ := setup(t, muted, nil)
		require.NoError(t, l.Restrictions.Add(ctx, 42, "u", now))
		require.NoError(t, l.Restrictions.Add(ctx, 42, "u", now.Add(-time.Hour)))
		rs, err := l.Restrictions.Before(ctx, now.Add(-time.Minute))
		require.NoError(t, err)
		assert.Empty(t, rs)
	})

	t.Run("restrictions by the bot", func(t *testing.T) {
		l, api := setup(t, muted, nil)
		rec := &restrictRecorder{TbAPI: api, store: l.Restrictions, chatID: testGroupID}
		c := newCaptcha(rec, testCaptchaConfig())
		c.setChat(testGroupID, "g")
		require.NoError(t, c.restrict(42, now.Add(time.Hour)))
		c.unrestrict(42)
		assert.Equal(t, 0, count(l))
		require.NoError(t, banUserOrChannel(banRequest{tbAPI: rec, userID: 42, chatID: testGroupID, restrict: true,
			duration: 400 * 24 * time.Hour}))
		assert.Equal(t, 1, count(l))
	})
}
