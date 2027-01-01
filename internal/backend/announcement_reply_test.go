package backend

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lugvitc/whats4linux/internal/model"
	"github.com/lugvitc/whats4linux/internal/store"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// History comments on an announcement carry their parent in CommentMetadata
// (mapped by whatsmeow to MsgMetaInfo), not in a CommentMessage wrapper. They
// still show as replies to the announcement, and a missing parent becomes a
// missing quote.
func TestHistoryAnnouncementCommentReply(t *testing.T) {
	b, _ := newPairedFake(t)
	parent := webMsgFrom("ANN1", group, "555@s.whatsapp.net", t0.Unix()-60, text("announcement"))
	comment := webMsgFrom("C1", group, "999@s.whatsapp.net", t0.Unix(), text("comment *one*"))
	comment.Message.CommentMetadata = &waWeb.CommentMetadata{
		CommentParentKey: &waCommon.MessageKey{
			ID: proto.String("ANN1"), Participant: proto.String("555@s.whatsapp.net"),
		},
	}
	missing := webMsgFrom("C2", group, "999@s.whatsapp.net", t0.Unix()+60, text("comment two"))
	missing.Message.CommentMetadata = &waWeb.CommentMetadata{
		CommentParentKey: &waCommon.MessageKey{
			ID: proto.String("GONE"), Participant: proto.String("111@lid"),
		},
	}
	b.handleEvent(histSync(&waHistorySync.Conversation{
		ID:       proto.String(group),
		Messages: []*waHistorySync.HistorySyncMsg{parent, comment, missing},
	}))

	msgs, err := b.FetchMessages(context.Background(), group, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.Message{}
	for _, m := range msgs {
		byID[m.ID] = m
	}
	c := byID["C1"]
	if c.ReplyToID != "ANN1" || c.ReplyToSender != "555@s.whatsapp.net" {
		t.Fatalf("C1 reply: %q %q", c.ReplyToID, c.ReplyToSender)
	}
	if c.Quote == nil || c.Quote.Missing || c.Quote.MessageID != "ANN1" ||
		c.Quote.SenderID != "555@s.whatsapp.net" || c.Quote.Text != "announcement" || c.Quote.Kind != model.KindText {
		t.Fatalf("C1 quote: %+v", c.Quote)
	}
	if c.Text != "comment one" || len(c.Entities) != 1 {
		t.Fatalf("C1 content: %q entities %+v", c.Text, c.Entities)
	}
	m := byID["C2"]
	if m.ReplyToID != "GONE" || m.ReplyToSender != "999@s.whatsapp.net" {
		t.Fatalf("C2 reply: %q %q", m.ReplyToID, m.ReplyToSender)
	}
	if m.Quote == nil || !m.Quote.Missing || m.Quote.MessageID != "GONE" ||
		m.Quote.SenderID != "999@s.whatsapp.net" || m.Quote.Kind != model.KindText {
		t.Fatalf("C2 missing quote: %+v", m.Quote)
	}
}

// A live encrypted comment is decrypted through the client seam, linked to
// its parent, stored and published like a plaintext message.
func TestLiveEncryptedComment(t *testing.T) {
	b, fk := newPairedFake(t)
	b.handleEvent(msgEvent(group, "555@s.whatsapp.net", "ANN1", false, t0, text("announcement")))
	drain(b)

	target := &waCommon.MessageKey{ID: proto.String("ANN1"), Participant: proto.String("555@s.whatsapp.net")}
	enc := &waE2E.EncCommentMessage{
		TargetMessageKey: target,
		EncPayload:       []byte("secret payload"),
		EncIV:            []byte("iv123456789012"),
	}
	ev := msgEvent(group, "999@s.whatsapp.net", "C1", false, t0.Add(time.Minute),
		&waE2E.Message{EncCommentMessage: enc})
	var seen *events.Message
	fk.decryptComment = func(_ context.Context, v *events.Message) (*waE2E.Message, error) {
		seen = v
		return text("great *post*"), nil
	}
	b.handleEvent(ev)
	if seen != ev || fk.count("DecryptComment") != 1 {
		t.Fatalf("DecryptComment: seen=%v calls=%d", seen == ev, fk.count("DecryptComment"))
	}
	evs := ofType(drain(b), model.EventNewMessage)
	if len(evs) != 1 {
		t.Fatalf("published %+v", evs)
	}
	pm := evs[0].Message
	if pm == nil || pm.ID != "C1" || pm.ChatID != group || pm.Text != "great post" || len(pm.Entities) != 1 ||
		pm.ReplyToID != "ANN1" || pm.ReplyToSender != "555@s.whatsapp.net" {
		t.Fatalf("published message %+v", pm)
	}
	if pm.Quote == nil || pm.Quote.Missing || pm.Quote.MessageID != "ANN1" || pm.Quote.Text != "announcement" {
		t.Fatalf("published quote %+v", pm.Quote)
	}
	stored := mustMsg(t, b, group, "C1")
	if stored.Text != "great post" || len(stored.Entities) != 1 ||
		stored.ReplyToID != "ANN1" || stored.ReplyToSender != "555@s.whatsapp.net" {
		t.Fatalf("stored message %+v", stored)
	}
	msgs, err := b.FetchMessages(context.Background(), group, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	var fetched *model.Message
	for i := range msgs {
		if msgs[i].ID == "C1" {
			fetched = &msgs[i]
		}
	}
	if fetched == nil || fetched.Quote == nil || fetched.Quote.Text != "announcement" {
		t.Fatalf("fetched comment %+v", fetched)
	}

	// A target key without a participant takes its sender from
	// MsgMetaInfo (CommentMetadata).
	ev2 := msgEvent(group, "999@s.whatsapp.net", "C2", false, t0.Add(2*time.Minute),
		&waE2E.Message{EncCommentMessage: &waE2E.EncCommentMessage{
			TargetMessageKey: &waCommon.MessageKey{ID: proto.String("ANN1")},
			EncPayload:       []byte("p2"),
		}})
	ev2.Info.MsgMetaInfo.ThreadMessageID = "ANN1"
	ev2.Info.MsgMetaInfo.ThreadMessageSenderJID = jid("555@s.whatsapp.net")
	fk.decryptComment = func(context.Context, *events.Message) (*waE2E.Message, error) {
		return text("via metadata"), nil
	}
	b.handleEvent(ev2)
	if got := mustMsg(t, b, group, "C2"); got.ReplyToID != "ANN1" || got.ReplyToSender != "555@s.whatsapp.net" {
		t.Fatalf("C2 reply: %q %q", got.ReplyToID, got.ReplyToSender)
	}
	if evs := ofType(drain(b), model.EventNewMessage); len(evs) != 1 || evs[0].Message == nil ||
		evs[0].Message.Quote == nil || evs[0].Message.Quote.Text != "announcement" {
		t.Fatalf("C2 published %+v", evs)
	}

	// A failed decryption stores and publishes nothing, and logs a warning.
	lg := &recordLog{Logger: waLog.Noop}
	b.log = lg
	fk.decryptComment = func(context.Context, *events.Message) (*waE2E.Message, error) {
		return nil, errors.New("no comment secret")
	}
	ev3 := msgEvent(group, "999@s.whatsapp.net", "C3", false, t0.Add(3*time.Minute),
		&waE2E.Message{EncCommentMessage: &waE2E.EncCommentMessage{TargetMessageKey: target}})
	drain(b)
	b.handleEvent(ev3)
	if _, err := b.st().Message(group, "C3"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed decrypt stored row: %v", err)
	}
	if evs := ofType(drain(b), model.EventNewMessage); len(evs) != 0 {
		t.Fatalf("failed decrypt published %+v", evs)
	}
	if logged(lg) == "" || !strings.Contains(logged(lg), "decrypt comment C3") {
		t.Fatalf("warn not logged: %q", logged(lg))
	}
}
