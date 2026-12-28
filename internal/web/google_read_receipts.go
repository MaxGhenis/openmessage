package web

import (
	"cmp"
	"context"
	"math/big"
	"slices"
	"strings"
	"sync"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"golang.org/x/sync/semaphore"

	"github.com/maxghenis/openmessage/internal/bridge"
)

type GoogleReadPhone interface {
	ListReadMessagesWithClient(context.Context, any, string) ([]bridge.GoogleReadMessage, error)
	MarkReadWithClient(context.Context, any, string, string) error
}

type googleConversation struct {
	client  any
	known   string
	atUS    int64
	claims  map[string]readReceiptClaim // An empty page ID means already covered.
	checked bool
}

type GoogleReadReceipts struct {
	turn  *semaphore.Weighted
	mu    sync.Mutex
	convs map[string]*googleConversation
}

func NewGoogleReadReceipts() *GoogleReadReceipts {
	return &GoogleReadReceipts{turn: semaphore.NewWeighted(1), convs: make(map[string]*googleConversation)}
}

func (g *GoogleReadReceipts) Observe(client any, conv *gmproto.Conversation) {
	id, known, ts := conv.GetConversationID(), conv.GetLatestMessageID(), conv.GetLastMessageTimestamp()
	if client == nil || conv.GetUnread() || id == "" || known == "" || ts <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.convs[id]
	if s == nil || !sameReadReceiptClient(s.client, client) {
		s = &googleConversation{client: client, claims: make(map[string]readReceiptClaim)}
		g.convs[id] = s
	}
	if ts >= s.atUS {
		s.checked = s.checked && s.known == known
		s.known, s.atUS = known, ts
	}
}

func higherGoogleID(id, known string) bool {
	a, ok := new(big.Int).SetString(id, 10)
	b, numeric := new(big.Int).SetString(known, 10)
	return ok && numeric && b.Sign() >= 0 && a.Cmp(b) > 0
}

func googleReadTarget(list []bridge.GoogleReadMessage, known string, claims map[string]readReceiptClaim) bridge.GoogleReadMessage {
	ordered := slices.Clone(list)
	slices.SortFunc(ordered, func(a, b bridge.GoogleReadMessage) int { return cmp.Compare(a.TimestampUS, b.TimestampUS) })
	i := slices.IndexFunc(ordered, func(m bridge.GoogleReadMessage) bool { return m.ID == known })
	// The phone can return fewer than 50 messages while still cutting off a
	// message tied with the known read, so require a strictly older message
	// with a valid timestamp.
	if i < 0 || ordered[i].TimestampUS <= 0 || ordered[0].TimestampUS <= 0 || ordered[0].TimestampUS >= ordered[i].TimestampUS {
		return bridge.GoogleReadMessage{}
	}
	at := ordered[i].TimestampUS
	var previous, target bridge.GoogleReadMessage
	for _, m := range ordered {
		if m.FromMe || m.System || m.ID == known {
			continue
		}
		c, seen := claims[m.ID]
		seen = seen && c.TimestampMS == m.TimestampUS/1000
		if m.ID == "" || m.TimestampUS <= 0 || (m.TimestampUS < at && !seen && higherGoogleID(m.ID, known)) {
			return bridge.GoogleReadMessage{}
		}
		if m.TimestampUS < at || (seen && c.MessageID == "") {
			continue
		}
		// A single unseen peer vetoes this entire timestamp, including ties with known.
		if target.TimestampUS != m.TimestampUS {
			previous = target
		}
		if !seen {
			return previous
		}
		target = m
	}
	return target
}

func (g *GoogleReadReceipts) send(ctx context.Context, phone GoogleReadPhone, id string, batch []readReceiptClaim, done func(string)) int {
	return g.sendWithSettings(ctx, phone, id, batch, done, nil)
}

func (g *GoogleReadReceipts) sendWithSettings(ctx context.Context, phone GoogleReadPhone, id string, batch []readReceiptClaim, done func(string), settings *ReadReceiptSettingsStore) int {
	enabled := func() bool {
		return settings == nil || settings.EffectiveEnabled("sms", id)
	}
	if !enabled() {
		return 0
	}
	waitCtx := ctx
	if settings != nil {
		var stopWait context.CancelFunc
		waitCtx, stopWait = settings.ContextForConversationSend(ctx, "sms", id)
		defer stopWait()
	}
	if g == nil || phone == nil || g.turn.Acquire(waitCtx, 1) != nil {
		return 0
	}
	defer g.turn.Release(1)
	if !enabled() {
		return 0
	}
	g.mu.Lock()
	s := g.convs[id]
	if s == nil {
		g.mu.Unlock()
		return 0
	}
	delete(s.claims, s.known)
	for _, c := range batch {
		key := cmp.Or(strings.TrimSpace(c.SourceID), strings.TrimSpace(c.MessageID))
		if key == "" || c.MessageID == "" || c.TimestampMS <= 0 {
			continue
		}
		old := s.claims[key]
		if key == s.known || (old.TimestampMS == c.TimestampMS && old.MessageID == "") {
			done(c.MessageID)
		} else if old.TimestampMS != c.TimestampMS {
			s.claims[key] = c
			s.checked = false
		}
	}
	if len(s.claims) > 500 {
		clear(s.claims)
	}
	known, check := s.known, len(s.claims) > 0 && !s.checked
	g.mu.Unlock()
	if !check || !enabled() {
		return 0
	}

	// Switching chats cancels the browser request; only effective opt-out cancels the phone call.
	phoneCtx := context.WithoutCancel(ctx)
	if settings != nil {
		var stopPhone context.CancelFunc
		phoneCtx, stopPhone = settings.ContextForConversationSend(phoneCtx, "sms", id)
		defer stopPhone()
	}
	list, err := phone.ListReadMessagesWithClient(phoneCtx, s.client, id)
	g.mu.Lock()
	var target bridge.GoogleReadMessage
	if err == nil && g.convs[id] == s && s.known == known {
		s.checked = true
		target = googleReadTarget(list, known, s.claims)
	}
	if target.ID != "" && !enabled() {
		if g.convs[id] == s {
			s.checked = false
		}
		g.mu.Unlock()
		return 0
	}
	if target.ID != "" {
		g.mu.Unlock()
		err = phone.MarkReadWithClient(phoneCtx, s.client, id, target.ID)
		g.mu.Lock()
	}
	defer g.mu.Unlock()
	if g.convs[id] != s {
		return 0
	}
	if isClientChangedOrUnsupportedErr(err) {
		delete(g.convs, id)
	} else if nothingWentOut(err) {
		s.checked = false
		return 0
	}
	if target.ID == "" {
		return 0
	}
	sent := 0
	for _, m := range list {
		c := s.claims[m.ID]
		if m.TimestampUS > target.TimestampUS || (m.ID != known && c.TimestampMS != m.TimestampUS/1000) {
			continue
		}
		if c.MessageID != "" {
			done(c.MessageID)
			if err == nil {
				sent++
			}
		}
		if err == nil {
			delete(s.claims, m.ID)
			// Other tabs can repeat the batch. Tied peers still matter on the next check.
			if m.ID != target.ID && (c.MessageID != "" || m.TimestampUS == target.TimestampUS) {
				s.claims[m.ID] = readReceiptClaim{TimestampMS: m.TimestampUS / 1000}
			}
		}
	}
	if err == nil && s.known == known {
		s.known, s.atUS = target.ID, target.TimestampUS
	}
	return sent
}
