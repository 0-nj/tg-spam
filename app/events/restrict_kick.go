package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	tbapi "github.com/OvyFlash/telegram-bot-api"

	"github.com/umputun/tg-spam/app/storage"
)

// Restrictions is a storage of members restricted for good
type Restrictions interface {
	Add(ctx context.Context, userID int64, userName string, since time.Time) error
	Remove(ctx context.Context, userID int64) error
	Before(ctx context.Context, t time.Time) ([]storage.Restriction, error)
}

const (
	restrictKickInterval = time.Hour              // how often due members are looked for
	restrictKickPause    = 200 * time.Millisecond // between members, to stay within Telegram limits
	telegramForever      = 366 * 24 * time.Hour   // Telegram treats longer restrictions as permanent
)

// SetRestrictKickDays changes the days a restricted member stays in the group, 0 turns the removal off.
// safe to call while the listener runs.
func (l *TelegramListener) SetRestrictKickDays(days int) {
	l.restrictKickDays.Store(int64(days))
}

// restrictedForGood tells if a member is in the chat without the right to write and without an end date.
// timed mutes (captcha, admins) end by themselves and partial restrictions still allow writing.
func restrictedForGood(m tbapi.ChatMember) bool {
	return m.Status == "restricted" && m.IsMember && !m.CanSendMessages && m.UntilDate == 0
}

// trackRestriction records or forgets a member of the primary group after a status change
func (l *TelegramListener) trackRestriction(ctx context.Context, m tbapi.ChatMember) {
	if l.Restrictions == nil || m.User == nil || m.User.IsBot {
		return
	}
	var err error
	if restrictedForGood(m) {
		err = l.Restrictions.Add(ctx, m.User.ID, m.User.UserName, time.Now())
	} else {
		err = l.Restrictions.Remove(ctx, m.User.ID)
	}
	if err != nil {
		log.Printf("[WARN] restrict-kick: can't track %d: %v", m.User.ID, err)
	}
}

// trackChatMember tracks a member update of the primary group
func (l *TelegramListener) trackChatMember(ctx context.Context, cm *tbapi.ChatMemberUpdated) {
	if cm.Chat.ID == l.chatID {
		l.trackRestriction(ctx, cm.NewChatMember)
	}
}

// restrictRecorder is a TbAPI recording permanent restrictions made by the bot itself
type restrictRecorder struct {
	TbAPI
	store  Restrictions
	chatID int64
}

// Request passes the call through and records a successful permanent restriction
func (r *restrictRecorder) Request(c tbapi.Chattable) (*tbapi.APIResponse, error) {
	resp, err := r.TbAPI.Request(c)
	rc, ok := c.(tbapi.RestrictChatMemberConfig)
	if err != nil || resp == nil || !resp.Ok || !ok || rc.ChatID != r.chatID || rc.Permissions == nil || rc.Permissions.CanSendMessages {
		return resp, err //nolint:wrapcheck // transparent wrapper
	}
	if rc.UntilDate == 0 || time.Until(time.Unix(rc.UntilDate, 0)) > telegramForever {
		if addErr := r.store.Add(context.Background(), rc.UserID, "", time.Now()); addErr != nil {
			log.Printf("[WARN] restrict-kick: can't record %d: %v", rc.UserID, addErr)
		}
	}
	return resp, nil
}

// runRestrictKick removes due members shortly after the start and then every hour
func (l *TelegramListener) runRestrictKick(ctx context.Context) {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			l.kickRestricted(ctx, time.Now())
			timer.Reset(restrictKickInterval)
		}
	}
}

// kickRestricted bans members restricted for longer than the configured days. the current status is
// checked first, so anyone released, left or removed meanwhile is only forgotten.
func (l *TelegramListener) kickRestricted(ctx context.Context, now time.Time) {
	days := int(l.restrictKickDays.Load())
	if days <= 0 || l.Dry || l.TrainingMode {
		return
	}
	due, err := l.Restrictions.Before(ctx, now.AddDate(0, 0, -days))
	if err != nil {
		log.Printf("[WARN] restrict-kick: %v", err)
		return
	}
	for _, r := range due {
		if ctx.Err() != nil {
			return
		}
		if err := l.kickIfRestricted(ctx, r, days); err != nil {
			log.Printf("[WARN] restrict-kick: %d skipped, will retry: %v", r.UserID, err)
		}
		time.Sleep(restrictKickPause)
	}
}

func (l *TelegramListener) kickIfRestricted(ctx context.Context, r storage.Restriction, days int) error {
	who := tbapi.ChatConfigWithUser{ChatConfig: tbapi.ChatConfig{ChatID: l.chatID}, UserID: r.UserID}
	resp, err := l.TbAPI.Request(tbapi.GetChatMemberConfig{ChatConfigWithUser: who})
	if err != nil {
		var tgErr *tbapi.Error
		if errors.As(err, &tgErr) && tgErr.Code == 400 && (strings.Contains(tgErr.Message, "not found") ||
			strings.Contains(tgErr.Message, "PARTICIPANT_ID_INVALID")) {
			return l.Restrictions.Remove(ctx, r.UserID) //nolint:wrapcheck // storage errors have context
		}
		return fmt.Errorf("can't get member: %w", err)
	}
	var m tbapi.ChatMember
	if err := json.Unmarshal(resp.Result, &m); err != nil {
		return fmt.Errorf("can't parse member: %w", err)
	}
	if m.Status == "" {
		return fmt.Errorf("empty member status")
	}
	userName := r.UserName
	if m.User != nil {
		userName = m.User.UserName
	}
	if !restrictedForGood(m) {
		return l.Restrictions.Remove(ctx, r.UserID) //nolint:wrapcheck // storage errors have context
	}
	if l.SuperUsers.IsSuper(userName, r.UserID) {
		return nil
	}
	if _, err := l.TbAPI.Request(tbapi.BanChatMemberConfig{ChatMemberConfig: tbapi.ChatMemberConfig{
		ChatConfig: tbapi.ChatConfig{ChatID: l.chatID}, UserID: r.UserID}}); err != nil {
		return fmt.Errorf("can't kick: %w", err)
	}
	log.Printf("[INFO] restrict-kick: %s (%d) removed after %d days restricted", userName, r.UserID, days)
	return l.Restrictions.Remove(ctx, r.UserID) //nolint:wrapcheck // storage errors have context
}
